# 0071. AI is a port for each task

Status: accepted in its shape, 2026-12-25: the owner decided that AI is a port for each task, with the model part as a library underneath. The other points, the hosted ways among them, are proposals. The library of section 1, the port of section 2 with its OpenAI driver, the added fields of section 4, `convert/scan-openai` and the speech driver are built. It partly supersedes [0069](0069-a-language-or-vision-model-is-a-port.md) and adds to [0068](0068-convert-is-a-port.md).

Partly superseded by [0074](0074-voice-is-a-port-of-its-own.md): speech to text is a port of its own, `transcribe`, with the drivers `transcribe/openai` and, proposed, `transcribe/aws`.

## Context

The port `model` of record 0069 takes instructions, material and a schema from the caller. So every program must know which model it talks to and how that model must be told: how large a picture must be, whether it thinks before it answers, which words make it answer well. A trial showed this: one small vision model misread a picture until its server was started with a minimum of picture tokens.

## Decision

**A program never asks "a model". AI is one port for each task, and the driver of a task holds the adaptation:** which model, the instructions, the form of the answer, the checks. What record 0069 built for every model call becomes a shared library under these drivers. It is no port and no released program. Model servers are packaged in a repository of their own, outside atoom.

| Task | Port |
| --- | --- |
| read a scan | a driver of `convert` |
| speech to text | a driver of `transcribe` ([0074](0074-voice-is-a-port-of-its-own.md)) |
| describe a picture | **`describe`**, new: record 0068 keeps descriptions out of `convert` |
| fields of an invoice | out of scope; a later record |

### What stays of record 0069

| Stays, as rules of the library and of every task driver | Superseded |
| --- | --- |
| reach: a driver has no default, `MACHINE` only for a socket or loopback address, no redirect and no proxy from the environment; allowed regions | `model` is a port, and its contract |
| shrinking a picture, and saying so | the caller gives instructions, inputs, a schema and an output limit |
| the small JSON Schema, now the driver's own | the kit of the port and `model/openai` as a program |
| outcomes, codes and `Attempt`; no retry. One request a call, unless a driver states a small fixed number, each counted in the usage | "Relation to `convert`" and `convert/model` |
| costs: usage, price as a setting, no charge when no model ran | |
| the engine block and `build` | |
| hostile material: apart from the instructions, no tools, clean answers | |

On acceptance record 0069 keeps its place in the list, marked "partly superseded by 0071".

## 1. The library

`atoom.id/model`, one module, pure Go, with no contract of its own. Its dependencies stay `atoom.id/common` (the refusal) and ConnectRPC (the codes).

| Package | Exports |
| --- | --- |
| `model` | outcomes with their reasons, schema parser and answer check, cleaning of text, usage and cost, limits and the gate, reach, the walls of an upload |
| `model/picture` | decode, turn upright, strip metadata, shrink |
| `model/openai` | the client for the OpenAI shape with its walls: dialling, reach, response cap, held connection |
| `model/modeltest` | the stand-in server, as test support for every driver |

| Today | Becomes |
| --- | --- |
| `model` without `handler.go`, `send.go` | stays; its types become plain Go types |
| `handler.go`, `send.go` | each port has its own handler and send; the walls they held (read limit, idle upload, a failing reader) stay in the library, with no contract |
| `model/picture` | stays |
| `model/openai` (program, `cmd`, page) | the client stays as a package; the program goes |
| `model/conformance`: stand-in | `model/modeltest` |
| `model/conformance`: cases and wrong drivers | move to the kits of `describe` and `convert` |
| `model/proto`, `model/gen`, `model/docs/model-port.md` | removed; what still holds moves to `model/README.md` and the port pages |
| release row `model-openai` | removed; a row for each new driver |
| `go.work`, packages, architecture, provenance, changelog | follow |

0.30.0 carried the draft contract as a file of record 0069, with no stubs and no library, so removing it breaks no program. The check against that release (`just proto-breaking`) leaves the module out, because it is a line of `tools/scripts/proto-removed.txt`.

Name of the library: `model` (pro: says what it covers, nothing to rename; contra: sounds like a port) or `ai` (contra: a vaguer word). **Pick: `model`.** Shared messages (`Reach`, `Engine`, `Usage`): one common proto package (pro: written once; contra: ties the ports' versions together) or a copy in each contract with the same names and numbers (pro: each port stands alone, as `convert` does). **Pick: copies.**

## 2. The port `describe`

Two calls: `Capabilities`, and `Describe` with a stream: the request first, then the bytes of one picture. Draft:

```proto
syntax = "proto3";
package atoom.describe.v1alpha1;

service DescribeService {
  rpc Capabilities(CapabilitiesRequest) returns (CapabilitiesResponse);
  rpc Describe(stream DescribeRequest) returns (DescribeResponse);
}
message CapabilitiesRequest {}
message CapabilitiesResponse {
  repeated string picture_types = 1;  // image/jpeg, image/png
  repeated string languages = 2;      // those the instructions were tried in
  Engine engine = 3;
  string build = 4;
  Limits limits = 5;
  DataFlow data = 6;                  // reach, destination, regions
  Price price = 7;                    // absent: no charge
  bool instructions_tested = 8;
}
message DescribeRequest {
  oneof content {
    Source source = 1;  // first, once
    bytes chunk = 2;
  }
}
message Source {
  uint64 size = 1;
  string media_type = 2;
  string language = 3;                  // BCP 47 of the answer
  Reach allowed_reach = 4;              // required
  repeated string allowed_regions = 5;  // hosted only
  string hints = 6;                     // facts of the host, such as a date or a place; at most 1 KiB
}
message DescribeResponse {
  string description = 1;
  string text_seen = 2;  // text visible in the picture, as the model read it; may be empty
  bool text_seen_cut = 3;
  string language = 4;
  Engine engine = 5;     // generated is true
  string build = 6;
  Usage usage = 7;       // tokens and cost
  Shrunk shrunk = 8;     // absent: sent as it came
  bool hints_given = 9;  // hints went to the model: a name or a place may come from them
}
```

`Engine`, `Reach`, `Usage`, `Price`, `DataFlow`, `Shrunk` are as in the draft of 0069.

| Outcome | Code and reason |
| --- | --- |
| an answer | ok |
| the model or its filter refused | `failed_precondition`: `declined` |
| not the form asked, or no text | `aborted`: `unfit` |
| ran out of output tokens | `failed_precondition`: `cut`; half an answer is never one |
| too large; wrong type or unlisted language; damaged | `failed_precondition`: `bound`; `kind`; `broken` |
| the driver sends further than allowed | `failed_precondition`: `reach` |
| no more taken; no place; too slow | `resource_exhausted`: `quota`, `busy`; `deadline_exceeded`: `slow` |
| the service refuses the account | `permission_denied`: `denied` |
| service sick; wrong request | `unavailable`: `engine`; `invalid_argument`: `schema` |

Limits: picture bytes and pixels, the side sent, description and `text_seen` bytes, wall time (default 5 min), pictures at once (default 1).

| Choice | Options | Pro | Contra | Pick |
| --- | --- | --- | --- | --- |
| pictures in a call | one | one outcome, one cost, one retry for one picture | no view across pictures | **one** |
| | several | can compare | one bad picture spoils all; few small models do it well | |
| hints | none | the answer is from the picture only | less useful | |
| | short free text, given to the model as material | names and places improve the answer | a description may then say what the picture does not show | **this** |
| | structured fields | checkable | we would guess the fields | |
| video | the host sends chosen frames, one call each | works now | no sense of what happens | **now** |
| | an added call for several frames | a description of the scene | needs a model that takes them | **a known later step**: the first consumer wants it |

`text_seen` is a model's reading, not a transcript. Who wants the text of a scan uses `convert`.

**Hints.** The tested instructions tell the model to use a hint only for what the picture shows, and the answer says `hints_given`. Without both, a wrong place becomes a fact that a search finds. The instruction lowers the risk and does not remove it.

## 3. Instructions

**The driver owns them:** tested instructions for each model it lists, each with a version. For a model it does not list it uses the general ones and `instructions_tested` is false.

| Option | Pro | Contra |
| --- | --- | --- |
| no replacement | every answer is from a tested text | a house style or a new language needs a release |
| the installer replaces the whole text by a file | free, and simple | untested; quality is the installer's |
| the installer only adds lines | keeps the tested core | additions can contradict it |

**Pick: replacement by a file**, read at start. The version is then `file-sha256:<digest>`, `instructions_tested` is false, and the file states the languages. The form of the answer and the checks cannot be replaced.

`build` covers the engine and its version, the model, the instructions version or digest, the driver's own rules and the settings that change an answer (side sent, sampling, thinking). It does not cover limits, address or price.

### Where the tested instructions start

The first consumer's texts:

- photo: "Describe this photo in 2-3 plain English sentences for search: what is shown, where it seems to be, visible text word for word. Do not guess names of people."
- scan: "Write down all text on this page exactly, keep the reading order and the language, no comments."

People rated the photo text blind, on 29 photos with 4 models, **as one free text in English**. The form with two fields is not tested, and small models may do worse with it. So `instructions_tested` stays false until it is measured, and a driver must be able to work either way:

| Way | How | Pro | Contra |
| --- | --- | --- | --- |
| two fields | one question; the model answers with `description` and `text_seen` | one request, one cost | not measured; a small model may describe worse |
| free text first | the tested photo text gives `description`; `text_seen` comes from a second question with the scan text, or stays empty and the visible words stay in the description | the description is the rated one | two requests and two costs, or an empty field |

**No pick: a measurement decides**, for each model, on the same kind of blind rating. The added line about hints and any other language are part of what is measured.

## 4. Drivers of `convert`

`convert` lacks three things for a driver that asks a model or a hosted service. All are added fields and reasons, so nothing breaks:

| Added | Rule |
| --- | --- |
| reason `declined` | the model or service refused this file |
| `Usage` in the answer, an `Attempt` detail on a refusal, `Price` in `Capabilities` | as in `describe` |
| `DataFlow` in `Capabilities`; `allowed_reach`, `allowed_regions` in `Source` | a driver that leaves the machine refuses a request without them (`reach`); a `MACHINE` driver accepts it, so today's hosts keep working |
| reasons `quota` (with the time to wait) and `denied` | as in `describe`, instead of folding them into `busy` and `engine` |

| Driver | How | Own points |
| --- | --- | --- |
| `scan-openai` | a picture to a vision model; one piece, page 1 | `generated` true; cut by tokens sets `text_cut`. A small model can reach its token limit on many scans |
| `scan-bedrock` | the same, a hosted model | filters decline some pictures |
| `scan-textract` | the hosted reader of text | `generated` false. One call takes JPEG, PNG, or a PDF or TIFF of one page, up to 10 MB; more pages need object storage ([limits](https://docs.aws.amazon.com/textract/latest/dg/limits-document.html)). Its [language page](https://docs.aws.amazon.com/textract/latest/dg/supported-languages.html) lists Dutch and Russian, its limits page only Latin characters: measure first |
| `transcribe/openai` (port `transcribe`) | Whisper behind an HTTP server, as 0068 describes | voice detection in the server, or silence gives invented text |
| `transcribe/aws` (port `transcribe`, proposed) | the hosted service, as a stream | takes FLAC, Ogg Opus and PCM ([formats](https://docs.aws.amazon.com/transcribe/latest/dg/how-input.html)), Dutch and Russian among its [languages](https://docs.aws.amazon.com/transcribe/latest/dg/supported-languages.html). Its page says content may be kept to improve the service |

**Scanned PDFs** need their pages drawn first. It is needed: many of the first consumer's PDFs have only pictures on their pages. The PDF parser of 0068 runs with no network and no credential, and the scan drivers have both.

| Way to draw pages | Pro | Contra |
| --- | --- | --- |
| an added call of the PDF driver, in the same walled child, that gives a page as a picture | the parser stays without network and credential; one parser to keep safe | the host composes two calls |
| inside the scan driver, in a child of its own | one call for the host | a hostile parser next to a credential and a network |
| a hosted service takes the PDF | nothing to build | hosted only, and more than one page needs object storage |

**Likely way: the added call of the PDF driver**, with its own record. **Order: scans of pictures first, the drawing step second.** The record of the drawing step is [0075](0075-pictures-of-pages.md): it takes this way.

**Audio for Transcribe:** streaming (pro: no storage; contra: three formats, and the speed for long files is not measured) or a batch job through object storage (pro: all formats; contra: a copy at rest to delete). **Pick: streaming.**

## 5. Names and installations

| Choice | Pro | Contra |
| --- | --- | --- |
| `<port>/<way>`: `describe/openai`, `describe/bedrock`, `convert/scan-openai`, `convert/scan-bedrock`, `convert/scan-textract`, `transcribe/openai`, `transcribe/aws` | says task and way, one pattern | longer |
| `convert/scan`, `convert/speech`, `convert/textract` | short | mixes tasks and services |

**Pick: `<port>/<way>`**. Each way is a library of its own. A home way has its own program, `atoom-<port>-<way>` ([0010](0010-distribution-per-driver-and-lambda.md)). How the hosted ways (`describe/bedrock`, `scan-bedrock`, `scan-textract`, `transcribe/aws`) are packed is record 0072, proposed: one AWS program with switches.

| Installation | Drivers | Models | Reach of the drivers |
| --- | --- | --- | --- |
| one machine | a unit each, on sockets | model servers on a socket or loopback; memory decides how many | `MACHINE` |
| three machines | next to their host | servers on the machine with the accelerator. They have no login: a network rule is the wall | `NETWORK` |
| Kubernetes | a sidecar or a deployment each | server pods, a network policy | `MACHINE` in one pod, else `NETWORK` |
| AWS functions | hosted ways only, linked into the host's function or as an extension | none: no accelerator. 30 minutes at most, so long audio needs a measure | `HOSTED` |
| AWS containers | any | hosted, or servers on machines with an accelerator | `HOSTED` or `NETWORK` |

A host that needs both a home way and a hosted way runs two drivers and chooses. No driver falls back from one to the other.

## 6. What a program loses

It cannot ask a free question, give its own schema, choose a model in a call, or do a task on text alone (classify, summarise, translate).

| Way to add it | Pro | Contra |
| --- | --- | --- |
| a new port for each new task | keeps this decision; the driver owns quality | each task is a record, a contract and a kit |
| a general `ask` port over the same library | free again, cheap to build | programs depend on models again |

**Pick: a new port for each task.** The library keeps `ask` possible.

## Consequences

- One new contract (`describe`), added fields in `convert`, a smaller library, up to seven drivers. The first: `describe/openai` and `convert/scan-openai` for pictures, then the drawing of PDF pages.
- The work built for `model` is moved, not thrown away, except its contract.
- The repository of model servers states for each model the settings its tested instructions need. A driver cannot set them.

## Not known

- The quality of any way for the languages that matter; whether the hosted speech stream takes audio faster than it plays; what the hosted ways cost per file.

## Roads not taken

| Road | Why not |
| --- | --- |
| Keep `model` as a port beside the task ports | programs would still use it and depend on a model |
| Descriptions in `convert` | it gives the text that is in a file; 0068 keeps descriptions out |
| Model weights or servers in atoom | size, licences and release pace of their own |
