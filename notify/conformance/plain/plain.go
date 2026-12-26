// Package plain is a driver of the notify port for tests only: it sends nothing and keeps what it was given, and can be told to
// refuse or to stay silent. No release holds it, and it is no provider: what it keeps is in memory and holds addresses and texts.
package plain

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"time"

	"atoom.id/notify"
	"atoom.id/notify/conformance"
)

// TextLimit is the longest text the driver takes.
const TextLimit = 4096

// maxKept is the most messages it keeps.
const maxKept = 1000

// Driver keeps what it was given. It is a [notify.Driver] and a [conformance.Sink].
type Driver struct {
	mu    sync.Mutex
	taken []conformance.Delivery
	next  conformance.Behaviour
}

var (
	_ notify.Driver    = (*Driver)(nil)
	_ conformance.Sink = (*Driver)(nil)
)

// TextLimit implements [notify.Driver].
func (*Driver) TextLimit() int { return TextLimit }

// CheckDestination takes plain mail addresses.
func (*Driver) CheckDestination(to []string) error {
	for _, a := range to {
		if _, _, ok := notify.MailAddress(a); !ok {
			return errors.New("plain: an address is not one plain mail address")
		}
	}
	return nil
}

// CheckClass takes the allowed domains.
func (*Driver) CheckClass(c notify.Class) error {
	if len(c.Domains) == 0 || slices.ContainsFunc(c.Domains, func(d string) bool { return !notify.MailDomain(d) }) {
		return errors.New("plain: a class names at least one domain")
	}
	return nil
}

// Recipient is one plain address in an allowed domain.
func (*Driver) Recipient(c notify.Class, recipient string) (string, bool) {
	a, domain, ok := notify.MailAddress(recipient)
	return a, ok && slices.Contains(c.Domains, domain)
}

// Send keeps the message.
func (d *Driver) Send(ctx context.Context, m notify.Message) (notify.Receipt, error) {
	if ctx.Err() != nil {
		return notify.Receipt{}, notify.Refuse(notify.ReasonEngine, 0)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	next := d.next
	d.next = ""
	switch next {
	case conformance.Denied:
		return notify.Receipt{}, notify.Refuse(notify.ReasonDenied, 0)
	case conformance.Engine:
		return notify.Receipt{}, notify.Refuse(notify.ReasonEngine, 0)
	case conformance.Quota:
		return notify.Receipt{}, notify.Refuse(notify.ReasonQuota, time.Minute)
	}
	if len(d.taken) >= maxKept {
		return notify.Receipt{}, notify.Refuse(notify.ReasonEngine, 0)
	}
	d.taken = append(d.taken, conformance.Delivery{To: slices.Clone(m.To), Text: m.Text})
	if next == conformance.Silent {
		return notify.Receipt{}, notify.ErrUnknown
	}
	return notify.Receipt{Reference: "plain-" + strconv.Itoa(len(d.taken))}, nil
}

// Taken implements [conformance.Sink].
func (d *Driver) Taken(context.Context) ([]conformance.Delivery, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.taken), nil
}

// Next implements [conformance.Sink].
func (d *Driver) Next(_ context.Context, b conformance.Behaviour) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.next = b
	return nil
}
