# transcribe/openai

The driver of the [transcribe port](../docs/transcribe-port.md) for speech, voice messages first, with a Whisper model on a server with the OpenAI shape (`POST /v1/audio/transcriptions`). The library is `atoom.id/transcribe/openai`, the program `atoom-transcribe-openai`.

It has been tried with the whisper.cpp server 1.9.6 on a processor, with `large-v3-turbo` (q5_0) and voice detection, over loopback: short Dutch, Russian and English recordings, silence after speech, a language hint, language confidence, a cancelled five-minute recording and the server stopped in the middle of one; the tests run against a stand-in. No quality or speed is promised. The rules come from [record 0074](../../docs/decisions/0074-voice-is-a-port-of-its-own.md) and from reading the source of that server.

A recording gives one segment for each stretch the server heard: its text, its time, `confidence` (`exp(avg_logprob)`) and `no_speech` (`no_speech_prob`), as far as the server says. The answer has one `language` and, when asked (`--language-confidence`), `language_confidence` (`detected_language_probability`, only when the language found is the one of the answer). The whisper.cpp server repeats the language of the recording before for one in which it hears nothing: **an answer with no segment has no language**. The whole-text field of the server is not read. The text is a model's: it can hold words that were not said.

A server may add `"unread": [{"start": 1.5, "end": 4.0}]` to `verbose_json`: the times, in seconds, where it heard speech and has no text for it, and an empty list when it lost none that it knows of. The driver gives it as [`extent.unread`](../docs/transcribe-port.md#speech-with-no-text). For a server without the field, such as whisper.cpp, `extent.unread` is unset. The list must be in order, without overlap, within `duration`, with no negative time and at most 65536 long; else the answer is not taken (`killed`). The port holds 1024 times: when more are left after those past `--duration-ms` are dropped, the 1024th runs from its own start to the end of the last one, so **the last time can then cover speech that was read**.

The driver decodes no audio. It reads the structure at the start of a file (two audio frames of an MP3, the first page of Ogg, the chunks of WAV, the first block of FLAC, the `ftyp` box of MP4, the document type of WebM), takes the ID3v2 tags off an MP3, Ogg or FLAC file (with at most 64 KiB of zeros after them) and refuses what is of none of these kinds (`kind`). **The kind it sees is the one it sends**: a WAV file that the host named `audio/ogg` goes to the server as WAV, and its length, its name and its sample are those of WAV. A media type that the driver does not take is refused (`kind`) before the bytes. The logger of the driver gets a line, with the declared and the seen kind and nothing else of the recording, when a recording is sent under another kind or is refused for its bytes. It also refuses a recording of any of these kinds with `<MPD`, `#EXTM3U`, `ffconcat`, `<CompositionPlaylist` or `c=IN IP` (the words of DASH, HLS, ffconcat, IMF and SDP) in the first 4 KiB it would send.

**This narrows what reaches the server; it does not make a file safe.** A converter such as ffmpeg picks its reader from the content, and a file that passes these checks can still hold text that it takes for a playlist of other files or addresses. **The server needs its own restriction** of the formats and protocols its converter opens, and no access to files or addresses it does not need. It goes to the address of the settings and nowhere else: no redirect is followed and no proxy is taken from the environment. One request, no retry. No text of a transcript and no byte of a recording is logged or put into an error.

```sh
atoom-transcribe-openai --socket /run/atoom/speech --address http://127.0.0.1:8081 \
  --model large-v3-turbo --engine-name whisper.cpp --engine-version 1.9.6 --service local --reach machine
```

## The server

The whisper.cpp server needs:

- `--inference-path /v1/audio/transcriptions`;
- `--convert`, with `ffmpeg` on its machine, to read voice messages (Ogg Opus), MP4 and WebM. Without it, it reads WAV, FLAC and MP3;
- voice detection (`--vad`, `--vad-model`), or silence can give invented text;
- **a limit of its own on the size and the time of a request**, such as in a proxy in front of it. The driver refuses a recording whose header says it is longer than `--max-duration-ms`, but a header can lie, and it does not read the length of MP3, MP4 or WebM.

It has no login: a network rule is its only wall. It does one recording after another. The version and the model in every answer are your settings: the HTTP shape does not report them.

**Put the revision of the server's image or package into `--engine-version`**, not only the version of the program: two images of one engine version, say `1.9.6-r2` and `1.9.6-r3`, can read different files. The version is part of the `build`, so a host that keeps refusals by `build` then tries the recordings again that the older image set aside. The same holds when you add a converter.

## Media types

`audio/ogg`, `audio/wav`, `audio/mpeg`, `audio/flac`, `audio/mp4`, `audio/webm`.

## What the host reads

| What happened | The answer |
| --- | --- |
| speech | one segment for each stretch |
| nothing heard | no segment, no language |
| speech that the server has no text for | `extent.unread`, when the server reports it |
| longer than `--duration-ms` | the segments that start within it, with `input_cut`. The server still works through the whole file |
| more text than `--text-bytes` | cut, with `text_cut` |
| the header says it is longer than `--max-duration-ms` | `bound`, and nothing is sent |
| the server cannot read it (400, 415) or fails on it (500) | a sample of the same container is sent: [the table below](#the-file-and-the-sample) |
| the server is not reached, is loading, or answers 502, 503 or 504 | `engine` |
| another status, a broken connection, an answer that is no transcript or is too large | `killed` |
| the token file cannot be read or holds no token | `denied` |
| no more calls, a refused credential, too slow, a recording too large for the server | `quota`, `denied`, `slow`, `bound` |
| the start of the file is of no kind the driver takes, it holds the word of a playlist, or the media type named is not taken | `kind` |

A refusal of a call that reached the server has an `Attempt` detail; `sample_read` in it says whether the server took the sample, and is unset when none was sent. A speech server counts no tokens, so its `usage` is empty. A recording of a second or so is heard poorly, and its language can be taken for another.

### The file and the sample

The sample is half a second of silence in the same container as the file, sent with the same language. The driver makes it itself ([`kinds.go`](kinds.go): WAV, Ogg Opus, MP3; [`samples.go`](samples.go): FLAC, MP4 with AAC, WebM with Opus). The reason is:

| The file | The sample | WAV, Ogg, MP3, FLAC | MP4, WebM |
| --- | --- | --- | --- |
| 400 or 415 | read | `broken` | `broken` |
| 500 | read | `killed` | `killed` |
| 400 or 415 | 400 or 415 | `engine` | `broken` |
| 500 | 400 or 415 | `engine` | `killed` |
| 400, 415 or 500 | 500 | `engine` | `killed` |
| 400, 415 or 500 | any other failure: not reached, another status, a broken connection, an answer that is no transcript, a token that cannot be read | `engine` | `engine` |
| 400, 415 or 500 | the wall time is over first | `slow` | `slow` |

`killed` is a limited number of tries; the whisper.cpp server with `--convert` answers 500 for a damaged file. `engine` counts against no file, such as for a voice message on a server without `--convert`, and `slow` is a try to count, since the recording was sent. **MP4 and WebM are the exception**, because many servers cannot read them at all: a refused sample never blames the server, and a file that was refused stays `broken` for this `build`. A server that later learns to read them needs a new `--engine-version` ([the server](#the-server)) for those recordings to be tried again. A wrongly set up server or proxy that answers 400 or 415 to everything does the same to good MP4 and WebM files: after you repair it, change `--engine-version`, so that they are tried again.

## Settings

| Flag | Default | What it is |
| --- | --- | --- |
| `--address` | required | `http://host:port`, `https://...` or `unix:/path` |
| `--reach` | required | `machine` (a Unix socket or loopback only), `network` or `hosted` |
| `--allow-plain-http` | off | http without TLS to an address that is not loopback |
| `--model`, `--model-version` | required, none | the model |
| `--engine-name`, `--engine-version` | `openai-compatible`, required | the serving program |
| `--service` | required | where the model runs, as every answer says |
| `--region`, `--token-file` | none | as in [describe/openai](../../describe/openai/README.md) |
| `--temperature` | 0 | of the sampling |
| `--language` | `auto` | sent when the host names no one language the driver knows. `auto` is for whisper.cpp, whose own default is English; empty sends none, as for a server that does not take `auto` |
| `--input-bytes` | 25 MiB | the largest file |
| `--language-confidence` | `short` | when the server is asked how sure it is of a language it guessed: `never`, `short` (the recording is known to be shorter than 30 s) or `guessed` (always). It costs the server one more run of its encoder |
| `--duration-ms` | 1 hour | the part of a recording that is kept |
| `--max-duration-ms` | 2 hours | the longest recording that is sent, as its WAV, FLAC or Ogg header says |
| `--text-bytes` | 256 KiB | the text that is kept |
| `--wall` | 15 min | the longest one recording may take |
| `--concurrency` | 1 | recordings at once; a busy driver answers `busy` |
| `--allow-memory-read-by-same-user` | off | on AWS Lambda only: start although Lambda does not let a process close its memory, so that every extension of the function can read it ([packages](../../docs/packages.md#a-program-whose-memory-lambda-leaves-open)) |
| `--metrics` | off | `host:port` or `unix:/path`: answer `GET /metrics` with the metrics as Prometheus text, to any caller ([telemetry](../../otel/README.md)) |
| `--otel-allow-plain-http` | off | send telemetry over `http` without TLS to a collector that is not loopback |

The socket flags are those of [the socket guard](../../docs/socket-guard.md).
