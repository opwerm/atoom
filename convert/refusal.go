package convert

import (
	"errors"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/common/refusal"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
)

// The reasons of a refusal of this port, the closed list of the contract.
const (
	ReasonBound     = "bound"     // the file is larger than a limit
	ReasonKind      = "kind"      // not a file of a kind this driver reads
	ReasonEncrypted = "encrypted" // it needs a password
	ReasonBroken    = "broken"    // the engine ended with a normal error exit
	ReasonSlow      = "slow"      // it took longer than the driver's limit
	ReasonKilled    = "killed"    // the engine or the model server failed on it and nothing says why
	ReasonBusy      = "busy"      // the driver has no free place
	ReasonEngine    = "engine"    // the driver, its engine or its model server cannot work now
	ReasonSchema    = "schema"    // the request is wrong
	ReasonReach     = "reach"     // the driver sends further than the call allows
	ReasonDeclined  = "declined"  // the model or a filter would not answer
	ReasonQuota     = "quota"     // the service takes no more calls now
	ReasonDenied    = "denied"    // the service refuses the account or the credential
)

var codes = map[string]connect.Code{
	ReasonBound:     connect.CodeFailedPrecondition,
	ReasonKind:      connect.CodeFailedPrecondition,
	ReasonEncrypted: connect.CodeFailedPrecondition,
	ReasonBroken:    connect.CodeFailedPrecondition,
	ReasonSlow:      connect.CodeDeadlineExceeded,
	ReasonKilled:    connect.CodeAborted,
	ReasonBusy:      connect.CodeResourceExhausted,
	ReasonEngine:    connect.CodeUnavailable,
	ReasonSchema:    connect.CodeInvalidArgument,
	ReasonReach:     connect.CodeFailedPrecondition,
	ReasonDeclined:  connect.CodeFailedPrecondition,
	ReasonQuota:     connect.CodeResourceExhausted,
	ReasonDenied:    connect.CodePermissionDenied,
}

// jobReasons are the reasons a job may give: those that speak of the file or of the engine. bound is for a limit that shows only
// while the file is read. busy, reach and schema are the gate's.
var jobReasons = map[string]bool{
	ReasonKind: true, ReasonEncrypted: true, ReasonBroken: true, ReasonSlow: true, ReasonKilled: true, ReasonEngine: true,
	ReasonBound: true, ReasonDeclined: true, ReasonQuota: true, ReasonDenied: true,
}

// jobRefusal marks a refusal that [Refuse] or [RefuseSent] made. The gate passes on such a refusal and no other: the refusal of
// another service that a job ran into says nothing about the file.
type jobRefusal struct {
	reason  string
	field   string // the request field at fault, for schema alone
	attempt *convertv1alpha1.Attempt
}

func (r *jobRefusal) Error() string { return r.reason }

// RefuseFirstPage is the refusal of a [Job] whose file has fewer pages than Source.first_page: schema. Only the job sees it.
func RefuseFirstPage() *connect.Error { return refuseField("source.first_page") }

// RefusePages is the refusal of a [DrawJob] that was asked for a page beyond its file: schema.
func RefusePages() *connect.Error { return refuseField("source.pages") }

// refuseField is a job's schema refusal: field is a fixed path of the request, so it holds nothing of the file.
func refuseField(field string) *connect.Error {
	made := refuse(ReasonSchema, field)
	marked := connect.NewError(made.Code(), &jobRefusal{reason: ReasonSchema, field: field})
	for _, d := range made.Details() {
		marked.AddDetail(d)
	}
	return marked
}

// Refuse makes the refusal of a [Job]: kind, encrypted, broken, slow, killed, engine, bound, declined, quota or denied. It names no
// field and holds nothing of the file. Any other word becomes killed. The gate keeps it only when the job returns it as it is,
// wrapped in nothing.
func Refuse(reason string) *connect.Error { return RefuseSent(reason, nil) }

// RefuseSent is [Refuse] for a job that had already sent the file to a model or a service: attempt says what that was and what it
// counted, and becomes the Attempt detail of the refusal. It holds nothing of the file or of the answer.
func RefuseSent(reason string, attempt *convertv1alpha1.Attempt) *connect.Error {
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

// refusalOfJob is what a job's error says, when [Refuse] or one of its kin made it.
func refusalOfJob(err error) (*jobRefusal, bool) {
	made, ok := err.(*connect.Error) //nolint:errorlint // only what the job returned directly counts
	if !ok {
		return nil, false
	}
	r, ok := made.Unwrap().(*jobRefusal) //nolint:errorlint // as above
	return r, ok
}

// AttemptOf is the Attempt detail of a refusal: present when the file left the driver for a model or a service. An unset usage means
// not known, not zero.
func AttemptOf(err error) (*convertv1alpha1.Attempt, bool) {
	var cerr *connect.Error
	if !errors.As(err, &cerr) {
		return nil, false
	}
	for _, d := range cerr.Details() {
		v, derr := d.Value()
		if derr != nil {
			continue
		}
		if a, ok := v.(*convertv1alpha1.Attempt); ok {
			return a, true
		}
	}
	return nil, false
}

// Class is what a host does after a failed call.
type Class int

const (
	// Unexplained says that the error has no reason of this port (a cut connection, the caller's own deadline). It blames nobody;
	// a host still limits how often one file may end so, with a higher limit, because a file can take a driver down.
	Unexplained Class = iota
	// Never is bound, kind, encrypted, broken and declined: never with this build (bound: again after the limit goes up).
	Never
	// Retry is slow and killed: try a limited number of times. Before a killed is counted, a host sends a small sample that it knows
	// is good: if that fails too, it was the server.
	Retry
	// Later is busy: try later; it is not counted.
	Later
	// Sick is engine: pause the task and wait; never counted against the file.
	Sick
	// Bug is schema and reach: the host's request, or its wiring or settings, is wrong.
	Bug
	// Pace is quota: wait (the attempt may say how long) and slow down.
	Pace
	// Denied is denied: stop using this driver and tell a person. Never counted against the file.
	Denied
)

var classes = map[string]Class{
	ReasonBound: Never, ReasonKind: Never, ReasonEncrypted: Never, ReasonBroken: Never, ReasonDeclined: Never,
	ReasonSlow: Retry, ReasonKilled: Retry,
	ReasonBusy: Later, ReasonEngine: Sick, ReasonSchema: Bug, ReasonReach: Bug, ReasonQuota: Pace, ReasonDenied: Denied,
}

// Classify sorts the error of a call of the port by its reason, and by nothing else: the code alone says nothing about the file. The
// reason is "" for [Unexplained].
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
