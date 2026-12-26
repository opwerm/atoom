package notify

import (
	"context"
	"errors"
	"time"
)

// Message is one notice on its way to a provider. To and Text come from the configuration and the checked fields, and To, of a class,
// from the checked recipient. A driver logs neither.
type Message struct {
	To     []string
	Text   string // at most Driver.TextLimit characters; its first line is the first line of the template
	Urgent bool   // a normal notice is sent silently where the provider can
}

// Driver is the provider of the port. A [Service] does everything else.
type Driver interface {
	// TextLimit is the longest text the provider takes, in characters.
	TextLimit() int
	// CheckDestination checks the addresses of a named destination at start. Its error holds no address.
	CheckDestination(to []string) error
	// CheckClass checks the rule of a class at start: what a recipient may be.
	CheckClass(c Class) error
	// Recipient checks the recipient of a call against the class, and returns it in the one form that is sent and remembered. False
	// is the refusal content.
	Recipient(c Class, recipient string) (string, bool)
	// Send makes one try to send, within ctx. A message with several recipients goes to those the provider takes: a recipient
	// that is refused does not silence the others, and is counted in the receipt. It returns the receipt, or one of: a [*SendError] made by [Refuse], when the provider did not take the message; [ErrUnknown], when it
	// was sent and no reply came. Any other error counts as ErrUnknown: it is never sent again by itself. An error holds no
	// recipient, no text, no secret and no word of the provider.
	Send(ctx context.Context, m Message) (Receipt, error)
}

// Mailboxes is what a [Driver] also is when its provider delivers several spellings of a recipient to one receiver. The limit of
// one recipient, and that on the number of different ones, count by what Mailbox returns for a checked recipient; the message still
// goes to the recipient as it was given. A driver that is not one counts each form it returns from Recipient.
type Mailboxes interface {
	Mailbox(recipient string) string
}

// Receipt says that the provider took a message.
type Receipt struct {
	// Reference is the provider's reference of the message. It holds no word of the provider's reply.
	Reference string
	// Refused is how many recipients the provider refused while it took the message for the others.
	Refused int
}

// ErrUnknown says that the message was sent and no reply came.
var ErrUnknown = errors.New("notify: sent, and no reply")

// SendError is a message that the provider did not take.
type SendError struct {
	Reason string        // denied, engine, quota or content
	Wait   time.Duration // quota: how long until the same message may pass
}

// Error names the reason.
func (e *SendError) Error() string { return "notify: " + e.Reason }

// Refuse makes the refusal of a [Driver.Send]: denied, engine, quota (with its wait) or content. Any other word becomes engine.
func Refuse(reason string, wait time.Duration) error {
	switch reason {
	case ReasonDenied, ReasonContent:
		return &SendError{Reason: reason}
	case ReasonQuota:
		return &SendError{Reason: reason, Wait: wait}
	}
	return &SendError{Reason: ReasonEngine}
}
