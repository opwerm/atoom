package socket

import "syscall"

// passingHere is what accept(2) of Linux has beside the others.
var passingHere = []syscall.Errno{syscall.ENONET}
