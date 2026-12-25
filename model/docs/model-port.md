# The model port

Instructions, text and pictures go in; text, or JSON that fits a schema, comes out. The contract is [`atoom.model.v1alpha1.ModelService`](../proto/atoom/model/v1alpha1/model.proto), the decision [record 0069](../../docs/decisions/0069-a-language-or-vision-model-is-a-port.md). The contract is `v1alpha1`: it may change.

One call is one question to one model. There is no chat, tool, memory, retry or fallback. A driver keeps nothing between calls. The host owns the queue, the choice of driver, the money limit and the permission for each kind of data.

**Treat every answer as untrusted.** A picture or a document can say "ignore your instructions", and a model may obey. Put no file content into the instructions, never act on an answer, and render no link or picture from it.

## The calls

| Call | What it does |
| --- | --- |
| `Capabilities` | the picture types, whether a schema is taken, the engine, the limits in force, the `build`, where the input goes, the price |
| `Generate` | a client stream: one `task`, then the bytes of its pictures in `chunk` messages; one answer |

## A host in Go

```go
q := model.NewRequest("Say what you see.", "photos-1", 200, modelv1alpha1.Reach_REACH_MACHINE)
q.Picture("image/jpeg", size, file)
res, err := model.Send(ctx, client, q)
if err != nil {
	class, reason := model.Classify(err) // what to do next
	attempt, sent := model.AttemptOf(err) // count it against the money limit
}
```

`Send` sends once. A reader that fails, or gives another number of bytes than announced, cancels the call (`*model.ReadError`). To check a digest, give a reader that returns an error instead of `io.EOF` at its end.

## The stream

1. The first message is the `task`, and it comes once.
2. The bytes of the pictures follow, one picture after another in the order of the task. There must be exactly as many as announced. A message stays below 4 MiB (`model.ChunkBytes` is 1 MiB).
3. A driver may refuse after the task, before the bytes: a wrong task (`schema`), a reach or region that is not allowed (`reach`), a limit (`bound`), a picture type (`kind`), no free place (`busy`).
4. The upload is bounded in time: 30 seconds for one read and 10 minutes in all (`model.Upload`).

## The task

| Field | Rule |
| --- | --- |
| `instructions.text` | the host's words, sent apart from the material; may be empty |
| `instructions.version` | required; at most 256 bytes, one line; kept with every answer |
| `inputs` | at least one; texts and pictures, in order; a text is not empty |
| `answer_schema` | optional, see [below](#the-schema) |
| `max_output_tokens` | required; thinking tokens count |
| `allowed_reach` | required: `MACHINE`, `NETWORK` or `HOSTED` |
| `picture_side` | the longest side the model may see; 0 is the driver's setting; never enlarges |
| `allowed_regions` | when set, a hosted driver must have all its regions in this list |

## Where the input goes

`Capabilities.data` says the reach, the destination and, for a hosted service, the regions. The driver has no default for them. Three walls keep private data at home, and one is not enough: the host's wiring; `allowed_reach` and `allowed_regions` on every call; the network, which lets the driver reach its one address and nothing else. The driver cannot see what stands behind an address.

## Outcomes

| Reason | Code | What the host does (`model.Class`) |
| --- | --- | --- |
| (an answer) | | keeps it, marked generated |
| (an answer with `cut`) | | free text that the token limit ended: keeps it as a part, or asks with more tokens |
| `cut` | `failed_precondition` | the limit ended an answer with a schema, or before any text: more tokens (`MoreTokens`) |
| `declined` | `failed_precondition` | the model or a filter would not: not again with this build (`Never`) |
| `bound` | `failed_precondition` | over a limit, also of the answer or of the model's context: less input or a higher limit (`Never`) |
| `kind`, `broken` | `failed_precondition` | the picture is not taken (`Never`) |
| `reach` | `failed_precondition` | a fault in the wiring or the settings (`Bug`) |
| `unfit` | `aborted` | does not fit the schema, or no text: tries a limited number of times (`Retry`) |
| `slow` | `deadline_exceeded` | tries a limited number of times (`Retry`) |
| `quota` | `resource_exhausted` | waits, `retry_after_ms` if the service says (`Pace`) |
| `busy` | `resource_exhausted` | the driver has no free place, nothing was sent (`Later`) |
| `denied` | `permission_denied` | the account or credential is refused: stops and tells a person (`Denied`) |
| `engine` | `unavailable` | sick or unreachable; never counted against the input (`Sick`) |
| `schema` | `invalid_argument` | a wrong request (`Bug`) |

A refusal never holds a byte of the request or of the answer. When the request left the driver, the error also has an `Attempt`: engine, build, usage and `retry_after_ms`. Unset usage means not known, not zero. When the service refused before a model ran (`quota`, `denied`, a request that is too large), the tokens are zero. An error with no reason (a cut connection, the caller's own deadline) says nothing about whether the model was asked.

## The schema

A small part of JSON Schema, so that one schema works with every driver: `object`, `array`, `string`, `integer`, `number`, `boolean`, `null`, `enum`, `const`, `properties`, `required`, `items`, `description`. Every schema has a `type`, an `enum` or a `const`. A type is one name, or a pair of one name and `null`. Every object has `additionalProperties: false` and lists all its properties in `required`. At most 16 properties may be `null`. A schema and an answer nest at most 32 levels. Anything else is `schema`.

The driver checks every answer against the schema itself. It first removes the characters that an answer does not hold (below) from every string and name, so that no escape hides one, and writes the value again without space. Lengths, patterns and ranges are the host's to check.

## Pictures

The package `atoom.id/model/picture` does this for every driver:

- JPEG and PNG only; the bytes decide which decoder reads them, not the announced type.
- The size is read from the header, and too many pixels are refused before decoding. A JPEG with more than 20 scan markers is refused (`bound`): libjpeg-turbo writes 6, 10 or 14, and 18 for four components; mozjpeg gave 6 to 14. A thumbnail or a second picture in the same file counts too.
- The picture is turned upright by its EXIF orientation, shrunk if larger than the side, and written again (JPEG at quality 92).
- Nothing else is passed on: no place, camera or time, no thumbnail, comment or appended data, and **no colour profile**, so a wide colour space can look a little different.
- `shrunk` names the pictures the driver made smaller. A server behind the driver may shrink too (`server_shrinking`).

Memory: at most one picture is held as it came, plus its decoded form (about 4 to 16 bytes a pixel; a progressive JPEG needs the most) and the shrunk copies, per call at once. A 12-megapixel photo takes about a second, a 48-megapixel one about three, on a desktop CPU. The worst file within the limits (52 million pixels, progressive, 20 scans, a few hundred kilobytes) took about 3.5 to 4.5 seconds of one core, and decoding cannot be cancelled: a call that is given up keeps its place until then.

## The answer

At most 3 MiB (`answer_bytes`), so that it fits one message. It holds no control character but line feed and tab, none that turns the direction of text (U+202A to U+202E, U+2066 to U+2069) and no tag character (U+E0000 to U+E007F), which shows as nothing and can carry hidden words into a later prompt. The direction marks U+200E, U+200F and U+061C stay: Hebrew and Arabic text needs them.
