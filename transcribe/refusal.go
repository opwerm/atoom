package transcribe

import (
	"errors"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/common/refusal"
	"atoom.id/model"
	transcribev1alpha1 "atoom.id/transcribe/gen/atoom/transcribe/v1alpha1"
)

// The reasons of a refusal of this port, the closed list of the contract.
const (
	ReasonBound    = model.ReasonBound    // over a limit
	ReasonKind     = model.ReasonKind     // not a recording of a kind this driver takes
	ReasonBroken   = model.ReasonBroken   // the engine cannot read this recording
	ReasonSlow     = model.ReasonSlow     // it took longer than the driver's limit
	ReasonKilled   = model.ReasonKilled   // the engine or the model server failed on it and nothing says why
	ReasonBusy     = model.ReasonBusy     // the driver has no free place
	ReasonEngine   = model.ReasonEngine   // the driver, its engine or its model server cannot work now
	ReasonSchema   = model.ReasonSchema   // the request is wrong
	ReasonReach    = model.ReasonReach    // the driver sends further than the call allows
	ReasonDeclined = model.ReasonDeclined // the model or a filter would not answer
	ReasonQuota    = model.ReasonQuota    // the service takes no more calls now
	ReasonDenied   = model.ReasonDenied   // the service refuses the account or the credential
)

var codes = map[string]connect.Code{
	ReasonBound:    connect.CodeFailedPrecondition,
	ReasonKind:     connect.CodeFailedPrecondition,
	ReasonBroken:   connect.CodeFailedPrecondition,
	ReasonSlow:     connect.CodeDeadlineExceeded,
	ReasonKilled:   connect.CodeAborted,
	ReasonBusy:     connect.CodeResourceExhausted,
	ReasonEngine:   connect.CodeUnavailable,
	ReasonSchema:   connect.CodeInvalidArgument,
	ReasonReach:    connect.CodeFailedPrecondition,
	ReasonDeclined: connect.CodeFailedPrecondition,
	ReasonQuota:    connect.CodeResourceExhausted,
	ReasonDenied:   connect.CodePermissionDenied,
}

// jobReasons are the reasons a job may give: those that speak of the recording or of the engine. bound is for a limit that shows
// only once the recording is read. busy, reach and schema are the gate's.
var jobReasons = map[string]bool{
	ReasonKind: true, ReasonBroken: true, ReasonSlow: true, ReasonKilled: true, ReasonEngine: true, ReasonBound: true,
	ReasonDeclined: true, ReasonQuota: true, ReasonDenied: true,
}

// jobRefusal marks a refusal that [Refuse] or [RefuseSent] made. The gate passes on such a refusal and no other: the refusal of
// another service that a job ran into says nothing about the recording.
type jobRefusal struct {
	reason  string
	attempt *transcribev1alpha1.Attempt
}

func (r *jobRefusal) Error() string { return r.reason }

// Refuse makes the refusal of a [Job]: kind, broken, slow, killed, engine, bound, declined, quota or denied. It names no field and
// holds nothing of the recording. Any other word becomes killed. The gate keeps it only when the job returns it as it is, wrapped
// in nothing.
func Refuse(reason string) *connect.Error { return RefuseSent(reason, nil) }

// RefuseSent is [Refuse] for a job that had already sent the recording to a model or a service: attempt says what that was and
// what it counted, and becomes the Attempt detail of the refusal. It holds nothing of the recording or of the answer.
func RefuseSent(reason string, attempt *transcribev1alpha1.Attempt) *connect.Error {
	if !jobReasons[reason] {
		reason = ReasonKilled
	}
	made := refuse(reason, "")
	marked := connect.NewError(made.Code(), &jobRefusal{reason: reason, attempt: proto.CloneOf(attempt)})
	for _, d := range made.Details() {
		marked.AddDetail(d)
	}
	return marked
}

// refuse makes a refusal of the port's own. field is the path of the request field at fault, or "".
func refuse(reason, field string) *connect.Error {
	return refusal.New(codes[reason], reason, field)
}

// refusalOfJob is the reason of an error that a job returned, when [Refuse] made it.
func refusalOfJob(err error) (reason string, attempt *transcribev1alpha1.Attempt, ok bool) {
	made, ok := err.(*connect.Error) //nolint:errorlint // only what the job returned directly counts
	if !ok {
		return "", nil, false
	}
	r, ok := made.Unwrap().(*jobRefusal) //nolint:errorlint // as above
	if !ok {
		return "", nil, false
	}
	return r.reason, r.attempt, true
}

// AttemptOf is the Attempt detail of a refusal: present when the recording left the driver for a model or a service. An unset
// usage means not known, not zero.
func AttemptOf(err error) (*transcribev1alpha1.Attempt, bool) {
	var cerr *connect.Error
	if !errors.As(err, &cerr) {
		return nil, false
	}
	for _, d := range cerr.Details() {
		v, derr := d.Value()
		if derr != nil {
			continue
		}
		if a, ok := v.(*transcribev1alpha1.Attempt); ok {
			return a, true
		}
	}
	return nil, false
}

// Class is what a host does after a failed call.
type Class = model.Class

// The classes, as in atoom.id/model.
const (
	Unexplained = model.Unexplained // no reason of this port: it blames nobody
	Never       = model.Never       // bound, kind, broken, declined: not again with this build
	Retry       = model.Retry       // slow, killed: a limited number of times; killed after a good sample
	Pace        = model.Pace        // quota: wait
	Later       = model.Later       // busy
	Denied      = model.Denied      // denied: tell a person
	Sick        = model.Sick        // engine: pause and wait, never counted
	Bug         = model.Bug         // schema, reach
)

// Classify sorts the error of a call of the port by its reason, and by nothing else: the code alone says nothing about the
// recording. The reason is "" for [Unexplained].
func Classify(err error) (Class, string) {
	class, reason := model.Classify(err)
	if _, ours := codes[reason]; !ours {
		return Unexplained, ""
	}
	return class, reason
}
