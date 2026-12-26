package ask

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	askv1alpha1 "atoom.id/ask/gen/atoom/ask/v1alpha1"
	"atoom.id/ask/gen/atoom/ask/v1alpha1/askv1alpha1connect"
	"atoom.id/common/refusal"
)

// Outcome is what a host knows after asking.
type Outcome int

const (
	// Unknown means: the question may have been shown, and no question is open for this host: the answer is no. It is the zero value. It
	// covers the driver's unknown and a call that failed with no word of the port.
	Unknown Outcome = iota
	// Opened means: the question is open; [Await] waits for its answer.
	Opened
	// Refused means: nothing was asked. Retry says whether the same request may pass with nobody changing anything.
	Refused
)

// Result is the result of [Ask].
type Result struct {
	Outcome    Outcome
	QuestionID string        // Opened
	ExpiresAt  time.Time     // Opened
	Locale     string        // Opened and Unknown, as the driver said
	Reason     string        // Refused: the reason of the port, or of the socket guard
	Retry      bool          // Refused: the same request may pass later
	Wait       time.Duration // quota: not before this time has passed
	Err        error         // the error of the call, or nil
}

// Ask makes one call of Ask and sorts its result. Everything but Opened means no.
func Ask(ctx context.Context, client askv1alpha1connect.AskServiceClient, req *askv1alpha1.AskRequest) Result {
	res, err := client.Ask(ctx, connect.NewRequest(req))
	if err != nil {
		return Classify(err)
	}
	switch o := res.Msg.GetOutcome().(type) {
	case *askv1alpha1.AskResponse_Opened:
		return Result{Outcome: Opened, QuestionID: o.Opened.GetQuestionId(), ExpiresAt: o.Opened.GetExpiresAt().AsTime(), Locale: o.Opened.GetLocale()}
	case *askv1alpha1.AskResponse_Unknown:
		return Result{Outcome: Unknown, Locale: o.Unknown.GetLocale()}
	}
	return Result{Outcome: Unknown} // an outcome of a newer driver
}

// Classify sorts the error of a call of Ask by its reason, and by nothing else.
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
				if w, ok := v.(*askv1alpha1.Wait); ok {
					r.Wait = time.Duration(min(w.GetWaitMs(), uint64(31*24*time.Hour/time.Millisecond))) * time.Millisecond
				}
			}
		}
	}
	return r
}

// Reply is the one answer of a question, as a host reads it.
type Reply struct {
	Choice    string // the name of the answer
	Person    string // the provider's user id
	At        time.Time
	Reference string
}

// poll is the least time between two calls of Get that found the question open.
const poll = time.Second

// Await waits until the question ends and returns its answer. False means no: the question expired, was cancelled or is unknown, a
// call failed, or ctx ended. It does not tell these apart, and a host does not need to: none of them lets anything through.
//
// An answer is not a proof. Before acting on it, compare what the question named (a digest, a version) with what is about to be done.
func Await(ctx context.Context, client askv1alpha1connect.AskServiceClient, questionID string) (Reply, bool) {
	for {
		wait := MaxWait
		if d, ok := ctx.Deadline(); ok {
			wait = max(0, min(wait, time.Until(d)-poll))
		}
		start := time.Now()
		res, err := client.Get(ctx, connect.NewRequest(&askv1alpha1.GetRequest{QuestionId: questionID, Wait: durationpb.New(wait)}))
		if err != nil {
			return Reply{}, false
		}
		switch s := res.Msg.GetState().(type) {
		case *askv1alpha1.GetResponse_Answered:
			return Reply{
				Choice: s.Answered.GetChoice(), Person: s.Answered.GetPerson(),
				At: s.Answered.GetAnsweredAt().AsTime(), Reference: s.Answered.GetReference(),
			}, true
		case *askv1alpha1.GetResponse_Open:
		default:
			return Reply{}, false
		}
		select {
		case <-ctx.Done():
			return Reply{}, false
		case <-time.After(poll - time.Since(start)):
		}
	}
}
