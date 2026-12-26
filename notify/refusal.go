package notify

import (
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	notifyv1alpha1 "atoom.id/notify/gen/atoom/notify/v1alpha1"
	"atoom.id/sentence"
)

// The reasons of a refusal of this port, the closed list of the contract.
const (
	ReasonSchema      = sentence.ReasonSchema  // the request is wrong
	ReasonContent     = sentence.ReasonContent // a field, the text or the recipient is not allowed
	ReasonBound       = sentence.ReasonBound   // the text is too long
	ReasonTemplate    = "template"             // unknown, or not for this caller
	ReasonDestination = "destination"          // unknown, or not for this caller
	ReasonConflict    = "conflict"             // the key stands for another request
	ReasonQuota       = "quota"                // a limit; the Wait detail says how long
	ReasonDenied      = "denied"               // the provider refuses
	ReasonEngine      = "engine"               // nothing was taken; try again
)

var codes = map[string]connect.Code{
	ReasonSchema:      connect.CodeInvalidArgument,
	ReasonContent:     connect.CodeFailedPrecondition,
	ReasonBound:       connect.CodeFailedPrecondition,
	ReasonTemplate:    connect.CodeNotFound,
	ReasonDestination: connect.CodeNotFound,
	ReasonConflict:    connect.CodeAlreadyExists,
	ReasonQuota:       connect.CodeResourceExhausted,
	ReasonDenied:      connect.CodePermissionDenied,
	ReasonEngine:      connect.CodeUnavailable,
}

// retryable are the reasons after which the same request may pass with nobody changing anything.
var retryable = map[string]bool{ReasonQuota: true, ReasonEngine: true}

// refuse makes a refusal. field is the path of the request field at fault, or "".
func refuse(reason, field string) *connect.Error {
	return refusal.New(codes[reason], reason, field)
}

// refuseQuota is a quota refusal with its Wait detail.
func refuseQuota(wait time.Duration) *connect.Error {
	err := refuse(ReasonQuota, "")
	ms := uint64(max(wait, time.Second) / time.Millisecond)
	if d, derr := connect.NewErrorDetail(&notifyv1alpha1.Wait{WaitMs: ms}); derr == nil {
		err.AddDetail(d)
	}
	return err
}
