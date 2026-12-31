# blob/receiver

The receiver: it takes files from other machines and lets each add only ([record 0089](../../docs/decisions/0089-a-log-of-files-that-never-change-is-copied-in-order.md), points 9 and 10). It serves the [blob port](../docs/blob-port.md) over a directory, on the [network listener](../../docs/socket-guard.md) of `socket`. **Linux** is where it is released and tried.

| | |
| --- | --- |
| Library | module `atoom.id/blob/receiver`: `New(Options{Root, Logger})`, `Service.Handler()`, `Service.Allow()` (the rule of the listener), `Close` |
| Thin main | `atoom-blob-receiver serve --root DIR --listen ADDR --tls-cert FILE --tls-key FILE --spiffe-trust-domain NAME --spiffe-bundle FILE [--max-bytes N]`; `version` |

## Who may call

A machine presents a certificate of the trust domain with exactly one URI name, `spiffe://<trust-domain>/host/<name>`. `<name>` is 1 to 63 letters, digits and `-`. It writes below `DIR/<name>`, and names no directory itself: a path it sends is always below its own. A certificate that is missing, expired, of another CA or trust domain, with no such name or with two, or of a Kubernetes workload, is `unauthenticated` / `token`.

## What it does

| Call | Answer |
| --- | --- |
| `Create` of a new name | the `etag`, the SHA-384 of the bytes in lower-case hex. The file and its name are on the disk before the answer |
| `Create` of a name that holds the same bytes | `already_exists` / `taken` |
| `Create` of a name that holds other bytes | `failed_precondition` / `differs`, field `path`. Nothing is written |
| `Put`, `Get`, `List` | `permission_denied` / `rule`, for every path |
| a path that is not a path of the port, also with the machine's name in front | `invalid_argument` / `path` |
| a message over `--max-bytes` (4 MiB by default) | `resource_exhausted` |
| a disk that fails or is full | `unavailable` / `engine` |

So a sender learns that a file has arrived, and no more. A sender that lost its state sends its files again. There is **no rate limit**, and no quota: a machine can fill the disk. Watch the disk.

A sender that counts copies looks at the reason: `already_exists` with `taken` means the file is there with these bytes. `differs` has another code, so a sender that looks only at the code never counts it.

## The directory

`--root` is a directory of the receiver's user with mode 0750 or closer; the receiver refuses another. It makes directories 0750 and files 0640. A file is written under a temporary name that starts with `.tmp-`, synced, linked to its name (which fails when the name exists), and the directories are synced. A crash can leave a temporary file; no listing of the port shows it, and nothing removes it.

The receiver serves no reading. Read the directory on the same machine: with [`atoom.id/blob/copies`](../copies/README.md) (`copies.Dir`), or with [`blob-fsreadonly`](../fsreadonly/README.md) for a user of the receiver's group.

## The log

A line names the machine and the number of bytes. It never holds a path or a file's content. A refused call is logged by the listener with the reason and the machine.

## Telemetry

The program sends nothing unless an address is set in the standard variables of OpenTelemetry: [what is sent](../../otel/README.md). No machine's name is sent.

| Flag | Default | What it is |
| --- | --- | --- |
| `--max-unaccepted` | 64 | how many connections with no accepted call there are at once, a positive number ([how to choose it](../../docs/socket-guard.md#the-limits-of-a-connection)) |
| `--accept-timeout` | `10s` | how long a connection may stay with no accepted call, a positive duration |
| `--metrics` | off | `host:port` or `unix:/path`: answer `GET /metrics` with the metrics as Prometheus text, to any caller |
| `--otel-allow-plain-http` | off | send over `http` without TLS to a collector that is not loopback |

## What it is not

It is no driver of the blob port: it answers no `Get`, so the conformance kit does not run against it. It does not check what the files say; the log's own check program does that, on every copy. The files are copied as they are: whoever writes a log seals it first.

Dependencies: the port ([`atoom.id/blob`](../README.md)), [`common`](../../common/README.md) and [`socket`](../../socket/README.md).
