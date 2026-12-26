package notify

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	notifyv1alpha1 "atoom.id/notify/gen/atoom/notify/v1alpha1"
	"atoom.id/notify/gen/atoom/notify/v1alpha1/notifyv1alpha1connect"
)

// Outcome is what a host knows after a send.
type Outcome int

const (
	// Unknown means: the message may or may not have been taken: the driver said so, or the call failed with no word of the port (a cut
	// connection, the host's own deadline). It is the zero value. A repeat with the same idempotency key sends nothing twice while
	// the driver runs; a new key may send a second copy.
	Unknown Outcome = iota
	// Accepted means: the provider took it. Nobody is said to have received or read it.
	Accepted
	// Counted means: the template is counted and not delivered.
	Counted
	// Refused means: nothing was sent. Retry says whether the same request may pass with nobody changing anything.
	Refused
)

// Result is the result of [Send].
type Result struct {
	Outcome   Outcome
	Reason    string        // Refused: the reason of the port, or of the socket guard
	Retry     bool          // Refused: the same request may pass later
	Wait      time.Duration // quota: not before this time has passed
	Reference string        // Accepted
	Time      time.Time     // Accepted
	// RecipientsRefused is, for Accepted, how many recipients of the destination the provider refused.
	RecipientsRefused int
	Locale            string // Accepted and Unknown, as the driver said
	Err               error  // the error of the call, or nil
}

// Send makes one call of Send and sorts its result. A host must go on whatever it says.
func Send(ctx context.Context, client notifyv1alpha1connect.NotifyServiceClient, req *notifyv1alpha1.SendRequest) Result {
	res, err := client.Send(ctx, connect.NewRequest(req))
	if err != nil {
		return Classify(err)
	}
	switch o := res.Msg.GetOutcome().(type) {
	case *notifyv1alpha1.SendResponse_Accepted:
		return Result{Outcome: Accepted, Reference: o.Accepted.GetReference(), Time: o.Accepted.GetTime().AsTime(), Locale: o.Accepted.GetLocale(),
			RecipientsRefused: int(o.Accepted.GetRecipientsRefused())}
	case *notifyv1alpha1.SendResponse_Unknown:
		return Result{Outcome: Unknown, Locale: o.Unknown.GetLocale()}
	case *notifyv1alpha1.SendResponse_Counted:
		return Result{Outcome: Counted}
	}
	return Result{Outcome: Unknown} // an outcome of a newer driver
}

// Classify sorts the error of a call of Send by its reason, and by nothing else: an error with no reason says nothing about the
// message.
func Classify(err error) Result {
	r := Result{Outcome: Unknown, Err: err}
	reason, ok := refusal.Reason(err)
	if !ok {
		return r
	}
	// "token" and "keys" are the reasons of the network listener that a new try can cure.
	r.Outcome, r.Reason, r.Retry = Refused, reason, retryable[reason] || reason == "token" || reason == "keys"
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		for _, d := range cerr.Details() {
			if v, derr := d.Value(); derr == nil {
				if w, ok := v.(*notifyv1alpha1.Wait); ok {
					r.Wait = time.Duration(min(w.GetWaitMs(), uint64(31*24*time.Hour/time.Millisecond))) * time.Millisecond
				}
			}
		}
	}
	return r
}
