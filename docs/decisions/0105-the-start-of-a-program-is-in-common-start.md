# 0105. The start of a program is in `common/start`

Status: accepted, 2027-01-02 (the owner's decision). Amends [0053](0053-a-block-moves-in-at-its-second-consumer-its-origin-adopts-it-and-an-unused-piece-leaves-the-release-table.md), section 2, for the pieces named here.

## Context

A program needs a few things between its flags and its stop: a memory limit for Go, a wait for a dependency that starts beside it, health answers, and an ordered stop of its listeners. Programs write these again, and the copies do not agree: one path means "the process answers" in one program and "ready to serve" in another, and each has its own list of errors that are worth a second try.

Record 0053 moves a helper in at its second copy. Health answers and the stop of listeners have more than one. The memory limit, the wait for a dependency and the wait for a socket have one user that is waiting for them.

## Decision

1. **A Go package `atoom.id/common/start`** holds `MemoryLimit`, `Wait` and `Temporary`, `Live` and `Ready`, `Unit`, `HTTP` and `Run`. The wait for a UNIX socket is `socket.WaitFor`. [Its page](../../common/start/README.md) says what each does.
2. **The memory limit, the wait and the wait for a socket enter with one waiting user.** They are small, and the second copy would be the one that disagrees.
3. **Each is a call that the program makes.** No object owns `main`, there is no registry and no order graph of stopping, and an import does nothing: a program that locks its memory imports the package before it does.
4. **Standard library, Connect and `common/refusal`.** No telemetry SDK.
5. **Two lists of temporary errors.** `Temporary` is short. [`key/sealed`](0092-a-program-opens-its-sealed-keys-once-at-its-start.md) keeps its longer one, as a call that only opens keys may try more.
6. **The memory limit is written here,** in some tens of lines, and no library for it is taken.
7. **A stop that did not finish is told apart from a failure** (`ErrStopUnfinished`), and `Run` waits only one second for the `Serve` of a unit whose `Stop` returned an error.

## Consequences

- One meaning for each health answer, and the host chooses the paths.
- The pauses, the words and the stop are a behaviour that a program depends on: a change is in the changelog.
- There is no Rust twin. It starts with a user of its own.

## Roads not taken

| Road | Why not |
| --- | --- |
| One `Main` that owns `main` | It hides the order, which matters for a program that holds keys |
| A retry library | The loop is short; what is worth sharing is the list of what is temporary |
| A library for the memory limit (`github.com/KimMachineGun/automemlimit` 1.0.2, MIT, read) | It reads both cgroup versions and the parents, and leaves `GOMEMLIMIT` alone. It does not say which file set the limit, reads a second variable of its own (`AUTOMEMLIMIT`), and brings a dependency into a package that programs import before they lock their memory. Its root package sets the limit at import |
| A library that runs a group of listeners | The grace and the binding stay ours, and so does the sorting of what failed from what did not finish; what is left is a couple of hundred lines with their comments |
| Fixed health paths | Programs in service have probes that name their own |
| A dependency graph for stopping | The order of `defer` in `main` does it |
