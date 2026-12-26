package describe

import (
	"errors"
	"strings"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	describev1alpha1 "atoom.id/describe/gen/atoom/describe/v1alpha1"
	"atoom.id/model"
)

// The reasons of a refusal of this port, the closed list of the contract.
const (
	ReasonBound    = model.ReasonBound
	ReasonKind     = model.ReasonKind
	ReasonBroken   = model.ReasonBroken
	ReasonReach    = model.ReasonReach
	ReasonCut      = model.ReasonCut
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
	Never       = model.Never       // bound, kind, broken, declined: not again with this build
	MoreTokens  = model.MoreTokens  // cut
	Retry       = model.Retry       // unfit, slow, killed: a limited number of times; killed after a good sample
	Pace        = model.Pace        // quota: wait
	Later       = model.Later       // busy
	Denied      = model.Denied      // denied: tell a person
	Sick        = model.Sick        // engine: pause and wait, never counted
	Bug         = model.Bug         // schema, reach
)

// Classify sorts the error of a call by its reason, and by nothing else. The reason is "" for [Unexplained].
func Classify(err error) (Class, string) { return model.Classify(err) }

// AttemptOf is the Attempt detail of a refusal: present when the request left the driver for the model. An unset usage means not
// known, not zero.
func AttemptOf(err error) (*describev1alpha1.Attempt, bool) {
	var cerr *connect.Error
	if !errors.As(err, &cerr) {
		return nil, false
	}
	for _, d := range cerr.Details() {
		v, derr := d.Value()
		if derr != nil {
			continue
		}
		if a, ok := v.(*describev1alpha1.Attempt); ok {
			return a, true
		}
	}
	return nil, false
}

// refuse makes a refusal of the port's own. field is the path of the request field at fault, or "".
func refuse(code connect.Code, reason, field string) *connect.Error {
	return refusal.New(code, reason, field)
}

// fields are the names the gate of a model call gives to what is a field of the source here.
var fields = map[string]string{
	"allowed_reach": "source.allowed_reach", "allowed_regions": "source.allowed_regions",
	"picture.media_type": "source.media_type", "picture.size": "source.size",
}

// Refusal is the error of a driver as the contract says it: the refusal of the gate with the field of the source, or the refusal of
// the model call with its Attempt detail. A call that the caller gave up stays as it is. It is for a driver, on the error of
// model.Do.
func Refusal(err error) error {
	var cerr *connect.Error
	if !errors.As(err, &cerr) {
		return refuse(connect.CodeAborted, ReasonKilled, "")
	}
	reason, ok := refusal.Reason(cerr)
	if !ok {
		return cerr
	}
	field, _ := refusal.FieldPath(cerr)
	if f, known := fields[field]; known {
		field = f
	} else if !strings.HasPrefix(field, "source") && field != "chunk" && field != "content" {
		field = ""
	}
	out := refuse(cerr.Code(), reason, field)
	if a, ok := model.AttemptOf(err); ok {
		detail := &describev1alpha1.Attempt{Engine: EngineProto(a.Engine), Build: a.Build, Usage: UsageProto(a.Usage)}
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
