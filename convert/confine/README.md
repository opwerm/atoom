# convert/confine

What the drivers of the [convert port](../docs/convert-port.md) that read hostile files share: the walls of the child process that reads one file, and the running of it ([isolation](../../docs/decisions/0068-convert-is-a-port.md#isolation-of-a-driver-that-reads-hostile-files)). The library is `atoom.id/convert/confine`. It reads nothing of a file, and it runs on Linux.

| For | What |
| --- | --- |
| the driver | `MemoryFile` (the file, in memory, with no name), `Run` (the child, its wall time and the bound on what it says), `Command`, `DeathSignal` |
| the child | `Confine` (data memory, CPU time, no file grows, 64 open files, no core dump, not dumpable), `Lock` (Landlock and seccomp; it says which of them hold) |

The program of the driver starts itself again as the child. What a host loses on a kernel without Landlock or seccomp, and the calls that the filter takes away, are on [the page of the PDF driver](../pdf/README.md#a-host-that-lacks-a-part). The drivers that use it are [`convert/pdf`](../pdf/README.md) and [`convert/office`](../office/README.md).
