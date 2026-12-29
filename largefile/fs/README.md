# largefile/fs

The driver of the [large file port](../docs/largefile-port.md) for a local directory ([record 0093](../../docs/decisions/0093-large-files-are-a-port-of-their-own.md)). The library is `atoom.id/largefile/fs`, the program `atoom-largefile-fs`. **Linux** is where it is released and tried. Not on AWS Lambda, which has no local disk that lasts.

```sh
atoom-largefile-fs --socket /run/atoom/files --root /var/lib/example/files
```

In a Go process: `fs.New(fs.Options{Root: root})`, then `Handler()` mounts on `socket.InProcess`.

## The directory

- `--root` is a directory of the driver's user with mode 0750 or closer; the driver refuses another, and a symlink. It makes directories 0750 and files 0640.
- A file is written under a temporary name that starts with `.tmp-`, in the directory of its name, synced, linked to its name (which fails when the name is taken), and the directories are synced. No path of a caller can start with a dot.
- A process that dies in a write can leave a temporary file. No listing shows it, and nothing removes it.
- Every path is opened inside the root (`os.Root`). A symlink in it is served as nothing, and nothing is written through one.
- A root that is gone, as of a disk that is not mounted, is `engine`, never an empty store.
- The driver keeps no hash: `Stat` says none, and a file is proven by reading it. It does not check again what it has written; a disk that changes bytes is found by reading back.

A file and a directory cannot have one name: `Create` of `a/b` where `a` is a file, or of `a` where it is a directory, is `path`.

`List` reads the directories on the way to a page, each one whole: give a store of many files some depth.

## Deleting

**Off unless asked for:** the flag `--allow-delete`, or in a Go process `DeleteHandler()` mounted beside `Handler()` ([the port](../docs/largefile-port.md#deleting)).

- The name of one **regular file** is removed and its directory synced. A directory, a symlink, a name below a symlink and a temporary name (it starts with a dot, so it is no path) are never removed; for each the answer is success, as there is no such file. The directory of the name is opened from the root one segment at a time, following no link.
- **The directories stay,** also the empty ones. So after `a/b` is deleted, a file named `a` is still `path`.
- **A file with a second name on the disk is not deleted** (`engine`, and the log says why): its bytes would stay. A process that dies between linking a file and removing its temporary name leaves one; remove the `.tmp-` file and ask again. A backup made with hard links does the same. A write that is just ending can cause it for a moment.
- A download that is open goes on to its end, and the space is free after it. The bytes are not overwritten on the disk.
- A `Create` of the name while it is deleted is not stopped: the delete succeeds or finds the new file.

## Settings

| Flag | Default | What it is |
| --- | --- | --- |
| `--socket`, `--root` | required | the socket, and the directory |
| `--max-file-bytes` | 5 GiB | the largest file of one `Create` |
| `--allow-delete` | off | serve [the delete service](#deleting) too, to every caller that the socket admits |
| `--upload-idle` | 30 s | the longest one read of an upload may wait |
| `--upload-max` | 6 h | the longest a whole upload may take |
| `--download-idle` | 2 min | the longest one write of a download may wait |
| `--allow-memory-read-by-same-user` | off | start although the process cannot close its memory to other processes of its user ([record 0085](../../docs/decisions/0085-one-program-for-every-installation-shape.md)) |
| `--metrics` | off | `host:port` or `unix:/path`: answer `GET /metrics` with the metrics as Prometheus text, to any caller ([telemetry](../../otel/README.md)) |
| `--otel-allow-plain-http` | off | send telemetry over `http` without TLS to a collector that is not loopback |

The socket flags (`--allow-uid`, `--allow-any-uid`, `--socket-gid`, `--socket-mode`) are those of [the socket guard](../../docs/socket-guard.md).

## Tests

`go test ./...`: a 256 MiB file through the in-process transport with the heap watched, a driver process killed in the middle of an upload, symlinks, a disk that fails, the three times, and what a delete leaves alone. `just conformance` runs the [kit](../conformance/README.md) against the program. A measurement by hand: `ATOOM_LARGEFILE_MEASURE=<dir> go test -run TestMeasure -v .` (the numbers are in [record 0093](../../docs/decisions/0093-large-files-are-a-port-of-their-own.md#measured)).
