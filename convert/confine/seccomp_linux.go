//go:build linux && (amd64 || arm64)

package confine

import (
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The offsets of what a seccomp filter reads (struct seccomp_data): the number of the call, the architecture and the low half of
// each argument, on a little-endian machine.
const (
	dataNumber = 0
	dataArch   = 4
	dataArg0   = 16
	dataArg1   = 24
	dataArg2   = 32
	dataArg3   = 40
)

// writing are the flags of open that would write or make a file.
const writing = unix.O_WRONLY | unix.O_RDWR | unix.O_CREAT | unix.O_TRUNC

// lastCall is the newest system call that the filter was written for: a newer one answers that the kernel does not have it.
const lastCall = unix.SYS_MSEAL

// refused are the calls that the child never makes, on every architecture: what starts a process or a program, leaves the process
// group, speaks to a network or a socket, reaches another process, or changes a file, the system or the file system.
var refused = []uint32{
	unix.SYS_EXECVE, unix.SYS_EXECVEAT, unix.SYS_SETSID, unix.SYS_SETPGID,

	unix.SYS_SOCKET, unix.SYS_SOCKETPAIR, unix.SYS_CONNECT, unix.SYS_BIND, unix.SYS_LISTEN, unix.SYS_ACCEPT, unix.SYS_ACCEPT4,
	unix.SYS_SENDTO, unix.SYS_SENDMSG, unix.SYS_SENDMMSG, unix.SYS_IO_URING_SETUP, unix.SYS_IO_URING_ENTER,
	unix.SYS_IO_URING_REGISTER, unix.SYS_IO_SETUP,

	unix.SYS_PTRACE, unix.SYS_PROCESS_VM_READV, unix.SYS_PROCESS_VM_WRITEV, unix.SYS_TKILL, unix.SYS_RT_SIGQUEUEINFO,
	unix.SYS_RT_TGSIGQUEUEINFO, unix.SYS_PIDFD_OPEN, unix.SYS_PIDFD_SEND_SIGNAL, unix.SYS_PIDFD_GETFD, unix.SYS_SETPRIORITY,
	unix.SYS_IOPRIO_SET, unix.SYS_SCHED_SETAFFINITY, unix.SYS_SCHED_SETSCHEDULER, unix.SYS_SCHED_SETPARAM, unix.SYS_SCHED_SETATTR,
	unix.SYS_KCMP, unix.SYS_MOVE_PAGES, unix.SYS_MIGRATE_PAGES, unix.SYS_PROCESS_MADVISE, unix.SYS_PROCESS_MRELEASE,

	unix.SYS_FCHMOD, unix.SYS_FCHMODAT, unix.SYS_FCHMODAT2, unix.SYS_FCHOWN, unix.SYS_FCHOWNAT, unix.SYS_TRUNCATE,
	unix.SYS_FTRUNCATE, unix.SYS_UTIMENSAT, unix.SYS_UNLINKAT, unix.SYS_RENAMEAT, unix.SYS_RENAMEAT2, unix.SYS_MKDIRAT,
	unix.SYS_MKNODAT, unix.SYS_SYMLINKAT, unix.SYS_LINKAT, unix.SYS_SETXATTR, unix.SYS_LSETXATTR, unix.SYS_FSETXATTR,
	unix.SYS_REMOVEXATTR, unix.SYS_LREMOVEXATTR, unix.SYS_FREMOVEXATTR, unix.SYS_MEMFD_CREATE, unix.SYS_MEMFD_SECRET,

	unix.SYS_BPF, unix.SYS_PERF_EVENT_OPEN, unix.SYS_USERFAULTFD, unix.SYS_UNSHARE, unix.SYS_SETNS, unix.SYS_MOUNT,
	unix.SYS_UMOUNT2, unix.SYS_PIVOT_ROOT, unix.SYS_CHROOT, unix.SYS_OPEN_TREE, unix.SYS_MOVE_MOUNT, unix.SYS_FSOPEN,
	unix.SYS_FSMOUNT, unix.SYS_FSCONFIG, unix.SYS_FSPICK, unix.SYS_MOUNT_SETATTR, unix.SYS_FANOTIFY_INIT, unix.SYS_QUOTACTL,
	unix.SYS_KEYCTL, unix.SYS_ADD_KEY, unix.SYS_REQUEST_KEY, unix.SYS_IOCTL, unix.SYS_FALLOCATE,

	// Both families of shared memory, message queues and semaphores, whole.
	unix.SYS_SHMGET, unix.SYS_SHMAT, unix.SYS_SHMDT, unix.SYS_SHMCTL, unix.SYS_MSGGET, unix.SYS_MSGSND, unix.SYS_MSGRCV,
	unix.SYS_MSGCTL, unix.SYS_SEMGET, unix.SYS_SEMOP, unix.SYS_SEMTIMEDOP, unix.SYS_SEMCTL, unix.SYS_MQ_OPEN, unix.SYS_MQ_UNLINK,
	unix.SYS_MQ_TIMEDSEND, unix.SYS_MQ_TIMEDRECEIVE, unix.SYS_MQ_NOTIFY, unix.SYS_MQ_GETSETATTR,
}

// filter is the program: a deny list, with a few calls judged by an argument.
func filter(pid uint32) []unix.SockFilter {
	load := func(offset uint32) unix.SockFilter {
		return unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: offset}
	}
	jump := func(op uint16, k uint32, yes, no uint8) unix.SockFilter {
		return unix.SockFilter{Code: unix.BPF_JMP | op | unix.BPF_K, K: k, Jt: yes, Jf: no}
	}
	ret := func(k uint32) unix.SockFilter { return unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: k} }
	var (
		allow  = ret(unix.SECCOMP_RET_ALLOW)
		no     = ret(unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM))
		absent = ret(unix.SECCOMP_RET_ERRNO | uint32(unix.ENOSYS))
	)
	p := []unix.SockFilter{
		load(dataArch), jump(unix.BPF_JEQ, auditArch, 1, 0), ret(unix.SECCOMP_RET_KILL_PROCESS),
		load(dataNumber),
	}
	p = append(p, foreignCalls(jump, absent)...)
	p = append(p, jump(unix.BPF_JGT, lastCall, 0, 1), absent)
	// Both take their arguments where this filter cannot read them: a caller goes on with the older call, which it can.
	for _, n := range []uint32{unix.SYS_CLONE3, unix.SYS_OPENAT2} {
		p = append(p, jump(unix.BPF_JEQ, n, 0, 1), absent)
	}
	for _, list := range [][]uint32{refused, refusedHere} {
		for _, n := range list {
			p = append(p, jump(unix.BPF_JEQ, n, 0, 1), no)
		}
	}
	// judged adds a call that is allowed or not by one argument. Each of these returns, so the number stays loaded for the next.
	judged := func(number, arg uint32, op uint16, k uint32, then, otherwise unix.SockFilter) {
		p = append(p, jump(unix.BPF_JEQ, number, 0, 4), load(arg), jump(op, k, 0, 1), then, otherwise)
	}
	judged(unix.SYS_CLONE, dataArg0, unix.BPF_JSET, unix.CLONE_THREAD, allow, no) // threads, and no process
	judged(unix.SYS_KILL, dataArg0, unix.BPF_JEQ, pid, allow, no)                 // the Go runtime signals itself
	judged(unix.SYS_TGKILL, dataArg0, unix.BPF_JEQ, pid, allow, no)
	judged(unix.SYS_PRLIMIT64, dataArg0, unix.BPF_JEQ, 0, allow, no) // its own limits, not the driver's
	judged(unix.SYS_OPENAT, dataArg2, unix.BPF_JSET, writing, no, allow)
	// Not to be cleared: the signal at the driver's death. Not to be set again: that the process is not dumpable.
	p = append(p, jump(unix.BPF_JEQ, unix.SYS_PRCTL, 0, 5), load(dataArg0),
		jump(unix.BPF_JEQ, unix.PR_SET_PDEATHSIG, 2, 0), jump(unix.BPF_JEQ, unix.PR_SET_DUMPABLE, 1, 0),
		allow, no)
	// Memory that the data limit of the process does not count: shared anonymous memory, and memory that grows as a stack.
	p = append(p, jump(unix.BPF_JEQ, unix.SYS_MMAP, 0, 6), load(dataArg3),
		jump(unix.BPF_JSET, unix.MAP_GROWSDOWN, 3, 0), jump(unix.BPF_JSET, unix.MAP_SHARED, 0, 1),
		jump(unix.BPF_JSET, unix.MAP_ANONYMOUS, 1, 0),
		allow, no)
	// A file's owner is who gets a signal when the file can be read or written: not to be set.
	p = append(p, jump(unix.BPF_JEQ, unix.SYS_FCNTL, 0, 6), load(dataArg1),
		jump(unix.BPF_JEQ, unix.F_SETOWN, 3, 0), jump(unix.BPF_JEQ, unix.F_SETSIG, 2, 0), jump(unix.BPF_JEQ, unix.F_SETOWN_EX, 1, 0),
		allow, no)
	return append(p, allow)
}

// Seccomp puts a filter on every thread of the process that refuses what reading a file does not need. It reports false, and
// refuses nothing, where the kernel or the container runtime does not let a process do so.
func Seccomp() bool {
	program := filter(uint32(unix.Getpid())) //nolint:gosec // a process number

	fprog := unix.SockFprog{Len: uint16(len(program)), Filter: &program[0]} //nolint:gosec // a few hundred
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != nil {
		return false
	}
	// With TSYNC the answer is the number of a thread that could not be given the filter, or 0.
	thread, _, errno := syscall.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC,
		uintptr(unsafe.Pointer(&fprog))) //nolint:gosec // the call's argument
	return errno == 0 && thread == 0
}
