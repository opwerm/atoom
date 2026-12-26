package sentence

import (
	"context"
	"strconv"

	"atoom.id/socket"
)

// Caller is the name of the caller of the call of ctx, as a configuration writes it: "uid:<number>" on a UNIX socket, and
// "sa:<namespace>/<name>" on a network listener. It is false outside a server of atoom.id/socket; a host that mounts a handler in a
// server of its own names its callers itself.
func Caller(ctx context.Context) (string, bool) {
	c, ok := socket.CallerFromContext(ctx)
	if !ok {
		return "", false
	}
	switch c.Kind {
	case socket.CallerUnix:
		return "uid:" + strconv.FormatUint(uint64(c.Peer.UID), 10), true
	case socket.CallerWorkload:
		return c.Workload.String(), true
	}
	return "", false
}
