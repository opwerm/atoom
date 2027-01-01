package socket

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"
)

// ErrNotListening is in the error of [WaitFor] when the limit is over and no connection to the socket was accepted.
var ErrNotListening = errors.New("socket: nothing is listening")

// waitStep is the pause between two looks of WaitFor.
const waitStep = 100 * time.Millisecond

// WaitFor returns nil once something accepts a connection on the UNIX socket at path: for a program that starts beside the one that
// serves it. It looks at once and then every 100 ms, the last time when limit is over; a limit of 0 or less is one look. A socket file
// with nobody behind it is not listening. Each look opens a connection and closes it, and sends nothing.
//
// When the limit is over the error is ErrNotListening, with the error of the last look behind it. When ctx ends, it is ctx.Err().
func WaitFor(ctx context.Context, path string, limit time.Duration) error {
	var dialer net.Dialer
	begun := time.Now()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		conn, err := dialer.DialContext(ctx, "unix", path)
		if err == nil {
			_ = conn.Close() // nothing was sent: there is nothing to lose
			return nil
		}
		if ended := ctx.Err(); ended != nil {
			return ended
		}
		left := limit - time.Since(begun)
		if left <= 0 {
			return fmt.Errorf("%w: %w", ErrNotListening, err)
		}
		pause := time.NewTimer(min(left, waitStep))
		select {
		case <-ctx.Done():
			pause.Stop()
			return ctx.Err()
		case <-pause.C:
		}
	}
}
