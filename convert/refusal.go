package convert

import (
	"connectrpc.com/connect"

	"atoom.id/common/refusal"
)

// The reasons of a refusal of this port, the closed list of the contract.
const (
	ReasonBound     = "bound"     // the file is larger than a limit
	ReasonKind      = "kind"      // not a file of a kind this driver reads
	ReasonEncrypted = "encrypted" // it needs a password
	ReasonBroken    = "broken"    // the engine ended with a normal error exit
	ReasonSlow      = "slow"      // it took longer than the driver's limit
	ReasonKilled    = "killed"    // the engine was killed and nothing says why
	ReasonBusy      = "busy"      // the driver has no free place
	ReasonEngine    = "engine"    // the driver or its engine cannot work
	ReasonSchema    = "schema"    // the request is wrong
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
}

// jobReasons are the reasons a job may give: those that speak of the file or of the engine. bound is for a limit that shows only
// while the file is read. busy and schema are the gate's.
var jobReasons = map[string]bool{
	ReasonKind: true, ReasonEncrypted: true, ReasonBroken: true, ReasonSlow: true, ReasonKilled: true, ReasonEngine: true,
	ReasonBound: true,
}

// jobRefusal marks a refusal that [Refuse] made. The gate passes on such a refusal and no other: the refusal of another service that
// a job ran into says nothing about the file.
type jobRefusal string

func (r jobRefusal) Error() string { return string(r) }

// Refuse makes the refusal of a [Job]: kind, encrypted, broken, slow, killed, engine or bound. It names no field and holds nothing of
// the file. Any other word becomes engine. The gate keeps it only when the job returns it as it is, wrapped in nothing.
func Refuse(reason string) *connect.Error {
	if !jobReasons[reason] {
		reason = ReasonEngine
	}
	made := refuse(reason, "")
	marked := connect.NewError(made.Code(), jobRefusal(reason))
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
func refusalOfJob(err error) (reason string, ok bool) {
	made, ok := err.(*connect.Error) //nolint:errorlint // only what the job returned directly counts
	if !ok {
		return "", false
	}
	r, ok := made.Unwrap().(jobRefusal) //nolint:errorlint // as above
	return string(r), ok
}

// Class is what a host does after a failed call.
type Class int

const (
	// Unexplained says that the error has no reason of this port (a cut connection, the caller's own deadline). It blames nobody;
	// a host still limits how often one file may end so, with a higher limit, because a file can take a driver down.
	Unexplained Class = iota
	// Never is bound, kind, encrypted and broken: never with this build (bound: again after the limit goes up).
	Never
	// Retry is slow and killed: try a limited number of times.
	Retry
	// Later is busy: try later; it is not counted.
	Later
	// Sick is engine: wait; never counted against the file.
	Sick
	// Bug is schema: the host's request is wrong.
	Bug
)

var classes = map[string]Class{
	ReasonBound: Never, ReasonKind: Never, ReasonEncrypted: Never, ReasonBroken: Never,
	ReasonSlow: Retry, ReasonKilled: Retry,
	ReasonBusy: Later, ReasonEngine: Sick, ReasonSchema: Bug,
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
