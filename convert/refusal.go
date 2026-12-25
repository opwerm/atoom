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

// Refuse makes the refusal of a reason, with its code. field is the path of the request field at fault, or "". Neither holds anything
// of a file. A word that is not a reason of this port is a fault of the driver and becomes engine.
func Refuse(reason, field string) *connect.Error {
	code, ok := codes[reason]
	if !ok {
		reason, code, field = ReasonEngine, connect.CodeUnavailable, ""
	}
	return refusal.New(code, reason, field)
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
