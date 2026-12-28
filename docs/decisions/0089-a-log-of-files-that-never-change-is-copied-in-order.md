# 0089. A log of files that never change is copied in order

Status: proposed, 2026-12-28. Nothing is built yet. It adds to the file port, [0025](0025-generic-blob-transport-and-index.md), and does not change its calls.

## Context

A log, such as an audit log, is often written on one machine, as files that are never changed again: entries in groups, and now and then a signed checkpoint that covers them. One copy is not enough. It should also lie on other disks in the house, and in a store outside that nobody can change unnoticed.

Two things are missing in atoom: a library that copies such files and says how far it has come, and a program that takes files from another machine and lets it add only.

## Decision

1. **A library copies files from a source to targets.** Both are the file port, so every driver of today can be a source or a target. It is a Go library that a host runs; it opens no address of its own.
2. **Three words, never one: "written", "home" and "outside".** They say where a file is safe: on the machine that wrote it, on the disks in the house, in the store outside. The host says which targets make "home" and which make "outside". Each word has two dates: put there, and last read back and found right.
3. **A log is a line, and its files are copied in the order in which they were completed.** A file gets its word only when every earlier file of its line has it. So a checkpoint is never called safe before all that it covers, and the library need not know what a checkpoint is.
4. **"It is there already" is not enough.** The library compares the SHA-256 of the bytes. Other bytes under the same name stop the line and raise an alert. They are never counted as copied and never written over.
5. **It adds, and never deletes or replaces.** A damaged copy in a store that can be locked stays; its word is taken back and the host is told.
6. **The library keeps no truth of its own.** How far each target has come is a small local file. When it is lost, the library lists the target, compares, and goes on.
7. **Each target runs by itself.** A slow or missing one never holds up another. The age of the oldest file that is not yet outside is a number the host can raise an alert on.
8. **The receiver is a program that serves the file port over the network and lets a machine only add.** A machine proves itself with its own certificate and writes below its own folder. `Put`, `Get` and `List` are refused with `rule`.
9. **The receiver tells two cases apart that are one today.** A file that is there with the same bytes stays `taken`. The same name with other bytes is the new reason `differs`. A sender may count the first as copied, never the second.
10. **The files are copied as they are.** The library holds no key and opens nothing. Who writes the log seals it first.

## Consequences

- Files that do change, such as a pointer to the newest checkpoint, are not copied. A reader of a copy takes the checkpoint with the highest number.
- One file that cannot be copied holds up its whole line. That is right for a log, and it must raise an alert.
- What was not yet copied when a machine dies is lost. The host chooses how often it copies.
- A copy does not show by itself that a history was changed before it was copied. That is the work of the log's own check, and of witnesses.
- Large files, reading a part of one, and deleting are a contract of their own. It can stand on the same library, with a line for each file.

## To be tried before this is accepted

- a real bucket with a lock of one day: a second write to the same name, and the checksum the lock asks for
- a target that goes away in the middle, and comes back empty, or older than before
- 100,000 small files: the time to list and compare them after the local state is lost
- a machine that uses another machine's folder, or an expired certificate

## Roads not taken

| Way | Why not |
| --- | --- |
| a new log format, with numbers of its own | the log has numbers and a chain already; two truths can disagree |
| a tool that makes two folders equal | it also copies a deletion or a changed file |
| the copy inside the driver of a store | the writer would wait for the slowest store, or answer before the file is safe |
| a database for the state | a log must be copied also when the database is away; the target itself says what it has |
| the receiver checks the log | it would have to know each format; the log's own check program does it, on every copy |
