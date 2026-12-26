// Package plain is a driver of the ask port for tests only: it shows nothing to anyone and keeps what it was given, takes presses
// from the test, and can be told to refuse or to stay silent. No release holds it: what it takes as an answer comes from whoever can
// call it.
package plain

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"time"

	"atoom.id/ask"
	"atoom.id/ask/conformance"
)

// TextLimit is the longest text the driver takes.
const TextLimit = 4096

// maxKept is the most questions it keeps.
const maxKept = 1000

// Driver keeps what it was given. It is an [ask.Driver] and a [conformance.Sink]. Set Service to the service that serves it before
// a press.
type Driver struct {
	Service *ask.Service

	mu     sync.Mutex
	posted []conformance.Posted
	next   conformance.Behaviour
}

var (
	_ ask.Driver       = (*Driver)(nil)
	_ conformance.Sink = (*Driver)(nil)
)

// TextLimit implements [ask.Driver].
func (*Driver) TextLimit() int { return TextLimit }

// CheckDestination takes any address and numeric people.
func (*Driver) CheckDestination(_, people []string) error {
	for _, p := range people {
		if _, err := strconv.ParseUint(p, 10, 63); err != nil {
			return errors.New("plain: a person is a numeric user id")
		}
	}
	return nil
}

// Post keeps the question.
func (d *Driver) Post(ctx context.Context, q ask.Question) (string, error) {
	if ctx.Err() != nil {
		return "", ask.Refuse(ask.ReasonEngine, 0)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	next := d.next
	d.next = ""
	switch next {
	case conformance.Denied:
		return "", ask.Refuse(ask.ReasonDenied, 0)
	case conformance.Engine:
		return "", ask.Refuse(ask.ReasonEngine, 0)
	case conformance.Quota:
		return "", ask.Refuse(ask.ReasonQuota, time.Minute)
	}
	if len(d.posted) >= maxKept {
		return "", ask.Refuse(ask.ReasonEngine, 0)
	}
	ref := "plain-" + strconv.Itoa(len(d.posted)+1)
	d.posted = append(d.posted, conformance.Posted{ID: q.ID, Text: q.Text, Labels: slices.Clone(q.Labels), Reference: ref})
	if next == conformance.Silent {
		return "", ask.ErrUnknown
	}
	return ref, nil
}

// Finish marks the buttons as removed.
func (d *Driver) Finish(_ context.Context, _ []string, reference string, how ask.Ending) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.posted {
		if d.posted[i].Reference == reference {
			d.posted[i].Ended = how.String()
		}
	}
	return nil
}

// Posted implements [conformance.Sink].
func (d *Driver) Posted(context.Context) ([]conformance.Posted, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.posted), nil
}

// Press implements [conformance.Sink].
func (d *Driver) Press(_ context.Context, p ask.Press) (ask.Verdict, error) {
	if d.Service == nil {
		return 0, errors.New("plain: no service")
	}
	return d.Service.Answer(p), nil
}

// Next implements [conformance.Sink].
func (d *Driver) Next(_ context.Context, b conformance.Behaviour) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.next = b
	return nil
}
