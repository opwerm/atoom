package embed

import (
	"errors"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
	"atoom.id/model"
)

// The reasons of a refusal of this port, the closed list of the contract. An item is refused with bound, broken, declined, unfit or
// killed.
const (
	ReasonBound    = model.ReasonBound
	ReasonBroken   = model.ReasonBroken
	ReasonReach    = model.ReasonReach
	ReasonDeclined = model.ReasonDeclined
	ReasonUnfit    = model.ReasonUnfit
	ReasonSlow     = model.ReasonSlow
	ReasonQuota    = model.ReasonQuota
	ReasonBusy     = model.ReasonBusy
	ReasonDenied   = model.ReasonDenied
	ReasonEngine   = model.ReasonEngine
	ReasonKilled   = model.ReasonKilled
	ReasonSchema   = model.ReasonSchema
)

// Class is what a host does after a failed call.
type Class = model.Class

// The classes, as in atoom.id/model.
const (
	Unexplained = model.Unexplained // no reason of this port: it blames nobody
	Never       = model.Never       // bound, broken, declined: not again with this build
	Retry       = model.Retry       // unfit, slow, killed: a limited number of times; killed after a good sample
	Pace        = model.Pace        // quota: wait
	Later       = model.Later       // busy
	Denied      = model.Denied      // denied: tell a person
	Sick        = model.Sick        // engine: pause and wait, never counted
	Bug         = model.Bug         // schema, reach
)

// Classify sorts the error of a call by its reason, and by nothing else. The reason is "" for [Unexplained]. The reason of a refused
// item is sorted the same way.
func Classify(err error) (Class, string) { return model.Classify(err) }

// AttemptOf is the Attempt detail of a refusal: present when the request left the driver for the model. An unset usage means not
// known, not zero.
func AttemptOf(err error) (*embedv1alpha1.Attempt, bool) {
	var cerr *connect.Error
	if !errors.As(err, &cerr) {
		return nil, false
	}
	for _, d := range cerr.Details() {
		v, derr := d.Value()
		if derr != nil {
			continue
		}
		if a, ok := v.(*embedv1alpha1.Attempt); ok {
			return a, true
		}
	}
	return nil, false
}

// refuse makes a refusal of the service's own. field is the path of the request field at fault, or "".
func refuse(code connect.Code, reason, field string) *connect.Error {
	return refusal.New(code, reason, field)
}

// itemReason holds the word of a backend to those an item may be refused with.
func itemReason(reason string) string {
	switch reason {
	case ReasonBound, ReasonBroken, ReasonDeclined, ReasonUnfit, ReasonKilled:
		return reason
	}
	return ReasonKilled
}

// outward is the error of the gate as the contract says it: with the field of the request, and the Attempt in the detail of this
// port. A call that the caller gave up stays as it is.
func outward(err error) error {
	var field string
	if cerr := (*connect.Error)(nil); errors.As(err, &cerr) {
		field, _ = refusal.FieldPath(cerr)
	}
	// The gate's other fields are of the task it was given here, not of the request.
	if field != "allowed_reach" && field != "allowed_regions" {
		field = ""
	}
	return withField(err, field)
}

// withField is the refusal err with field as the request's, and the Attempt in the detail of this port. An error with no reason
// stays as it is.
func withField(err error, field string) error {
	var cerr *connect.Error
	if !errors.As(err, &cerr) {
		return refuse(connect.CodeAborted, ReasonKilled, "")
	}
	reason, ok := refusal.Reason(cerr)
	if !ok {
		return cerr
	}
	out := refuse(cerr.Code(), reason, field)
	if a, ok := model.AttemptOf(err); ok {
		detail := &embedv1alpha1.Attempt{Engine: engineProto(a.Engine), Build: a.Build, Usage: usageProto(a.Usage)}
		if a.RetryAfter > 0 {
			ms := uint64(a.RetryAfter.Milliseconds()) //nolint:gosec // above 0
			detail.RetryAfterMs = &ms
		}
		if d, derr := connect.NewErrorDetail(detail); derr == nil {
			out.AddDetail(d)
		}
	}
	return out
}
