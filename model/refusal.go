package model

import (
	"errors"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
)

// The reasons of a refusal of an AI task, a closed list.
const (
	ReasonBound    = "bound"    // over a limit
	ReasonKind     = "kind"     // a picture of a kind that is not taken
	ReasonBroken   = "broken"   // a picture that cannot be decoded
	ReasonReach    = "reach"    // the driver sends further than the call allows
	ReasonCut      = "cut"      // the token limit ended the answer, with a schema or before any text
	ReasonDeclined = "declined" // the model or a filter would not answer
	ReasonUnfit    = "unfit"    // the answer does not fit the schema, or is empty
	ReasonSlow     = "slow"     // longer than the driver's limit
	ReasonQuota    = "quota"    // the service takes no more calls now
	ReasonBusy     = "busy"     // the driver has no free place
	ReasonDenied   = "denied"   // the service refuses the account or the credential
	ReasonEngine   = "engine"   // the model server or the driver's engine cannot work now: not reached, loading, a failed self-check
	ReasonKilled   = "killed"   // the request got there, or the driver was at work on it, and failed with nothing to say why
	ReasonSchema   = "schema"   // the request is wrong
)

var codes = map[string]connect.Code{
	ReasonBound:    connect.CodeFailedPrecondition,
	ReasonKind:     connect.CodeFailedPrecondition,
	ReasonBroken:   connect.CodeFailedPrecondition,
	ReasonReach:    connect.CodeFailedPrecondition,
	ReasonCut:      connect.CodeFailedPrecondition,
	ReasonDeclined: connect.CodeFailedPrecondition,
	ReasonUnfit:    connect.CodeAborted,
	ReasonSlow:     connect.CodeDeadlineExceeded,
	ReasonQuota:    connect.CodeResourceExhausted,
	ReasonBusy:     connect.CodeResourceExhausted,
	ReasonDenied:   connect.CodePermissionDenied,
	ReasonEngine:   connect.CodeUnavailable,
	ReasonSchema:   connect.CodeInvalidArgument,
	ReasonKilled:   connect.CodeAborted,
}

// jobReasons are the reasons a driver's call may give. busy, reach, kind, broken and schema are the gate's.
var jobReasons = map[string]bool{
	ReasonBound: true, ReasonCut: true, ReasonDeclined: true, ReasonUnfit: true, ReasonSlow: true, ReasonQuota: true,
	ReasonDenied: true, ReasonEngine: true, ReasonKilled: true,
}

// jobRefusal marks a refusal that [Refuse] made. The gate passes on such a refusal and no other.
type jobRefusal struct {
	reason  string
	attempt *Attempt
}

func (r *jobRefusal) Error() string { return r.reason }

// Refuse makes the refusal of a driver's call: bound, cut, declined, unfit, slow, quota, denied, engine or killed; any other word
// becomes killed. attempt is set when the request left the driver for the model, and nil when it did not. It holds nothing of the request or
// the answer. The gate keeps it only when the call returns it as it is, wrapped in nothing.
func Refuse(reason string, attempt *Attempt) *connect.Error {
	if !jobReasons[reason] {
		reason = ReasonKilled
	}
	made := connect.NewError(codes[reason], &jobRefusal{reason: reason, attempt: attempt})
	for _, d := range refuse(reason, "").Details() {
		made.AddDetail(d)
	}
	return made
}

// refuse makes a refusal with no attempt. field is the field at fault, or "".
func refuse(reason, field string) *connect.Error { return refusal.New(codes[reason], reason, field) }

func refusalOfJob(err error) (*jobRefusal, bool) {
	made, ok := err.(*connect.Error) //nolint:errorlint // only what the call returned directly counts
	if !ok {
		return nil, false
	}
	r, ok := made.Unwrap().(*jobRefusal) //nolint:errorlint // as above
	return r, ok
}

// AttemptOf is the attempt of a refusal in the process that made it: a port's handler puts it into the detail of its contract. An
// unset usage means not known, not zero.
func AttemptOf(err error) (*Attempt, bool) {
	var r *jobRefusal
	if !errors.As(err, &r) || r.attempt == nil {
		return nil, false
	}
	return r.attempt, true
}

// Class is what a host does after a failed call.
type Class int

const (
	// Unexplained says that the error has no reason of an AI task (a cut connection, the caller's own deadline). It blames nobody.
	// The request may have reached the model.
	Unexplained Class = iota
	// Never is bound, kind, broken and declined: not again with this build (bound: again with less input or a higher limit).
	Never
	// MoreTokens is cut: again only with a driver that allows more output tokens.
	MoreTokens
	// Retry is unfit, slow and killed: try a limited number of times. Before a killed is counted, a host sends a small sample that it
	// knows is good: if that fails too, it was the server.
	Retry
	// Pace is quota: wait (the attempt may say how long) and slow down.
	Pace
	// Later is busy: try later; it is not counted.
	Later
	// Denied is denied: stop using this driver and tell a person. Never counted against the input.
	Denied
	// Sick is engine: pause the task and wait; never counted against the input.
	Sick
	// Bug is schema and reach: the host's request, or its wiring or settings, is wrong.
	Bug
)

var classes = map[string]Class{
	ReasonBound: Never, ReasonKind: Never, ReasonBroken: Never, ReasonDeclined: Never, ReasonCut: MoreTokens,
	ReasonUnfit: Retry, ReasonSlow: Retry, ReasonQuota: Pace, ReasonBusy: Later, ReasonDenied: Denied, ReasonEngine: Sick,
	ReasonKilled: Retry, ReasonSchema: Bug, ReasonReach: Bug,
}

// Classify sorts the error of a call by its reason, and by nothing else. The reason is "" for [Unexplained].
func Classify(err error) (class Class, reason string) {
	r, ok := refusal.Reason(err)
	if !ok {
		return Unexplained, ""
	}
	c, ok := classes[r]
	if !ok {
		return Unexplained, ""
	}
	return c, r
}
