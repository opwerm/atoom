//go:build !linux

package socket

import "syscall"

var passingHere []syscall.Errno
