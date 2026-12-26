package ask

import (
	"context"
	"errors"
	"time"
)

// Question is one question on its way to a provider. To, Text, the labels and People come from the configuration and the checked
// fields. A driver logs none of them (not To, not Text, not Labels, not People), and not the ID either.
type Question struct {
	// ID is 22 random characters of letters, digits, "-" and "_". With the position of a button it fits the 64 bytes of a button's
	// data, and it is all of the request that the data holds.
	ID        string
	To        []string
	Text      string
	Labels    []string // the buttons, in their order; a press names the position, from 0
	Locale    string   // the locale of Text and Labels, for what a driver says about the question
	ExpiresAt time.Time
	// People are the user ids of those who may answer. The service checks every press against them; a driver may use them to
	// keep the presses of others from crowding out theirs.
	People []string
}

// Press is one press of a button as the provider reports it. A driver checks that the chat and the text of the message are those it
// sent, and gives the person by the provider's user id, never a shown name. The data of a press can be other than what the message
// offered: the service checks all of it.
type Press struct {
	ID        string
	Choice    int
	Person    string
	Reference string // the message the button was under
}

// Verdict is what became of a press.
type Verdict int

const (
	// Taken means: it is the answer.
	Taken Verdict = iota + 1
	// TooLate means: the question is answered, cancelled or expired.
	TooLate
	// NotListed means: the person may not answer it.
	NotListed
	// Unrecognized means: no such question, no such choice, or another message. It changed nothing.
	Unrecognized
	// Held means: the question is still being posted. The press is kept and applied when the post returns, if it is of that
	// message; it changes nothing otherwise.
	Held
)

// String is the word of the log.
func (v Verdict) String() string {
	switch v {
	case Taken:
		return "taken"
	case TooLate:
		return "too_late"
	case NotListed:
		return "not_listed"
	case Held:
		return "held"
	default:
		return "unrecognized"
	}
}

// Ending says how a question ended.
type Ending int

const (
	// EndAnswered means: a listed person answered.
	EndAnswered Ending = iota + 1
	// EndExpired means: its time passed.
	EndExpired
	// EndCancelled means: the caller cancelled it.
	EndCancelled
)

// String is the word of the log.
func (e Ending) String() string {
	switch e {
	case EndAnswered:
		return "answered"
	case EndExpired:
		return "expired"
	default:
		return "cancelled"
	}
}

// Driver is the provider of the port. A [Service] does everything else.
//
// A driver hands each press to [Service.Answer], which never blocks on Post: it may be called from inside Post too.
type Driver interface {
	// TextLimit is the longest text the provider takes, in characters.
	TextLimit() int
	// CheckDestination checks the addresses and the listed people of a destination at start. Its error holds neither.
	CheckDestination(to, people []string) error
	// Post makes one try to show the question with its buttons, within ctx. It returns the provider's reference of the message, or
	// one of: a [*PostError] made by [Refuse], when the provider did not take it; [ErrUnknown], when it was sent and no reply came.
	// Any other error counts as ErrUnknown: no question is open then. An error holds no address, no text, no secret and no word of
	// the provider.
	Post(ctx context.Context, q Question) (reference string, err error)
	// Finish removes the buttons of an ended question and says on its message how it ended. It is one try; its failure changes
	// nothing.
	Finish(ctx context.Context, to []string, reference string, how Ending) error
}

// ErrUnknown says that the question was sent and no reply came.
var ErrUnknown = errors.New("ask: sent, and no reply")

// PostError is a question that the provider did not take.
type PostError struct {
	Reason string        // denied, engine or quota
	Wait   time.Duration // quota: how long until the same question may pass
}

// Error names the reason.
func (e *PostError) Error() string { return "ask: " + e.Reason }

// Refuse makes the refusal of a [Driver.Post]: denied, engine or quota (with its wait). Any other word becomes engine.
func Refuse(reason string, wait time.Duration) error {
	switch reason {
	case ReasonDenied:
		return &PostError{Reason: reason}
	case ReasonQuota:
		return &PostError{Reason: reason, Wait: wait}
	}
	return &PostError{Reason: ReasonEngine}
}
