package confine

import "golang.org/x/sys/unix"

const auditArch = unix.AUDIT_ARCH_AARCH64

// refusedHere are the older calls that this architecture has beside the ones of every architecture: none.
var refusedHere []uint32

// foreignCalls refuses nothing: this architecture has one set of numbers for its word.
func foreignCalls(func(op uint16, k uint32, yes, no uint8) unix.SockFilter, unix.SockFilter) []unix.SockFilter {
	return nil
}
