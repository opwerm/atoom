//go:build !linux && !darwin

package socket

import "net"

// limitUnsent does nothing here, and there is nothing to warn of: see the Linux version.
func limitUnsent(net.Conn) bool { return true }
