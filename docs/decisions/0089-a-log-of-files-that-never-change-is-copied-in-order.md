# 0089. A log of files that never change is copied in order

Status: accepted, 2026-12-28 (the owner's decision). Built, in 0.37.0: [`blob/copies`](../../blob/copies/README.md), [`blob/receiver`](../../blob/receiver/README.md) and the machine's form in `socket/spiffe`. It adds to the file port, [0025](0025-generic-blob-transport-and-index.md), and does not change its calls.

## Context

A log, such as an audit log, is often written on one machine, as files that are never changed again: entries in groups, and now and then a signed checkpoint that covers them. One copy is not enough. It should also lie on other disks in the house, and in a store outside that nobody can change unnoticed.

Two things are missing in atoom: a library that copies such files and says how far it has come, and a program that takes files from another machine and lets it add only.

## Decision

1. **A library copies files between stores.** It is a Go library that a host runs, where it can read and write every store it copies between; it opens no address of its own. Its core reads and writes streams. The file port is the first kind of store under it, and a port for large files can be another. For a log the source is fixed. In general it is chosen for each file and each try, and a store that has a good copy can be the source for another.
2. **Three words, never one: "written", "home" and "outside".** They say where a file is safe: where it was first written, on the disks in the house, in the store outside. The host says which stores make each word. Each word has two dates: put there, and last read back and found right. How often a copy is read back is a setting of each store, because reading from a store outside costs money.
3. **A log is a line, and its files are copied in the order in which they were completed.** A file gets its word only when every earlier file of its line has it. So a checkpoint is never called safe before all that it covers, and the library need not know what a checkpoint is.
4. **The host gives the size and the SHA-256 of a file when it is completed,** of the bytes as they are stored. The library checks the source against them before it sends, and each copy when it reads it back. So a file that went bad at the source is not copied as good, and a good copy does not get the blame.
5. **"It is there already" is not enough.** Other bytes under the same name stop the line and raise an alert. They are never counted as copied and never written over.
6. **It adds, and never deletes or replaces.** A damaged copy stays; its word is taken back and the host is told. That is not final: a host that may repair a store does so itself, asks the library to look at the file again, and the word comes back with a new date.
7. **The host gives the place where the state is kept:** how far each store has come. For a log a small local file is enough. When it is lost, the library lists the store, compares, and goes on. Another host can keep the state in its database, in the transaction that records the file. A line that is finished costs nothing but its record.
8. **Each store runs by itself.** A slow or missing one never holds up another. The age of the oldest file that is not yet outside is a number the host can raise an alert on.
9. **The receiver is a program that takes files from another machine and lets it only add.** It serves the file port over the network. A machine proves itself with its own certificate, which has exactly one SPIFFE id, such as `spiffe://<trust domain>/host/<name>`. The receiver checks the trust domain and the whole path, and the machine writes below the folder `<name>`. A certificate with no such id, or with more than one, is refused. `Put`, `Get` and `List` are refused with `rule`: a stolen machine must not be able to read its old log from the copy. So a sender learns that a file has arrived, and no more. The library runs beside the receiver and reads its disk directly: it sets the second date. A sender that lost its state sends its files again, and is told which are there.
10. **The receiver tells two cases apart that are one today.** A file that is there with the same bytes stays `already_exists` with `taken`. The same name with other bytes is the new reason `differs`, and its code is `failed_precondition`: a sender that looks only at the code counts every `already_exists` as copied, and this one never is. An accepted file is answered with the `etag` of the drivers of today, the SHA-384 of the bytes in lower-case hex, so that a sender can compare it.
11. **The files are copied as they are.** The library holds no key and opens nothing. Who writes the log seals it first.

## Consequences

- Files that do change, such as a pointer to the newest checkpoint, are not copied. A reader of a copy takes the checkpoint with the highest number.
- One file that cannot be copied holds up its whole line. That is right for a log, and it must raise an alert.
- What was not yet copied when a machine dies is lost. The host chooses how often it copies.
- A copy does not show by itself that a history was changed before it was copied. That is the work of the log's own check, and of witnesses.
- Large files, reading a part of one, and deleting are a contract of their own. It can stand on the same library, with a line for each file, so that one bad file holds up nothing. There a store may also answer "locked, ask again later"; a log never deletes, so it does not need that.
- `socket/spiffe` knows only the ids of a Kubernetes workload today. The form for a machine is new work in it.

## To be tried before this is accepted

| What | Tried, 2026-12-28 |
| --- | --- |
| a real bucket with a lock of one day: a second write to the same name, and the checksum the lock asks for | **not tried** |
| a target that goes away in the middle, and comes back empty, or older than before | in tests, with a store in memory |
| 100,000 small files: the time to list and compare them after the local state is lost | 11 s with a directory, 22 s over the file port with a server in memory on the loopback; files of 200 bytes, one x86-64 machine with an SSD. No store over a real network |
| a file that goes bad at the source before it is copied, and one that goes bad in a copy | in tests |
| a sender that lost its state and sends a finished log of some thousand small files again, without being slowed down until it fails | 2,000 files over TLS on the loopback, one after the other: all were answered `taken`, none failed. The first sending took 30 s and the second 56 s: each file is synced, and the disk sets the pace |
| a machine that uses another machine's folder, or an expired certificate | in tests, with certificates made there: a path with another machine's name stays below one's own folder, and an expired certificate is refused |

A full disk was tried only as a write that fails with "no space". Nothing ran on two real machines.

## Roads not taken

| Way | Why not |
| --- | --- |
| a new log format, with numbers of its own | the log has numbers and a chain already; two truths can disagree |
| a tool that makes two folders equal | it also copies a deletion or a changed file |
| the copy inside the driver of a store | the writer would wait for the slowest store, or answer before the file is safe |
| a database for the state | a log must be copied also when the database is away; the target itself says what it has |
| the receiver checks the log | it would have to know each format; the log's own check program does it, on every copy |
