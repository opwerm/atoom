# convert/pdf

The PDF driver of the [convert port](../docs/convert-port.md): a PDF goes in, the text of its pages comes out. The engine is [PDFium](https://pdfium.googlesource.com/pdfium/), compiled to WebAssembly and run by [wazero](https://wazero.io) through [go-pdfium](https://github.com/klippa-app/go-pdfium). The program is pure Go (no cgo) and there is no second program to install. It runs on Linux.

```
atoom-convert-pdf serve --socket /run/atoom/convert.sock
atoom-convert-pdf licenses
atoom-convert-pdf --version
```

`atoom.id/convert/pdf` is the library (`New`, `Handler`, `Close`). A program that uses it calls `RunChild` before anything else, because the driver starts itself again for each file.

## What an answer holds

- One piece for each page that has text, with the page number. A page with no text, or only white space, is left out; the numbers of the other pages stay right.
- `pages_total` is the number of pages of the file. `input_cut` is set when the file has more pages than the limit. `text_cut` is set when text was left out.
- The engine is `pdfium`, its version is the PDFium branch of the module (`chromium/8111`), and `service` is what `--service` says (`local`).
- `build` is `pdfium/<branch> go-pdfium/<version> wazero/<version> rules/<number>`. The number goes up when the driver's own rules on the text change.

PDFium gives the text in the order that the file stores it. A file that stores its text out of order gives text out of order.

**A page that fails** while others work is left out, with no mark. The file is `broken` when no page can be read, or when the first 100 pages all fail.

## Outcomes

| What happened | Answer |
| --- | --- |
| The file does not start with `%PDF-` | `kind` |
| A password is needed | `encrypted` |
| PDFium cannot read the file | `broken` |
| The child needed more memory than it may have, or the file is over the input limit | `bound` |
| The wall time or the CPU time ran out | `slow` |
| The child ended for another reason, and the self-test still passes | `killed` |
| The self-test fails, or a child cannot be made ready | `engine` |
| All places are taken | `busy` |

The driver reads a small PDF of its own at start and after a child was killed for no known reason. While this fails, every file is `engine`. The next file tries the self-test again, and compiles a new PDFium if that fails too. Files that arrive while it is at work get `engine` at once.

## Settings

| Flag | Default | Meaning |
| --- | --- | --- |
| `--input-bytes` | 25 MiB | the largest file |
| `--pages` | 30 | the pages that are read; 0 is all |
| `--text-bytes` | 256 KiB | the text that is kept (at most 16 MiB) |
| `--output-bytes` | 1 MiB, or twice `--text-bytes` | the most the driver reads from a child |
| `--wall` | 20s | the longest one file may take |
| `--cpu` | 15s | the CPU time of one child, in whole seconds |
| `--memory-bytes` | 400 MiB | the data memory of one child; at least 208 MiB |
| `--concurrency` | 2 | the files read at once |
| `--scratch` | the temporary directory | where the compiled PDFium is kept |
| `--service` | `local` | the `service` of every answer |
| `--allow-unconfined` | off | start on a host that has neither Landlock nor seccomp |

The socket flags (`--allow-uid`, `--socket-gid`, `--socket-mode`, `--allow-any-uid`) are those of [the socket guard](../../docs/socket-guard.md).

## How a file is read

The driver reads only the first bytes of a file. It holds the file in memory, in a file with no name (`memfd`). Nothing of it is written to disk.

For each file it starts itself again: a **child**, with an empty environment and a process group of its own. Before the child looks at the file, it

1. sets its limits: data memory, CPU time, no file may grow (size 0), 64 open files, no core dump, not dumpable;
2. with **Landlock**, gives up the file system (it may only read the compiled PDFium), TCP, and signals and abstract sockets outside itself;
3. with **seccomp**, gives up, on every thread, the system calls that reading a file does not need.

Then it runs PDFium inside WebAssembly, with no directory of the host, and writes the text to a pipe. The driver kills the whole process group at the wall time and at the output limit, and takes nothing the child writes on trust: it checks the form, the order and the size of every record. It cannot check the text itself.

WebAssembly is the first wall: a fault in PDFium reads and writes only the memory of the module. The kernel is the second.

### The seccomp filter

It is a **deny list**, a few dozen calls in a small BPF program of our own (`internal/child/seccomp_linux.go`):

- no new process (`fork`, `vfork`, `clone` without a thread, `clone3` answers "not there"), no program (`execve`), no way out of the process group (`setsid`, `setpgid`);
- no socket of any kind (`socket`, `connect`, `bind`, `sendto`, `sendmsg`, `io_uring`, ...), so no UDP and no UNIX socket;
- no signal, trace or memory of another process;
- no shared memory, message queues or semaphores, and no memory that the data limit would not count (shared anonymous memory, a mapping that grows as a stack, `memfd`);
- no way to become dumpable again;
- no open for writing, no new, removed or renamed file, no change of mode, owner, time or length;
- no mounts, namespaces, keys, BPF or `ioctl`;
- every call newer than `mseal`, and every call of the x32 ABI, answers "not there". A call of another architecture ends the process.

It is a deny list and not an allow list: an allow list must be measured for every Go version and every architecture, and one missed call ends good files. It was tested on amd64. **On arm64 it is compiled and checked by the compiler alone**; CI runs the tests there.

What the filter leaves: the child can still **read**. With no Landlock, a child that is taken over could read a file that the driver's user can read, and return it as the text of the file.

### A host that lacks a part

Some kernels and container runtimes give no Landlock or no seccomp to a process, and a program that was built with cgo cannot use Landlock. There is one behaviour for each:

| The host lacks | The driver | What a child that is taken over could then do |
| --- | --- | --- |
| Landlock | starts, and warns in its log (`convert: no Landlock: ...`) | read the files of the driver's user |
| seccomp | starts, and warns in its log (`convert: no seccomp: ...`) | start processes that outlive the call, connect to UNIX sockets (the driver's own too), send UDP, change the mode of files |
| both | **does not start**, unless `--allow-unconfined` | all of that |

`Confinement()` of the library says what the host has. That is found at start. A later child that cannot put up one of the walls that were there then does not read the file: the answer is `engine`.

The log has one line for each file: the outcome, the size, the pages and the time. When the engine cannot work, one more line says why (how the child failed before it read anything). Never a text, a name or a digest.

## What bounds the memory of a child

`memory_bytes` is **data memory** (`RLIMIT_DATA`), not address space. A limit on the address space (`RLIMIT_AS`) does not work here: the Go runtime and wazero reserve far more address space than they use. A child needed about 1 GiB of address space to start, and about 130 MiB of data memory.

Two things bound a child:

1. **The memory of the WebAssembly module has a maximum**: `memory_bytes` less 144 MiB (256 MiB by default). The file and everything PDFium makes of it live there. A file that needs more is `bound`.
2. **`RLIMIT_DATA` is `memory_bytes`**, for the whole child, the Go runtime included. `TestTheDataLimitBoundsAChild` proves it: a child that only allocates is stopped below the limit.

`GOMEMLIMIT` is also set, to half of `memory_bytes`. It only makes the Go runtime collect earlier; it bounds nothing.

PDFium needs about 250 bytes for each character of a page. Under the default limits a page of 900,000 characters is read; a page of 2,000,000 characters is `bound` (`TestOneVeryLongPage`; the conformance kit does not try one long page). PDFium often grows a buffer by doubling it, so a file can be `bound` although a little more than the limit would have been enough. A growth that is refused is not tried again with a smaller size (`TestARefusedGrowthIsNotTriedSmaller` holds that for the module in use). A host with a large `--text-bytes` also raises `--memory-bytes`.

### Memory of the container

At least *files at once* × (`memory_bytes` + `input_bytes`) + 128 MiB, and at least 512 MiB. With the defaults that is 1 GiB. With less, the kernel may kill a child, and a good file ends as `killed`. The driver cannot check this.

Compiling PDFium took about 340 MiB. It happens at start, and again when a driver brings its engine back. Then it runs in the place of one file, so the formula holds while `memory_bytes` + `input_bytes` is at least 340 MiB; below that, add the difference.

## The compiled PDFium

Compiling PDFium takes seconds. The driver does it once, at start, in a child, into a new directory below `--scratch`. It then takes the write bits away, and a child that reads a file can only read it. About 21 MB. `Close` removes it.

A driver that is killed leaves its directory. A driver holds a lock on its own, and at start it removes the directories of the same user below `--scratch` that nobody holds. If a cleaner takes the directory or changes its mode, the next file makes a new one.

The scratch must be writable and keep file modes: the driver does not start on one that does not. In a container with a read-only root it is a file system in memory (`--tmpfs /tmp`), of 64 MiB or more.

## Measured

On one x86-64 desktop, 25 December 2026, with 75 real documents:

| | |
| --- | --- |
| start (compile PDFium, self-test) | 3.4 s |
| one file, parent and child, default limits (30 pages) | median 0.21 s, 90 % under 0.41 s, most 0.75 s |
| one file, all pages (2,183 pages in all) | median 0.21 s, 90 % under 0.51 s, most 2.3 s |
| memory of the driver process | under 40 MiB |
| memory of one child, most (all pages) | 121 MiB, for a file of 20 MB |

## Container

The image is made as the images of the other static drivers are (`deploy/release/Dockerfile.static.tmpl`). Run it with a read-only root, no network, no capabilities, no new privileges, a memory and process limit, a user that is not root, and a `/tmp` in memory:

```
docker run --read-only --network none --cap-drop ALL --security-opt no-new-privileges \
  --user 65532:65532 --tmpfs /tmp:size=64m,mode=1777 --memory 1g --memory-swap 1g --pids-limit 256 \
  --volume /run/atoom:/run/atoom ghcr.io/opwerm/atoom-convert-pdf serve --socket /run/atoom/convert.sock
```

The host must run as a user that may open the socket (`--allow-uid`, or `--socket-gid`). Two files at once run under one user. A child is not dumpable, so the kernel keeps its memory and its open files from the other child. A host that does not want to rely on that alone sets `--concurrency 1`.

`convert/pdf/container-test.sh` builds the image, runs it in this way and runs the conformance kit against its socket. It is run by hand; CI does not run it.

## Tests

- `go test ./...` in this directory (Linux): the driver with the built program; stand-in children that spin, allocate, write without end and crash; hostile files that the test makes (a page tree that holds itself, a decompression bomb, amplified text); the conformance kit, also with the large answer.
- `convert/pdf/conformance.sh` (part of `just conformance`): the kit through the socket.

The kit judges the driver with its default settings. The case of the large answer needs more: a text limit over 4 MiB, and more CPU and wall time.

## Licences

atoom is MIT. The program also holds PDFium (BSD-3-Clause and Apache-2.0), go-pdfium (MIT), wazero (Apache-2.0) and others. Their notices are in [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES), inside the program (`atoom-convert-pdf licenses`), and in the packages.

When go-pdfium changes, a test fails until the PDFium version, the digest of the module and the notices are checked again.
