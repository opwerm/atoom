# 0074. Voice is a port of its own

Status: accepted, 2026-12-25 (the owner's decision). It partly supersedes [0068](0068-convert-is-a-port.md) and [0071](0071-ai-is-a-port-for-each-task.md): where they say that speech is a driver of `convert`. No release held that driver.

## Context

`convert` turned a file into text, and speech was one of its drivers. What comes back is not of one shape: a document gives text by page, a recording gives text by time, with a language. The contract carried both, so each driver left half of the fields unused, and a host had to read an answer by the kind of the file it had sent.

## Decision

- **`transcribe` is a port:** a recording goes in, segments with their time come out, with the language of the recording and how sure the engine is (`atoom.transcribe.v1alpha1`, [the port page](../../transcribe/docs/transcribe-port.md)). Its drivers are `transcribe/<way>`, the first `transcribe/openai`.
- **`convert` is for documents:** PDF, scans and later office files. Its answer comes by page or section.
- A port is split by **what comes back**, not by the kind of the file that goes in.
- The two ports share the outcomes, the reasons and the host's habits. Each has its own messages and its own small host code over [`model`](../../model/README.md); `transcribe` does not import `convert`.

## Roads not taken

| Way | Why not |
| --- | --- |
| one port for all | fields of pages and of time in one answer, and every host reads it by the kind it sent |
| a port for each file type (`pdf`, `scan`, `audio`, ...) | a PDF with some scanned pages would need two ports for one file |
| shared messages in one common package | the two contracts change for their own reasons; the duplicate is small |

## Consequences

- `convert` loses what only speech used: the time of a piece and `TimeSpan`, `no_speech`, `language_confidence`, `duration_ms`, `total_ms`, `read_ms`. The numbers that 0.30.0 released are reserved. A host of `convert/pdf` only raises the version.
- `convert/speech-openai`, never released, is [`transcribe/openai`](../../transcribe/openai/README.md), the program `atoom-transcribe-openai`.
- A hosted way, `transcribe/aws` (Amazon Transcribe), stays a proposal ([0071](0071-ai-is-a-port-for-each-task.md), section 4).
