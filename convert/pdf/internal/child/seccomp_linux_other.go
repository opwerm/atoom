//go:build linux && !amd64 && !arm64

package child

// Seccomp reports false: there is no filter for this architecture.
func Seccomp() bool { return false }
