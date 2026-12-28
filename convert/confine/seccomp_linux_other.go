//go:build linux && !amd64 && !arm64

package confine

// Seccomp reports false: there is no filter for this architecture.
func Seccomp() bool { return false }
