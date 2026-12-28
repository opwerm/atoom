package confine

import "golang.org/x/sys/unix"

const auditArch = unix.AUDIT_ARCH_X86_64

// refusedHere are the older calls that this architecture has beside the ones of every architecture.
var refusedHere = []uint32{
	unix.SYS_FORK, unix.SYS_VFORK, unix.SYS_CHMOD, unix.SYS_CHOWN, unix.SYS_LCHOWN, unix.SYS_CREAT, unix.SYS_UTIME,
	unix.SYS_UTIMES, unix.SYS_FUTIMESAT, unix.SYS_UNLINK, unix.SYS_RENAME, unix.SYS_MKDIR, unix.SYS_RMDIR, unix.SYS_LINK,
	unix.SYS_SYMLINK, unix.SYS_MKNOD, unix.SYS_OPEN, // the Go runtime opens with openat
}

// foreignCalls refuses the calls of the x32 ABI, which have the same architecture word and other numbers.
func foreignCalls(jump func(op uint16, k uint32, yes, no uint8) unix.SockFilter, absent unix.SockFilter) []unix.SockFilter {
	const x32 = 0x40000000
	return []unix.SockFilter{jump(unix.BPF_JGE, x32, 0, 1), absent}
}
