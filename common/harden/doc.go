// Package harden is the process hardening that record 0049 asks of every process that holds opened keys or a software root: a thin
// main, or a host that wraps a driver or a block, calls Process once, first thing in main and before any key is opened, and does
// not start when it returns an error.
//
// # The steps
//
// Process applies four steps, in this order, and each one is required, with one exception on AWS Lambda (below). The first that fails
// ends Process with a *StepError that names it, and the host must not start.
//
//  1. dumpable: prctl(PR_SET_DUMPABLE, 0), read back with PR_GET_DUMPABLE. The process writes no core file, and a process of the
//     same user cannot ptrace it or read its memory through /proc.
//  2. core-limit: setrlimit(RLIMIT_CORE, 0, 0), read back with getrlimit. A core file is never written, and the limit cannot be
//     raised again by the process.
//  3. no-debug: runtime.MemProfileRate is set to 0 (the heap is not sampled), and http.DefaultServeMux must serve none of the
//     paths of net/http/pprof (/debug/pprof/ and its cmdline, profile, symbol and trace), not /debug/vars and not /debug/requests
//     or /debug/events. A program that links net/http/pprof registers its paths on the default mux, and such a program does not
//     start. The /debug/vars that expvar registers and the two pages of golang.org/x/net/trace are hidden instead (the next
//     section). A host that serves on a mux or a handler of its own checks each one with CheckNoDebug.
//  4. memory-lock: the memory is kept out of swap, by one of three paths. The first is
//     mlockall(MCL_CURRENT|MCL_FUTURE|MCL_ONFAULT): every page of the process is locked into RAM when it is first touched, and so
//     never swapped out. This is how the Go heap is locked: the seal block's opened scalars live there, and a Go heap cannot be
//     locked page by page. If the kernel rejects MCL_ONFAULT (before Linux 4.4) the call is made once more with
//     MCL_CURRENT|MCL_FUTURE only. The second and third paths are for a process that cannot lock: when the last mlockall error is
//     EPERM or ENOMEM (no CAP_IPC_LOCK, and a RLIMIT_MEMLOCK below the size of the address space), and only then, the step accepts
//     a host with no swap at all, and failing that a process whose cgroup v2 cannot swap (memory.swap.max 0), and a watcher keeps
//     checking the one that was accepted (below). Any other mlockall error is a refusal, and so is any doubt about the swap: the
//     step fails closed.
//
// The order is not arbitrary. The process is made non-dumpable and its core limit is zero before anything else, so that a crash in
// a later step leaves no dump. The memory step is last because it is the step that depends on the environment (the next
// sections), and a process that is already closed to dumps and debug is the one that may fail there.
//
// # The /debug/vars of expvar and the pages of x/net/trace
//
// The official OpenTelemetry and Prometheus libraries import expvar, and gRPC, which the exporter of traces brings, imports
// golang.org/x/net/trace, so a host with telemetry links both without asking for them. When the only finding of step 3 is the
// handler of one of these two packages, under the pattern that the package registers ("GET /debug/vars", "/debug/requests",
// "/debug/events"), alone or together, Process sets http.DefaultServeMux to a new mux that answers 404 for those paths and passes
// every other request to the old one, and checks the new mux with CheckNoDebug. The Report says so. Everything else is refused as
// before: a handler of another function or under another pattern, a handler that the pattern of the package covers or a tree that
// holds the page or lies under it, and any path of pprof. Under GODEBUG=httpmuxgo121=1 expvar registers another pattern, and
// Process refuses. A program that links neither keeps its mux. A build with the tag grpcnotrace leaves x/net/trace out of gRPC.
//
// What a host that links one of them has to know:
//
//   - The new mux is put in place only when every step has succeeded: a Process that refuses changes no mux.
//   - A server with a nil Handler, and http.Handle and http.HandleFunc, use http.DefaultServeMux at the time of the call, so they
//     use the new mux.
//   - A pointer to the old mux that was taken before Process (a package variable, or a Server whose Handler was set to
//     http.DefaultServeMux) still reaches the old mux, which still serves the pages. Call Process before anything takes it.
//     CheckNoDebug refuses the old mux.
//   - A handler registered on http.DefaultServeMux after Process works. One exception: the new mux holds the pattern "/", so a
//     later registration of exactly "/" panics. Register "/" before Process, or serve a mux of your own.
//   - What is registered after Process is not checked, a debug page included, as for every program.
//   - Process writes a global variable of net/http without a lock: call it before any server runs and before other goroutines
//     register handlers. This is what "once, first thing in main" already asks.
//   - A second call finds the pages answered 404 and leaves the mux as it is.
//
// # The memory step: mlockall, no swap, or a cgroup that cannot swap
//
// mlockall counts against RLIMIT_MEMLOCK unless the process has CAP_IPC_LOCK. With MCL_CURRENT the kernel compares the size of
// the whole address space of the process, not what is resident, with the limit, and a Go program reserves much more than it uses.
// A host that wants the first path therefore needs RLIMIT_MEMLOCK unlimited (a systemd unit says LimitMEMLOCK=infinity), or
// CAP_IPC_LOCK (AmbientCapabilities=CAP_IPC_LOCK); a container needs the same of its runtime. MCL_FUTURE also means that a later
// mapping that the limit does not allow (a new thread stack, a growing heap) fails: size the limit for the host, and do not set
// it near the size of the process. On the mlocked path with a finite RLIMIT_MEMLOCK, heap growth past the limit fails in mmap, and
// that is a fatal error of the Go runtime. This is intended: the process stops rather than run with memory that is not locked, so
// it fails closed, and it is not a bug to fix by loosening the lock.
//
// A host that has neither takes the second path if it has no swap. "No swap" is judged from two files and both must agree:
// /proc/swaps has its header line and nothing after it, and /proc/meminfo has SwapTotal with a number and the unit kB, and the
// number is 0. A file that cannot be read or parsed is a refusal. zram and zswap count as swap, and the check does not try to
// tell a disk from RAM.
//
// A host that has swap, and cannot lock, takes the third path (record 0054) if the cgroup of the process cannot swap. This is a Kubernetes pod
// under the restricted Pod Security Standard (no CAP_IPC_LOCK, an RLIMIT_MEMLOCK of 8 MiB) on a node that has swap, zram included,
// and gives the pod none: the kubelet then sets the pod's memory.swap.max to 0. The kernel charges a page that it swaps out to the
// swap counter of the page's cgroup and of every ancestor, and refuses the swap-out when one of them is at its limit, so a page
// charged to a cgroup that is at 0, or under one, stays in RAM. The step accepts this when all of the following hold, and refuses
// otherwise, with an error that names the check that failed:
//
//   - /proc/self/cgroup has exactly one line, "0::<path>", with an absolute and clean path: the process is in a cgroup v2 unified
//     hierarchy and in nothing else. A cgroup v1 or a hybrid host is refused. In a container with its own cgroup namespace the
//     path is "/".
//   - /proc/self/mountinfo has a mount of type cgroup2 whose root holds that path; the cgroup's directory is the path under the
//     mount point (which is read from the file, not assumed to be /sys/fs/cgroup), and statfs says it is on a cgroup2 file system.
//   - memory.swap.max of that cgroup reads a number or "max", and it, or memory.swap.max of an ancestor up to the root of the
//     mount, is 0. An ancestor whose file cannot be read or parsed proves nothing and is passed over; in a container the root of
//     the mount is the root of the cgroup namespace, and the cgroups above it cannot be read.
//   - memory.swap.current of that cgroup is 0: nothing of it is in swap already.
//
// "max", any other number, garbage, and a file that is missing or cannot be read are refusals.
//
// What the third path covers is the anonymous memory charged to the process's cgroup, the Go heap included. It does not cover kernel
// memory, memory charged to another cgroup (a page that the process touched before it was moved into its cgroup stays charged where
// it was), or a file's page cache, which is written back to its file and not to swap. Hibernation writes all memory to disk and is
// the deployment's to rule out, as on the second path.
//
// While the process runs on the second or the third path, one watcher goroutine runs the check of that path again at least every
// SwapRecheckInterval (60 seconds): /proc/swaps and /proc/meminfo on the second, /proc/self/cgroup, /proc/self/mountinfo and the
// cgroup's files on the third, so a move to another cgroup is seen too. When swap has appeared, or a file cannot be read or parsed,
// it calls the hook that the host registered with OnSwapLoss, if any, with the reason (the host wipes or drops its opened keys
// there; the hook has a few seconds), and then exits the process with ExitCodeSwapLoss (70) by os.Exit. On the first path no
// watcher runs. Register the hook as early as possible: the first check is one interval after Process.
//
// # What the paths need to see
//
// The first path reads no file: it needs only the limit or the capability. The second and the third read the files above, so the
// process must see them: /proc/swaps and /proc/meminfo for no-swap; /proc/self/cgroup, /proc/self/mountinfo and memory.swap.max and
// memory.swap.current of its cgroup (and of the ancestors that carry the 0) under the cgroup2 mount for cgroup-no-swap. A sandbox that
// hides them makes those paths refuse, at start or at the watcher's next look. systemd's ProcSubset=pid hides /proc/swaps and
// /proc/meminfo, so a unit that sets it has only the first path and the cgroup path left (its own /proc/self stays visible), and a unit
// with neither the limit nor a cgroup at 0 (MemorySwapMax=0) never starts, and Restart=on-failure starts it again and again. A unit says
// LimitMEMLOCK=infinity, which needs no capability, or keeps /proc whole (no ProcSubset=pid) and runs on a host with no swap.
// ProtectControlGroups=yes leaves the cgroup files readable.
//
// The platform condition belongs to the deployment, and this package cannot see it all: no swap on the nodes or none for the pod,
// swap switched off at the orchestrator, and no hibernation that writes memory to disk.
//
// # AWS Lambda
//
// Process does not succeed on AWS Lambda. Measured on 2026-12-25 (arm64,
// provided.al2023): prctl answers EPERM to PR_SET_DUMPABLE and to PR_GET_DUMPABLE, so step 1 fails. An extension and its
// function run as one user, and the function's process can open and read the extension's /proc/<pid>/mem. RLIMIT_CORE can be set
// to 0, mlockall answers ENOMEM (RLIMIT_MEMLOCK is 65536), and there is no swap.
//
// ProcessWith accepts that refusal, and nothing else, when all of this holds (record 0085): the error of PR_SET_DUMPABLE is EPERM, the
// main found that it runs on Lambda (Options.Place, from place.Here), and the person who installs it said so with
// --allow-memory-read-by-same-user (Options.Register adds the flag to a command). Report.Missing then names the step, and the start line
// begins with it. Every step is still tried first, so a wrong place on a server weakens nothing. A function that opens keys this way
// carries only the extensions that the page of the program names: each of them can read the keys. The flag is for keys that live for a
// short time and are made again; a program whose keys last long, such as the driver key/software, does not offer it.
//
// # Reporting the path
//
// Report.MemoryPath is one of three stable strings: MemoryMlocked ("mlocked"), MemoryNoSwap ("no-swap") or MemoryCgroupNoSwap
// ("cgroup-no-swap"), and Process never returns a nil error with none of them. A host puts the Report (String is one line, which ends
// in "memory path: " and the path) in its start log, and the path in a metric, so that a fleet that runs on the second or the third
// path can be seen as such. This package logs nothing.
//
// # Why no step can be skipped
//
// Record 0049 says that a process that cannot do one of these steps does not start. No option skips a step, and only the one refusal
// that the section on AWS Lambda describes can be accepted: a host that holds opened keys either is hardened or does not run. A later
// step is added to Process itself, for every host at once, and Report names the steps that were applied so that a host can log them in
// one line.
//
// Process logs nothing. The Report is plain data, and the host puts it in its start line.
//
// # Locked memory for small secrets
//
// A Locked is a page-aligned anonymous mapping that is mlocked and excluded from core dumps (MADV_DONTDUMP). It is the resting
// place of a small secret that a driver keeps for a long time, such as the PIN of a card, and, unlike mlockall, it can be wiped
// and given back. It is always mlocked and excluded from dumps, whatever path the memory step took, and NewLocked refuses when its
// mlock fails: a page-sized secret never relies on "no swap". A page fits the default RLIMIT_MEMLOCK (8 MiB), so it needs no
// privilege.
//
// A kernel that is built without madvise (some small systems made for work with keys) answers ENOSYS. There, and only there, NewLocked
// accepts the mapping when the process itself is closed to dumps as steps 1 and 2 leave it, read at that moment, and refuses it otherwise:
// so call Process before the first NewLocked. Locked.DumpGuard says which of the two it was. This is the same protection against a core
// file with one difference: the mark on a page stays, and the flag of the process can be lost when the process changes its user or group or
// sets the flag back. A host on such a kernel does neither after Process.
//
// It is not a way to lock a Go value: a copy that is made on the Go heap is protected only by the memory step of Process,
// and Go cannot wipe every copy of a value it has moved.
//
// # Platforms
//
// The steps are Linux system calls, and a production host is Linux. On another platform Process returns an error that wraps
// ErrUnsupported, and so does NewLocked. A development host on such a platform decides for itself whether it runs without
// hardening (it knows where it runs, and it says so in its own log); a production host treats any error of Process as fatal. This
// package has no setting that lets a Linux host skip a step or turns an unsupported platform into a success.
package harden
