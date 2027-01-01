package start

import (
	"context"
	"errors"
	"syscall"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
)

// Temporary gives the reason why the call that failed with err may succeed the next time, and "" when nothing says so. It fits the
// again of [Wait.Do].
//
//   - "unavailable": the other side answered with the Connect code unavailable.
//   - "no answer in time": the code deadline_exceeded, or context.DeadlineExceeded.
//   - "connection lost": the code unavailable made by the client itself (connect.IsWireError is false), as when no connection came or
//     it broke. A failed TLS handshake is one of these, and so is an HTTP 429, 502, 503 or 504 without a Connect error in it.
//     So is a reset connection or a broken pipe (ECONNRESET, EPIPE), which Connect gives the code canceled, also on the client.
//   - "busy": the refusal "busy" of an atoom port, with the code resource_exhausted.
//   - "locked": the refusal "locked", with the code failed_precondition.
//
// A cancelled context is not temporary.
func Temporary(err error) string {
	if err == nil || errors.Is(err, context.Canceled) {
		return ""
	}
	code := connect.CodeOf(err) // unknown for an error that is not Connect's
	reason, refused := refusal.Reason(err)
	switch {
	case reason == "busy" && code == connect.CodeResourceExhausted, reason == "locked" && code == connect.CodeFailedPrecondition:
		return reason
	case code == connect.CodeDeadlineExceeded || errors.Is(err, context.DeadlineExceeded):
		return "no answer in time"
	case code == connect.CodeCanceled && !connect.IsWireError(err) &&
		(errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)):
		return "connection lost"
	case code != connect.CodeUnavailable:
		return ""
	// A refusal is an answer, also one that a driver in the same process gave; a transport error never carries one.
	case refused || connect.IsWireError(err):
		return "unavailable"
	default:
		return "connection lost"
	}
}
