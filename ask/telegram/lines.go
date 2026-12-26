package telegram

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"atoom.id/sentence"
	core "atoom.id/telegram"
)

// The English lines: what a person reads where the configuration has no line of its own.
const (
	AnswerTaken   = "Answer taken."
	AnswerTooLate = "Too late: this question has ended."
	AnswerNot     = "You are not on the list for this question."
	AnswerNotOpen = "This button is not open."
	AnswerHeld    = "Received."

	LineAnswered  = "Answered"
	LineExpired   = "Expired"
	LineCancelled = "Cancelled"
)

const (
	// maxEndingLine is the longest line of an ended question, in UTF-16 units: the message with the longest text of a question, the
	// line that separates them and this line stays within the 4096 Telegram takes.
	maxEndingLine = 90
	// maxNotice is the longest answer to a press (Bot API, "answerCallbackQuery").
	maxNotice = 200
)

// Lines are what a person reads about a question, in one locale. An empty line is the English one.
type Lines struct {
	// Added to the message of an ended question.
	Answered  string `json:"answered,omitempty"`
	Expired   string `json:"expired,omitempty"`
	Cancelled string `json:"cancelled,omitempty"`
	// Told to the person who pressed. NotOpen is also what a press after a restart gets.
	NotOpen   string `json:"notOpen,omitempty"`
	Taken     string `json:"taken,omitempty"`
	TooLate   string `json:"tooLate,omitempty"`
	NotListed string `json:"notListed,omitempty"`
	Held      string `json:"held,omitempty"`
}

var english = Lines{
	Answered: LineAnswered, Expired: LineExpired, Cancelled: LineCancelled,
	NotOpen: AnswerNotOpen, Taken: AnswerTaken, TooLate: AnswerTooLate, NotListed: AnswerNot, Held: AnswerHeld,
}

// fields are the lines of l, each with its name and its longest length.
func (l *Lines) fields() []struct {
	name  string
	value *string
	limit int
} {
	return []struct {
		name  string
		value *string
		limit int
	}{
		{"answered", &l.Answered, maxEndingLine},
		{"expired", &l.Expired, maxEndingLine},
		{"cancelled", &l.Cancelled, maxEndingLine},
		{"notOpen", &l.NotOpen, maxNotice},
		{"taken", &l.Taken, maxNotice},
		{"tooLate", &l.TooLate, maxNotice},
		{"notListed", &l.NotListed, maxNotice},
		{"held", &l.Held, maxNotice},
	}
}

// catalog holds the lines of each locale, every one filled.
type catalog struct {
	byLocale map[string]Lines // keys in lower case
	fallback string
}

// newCatalog checks the lines of a configuration and fills what they leave empty. A line is held to what a sentence of the port is
// held to: one printable line with no link and no token.
func newCatalog(lines map[string]Lines, defaultLocale string) (catalog, error) {
	if defaultLocale == "" {
		defaultLocale = "en"
	}
	c := catalog{byLocale: map[string]Lines{}, fallback: strings.ToLower(defaultLocale)}
	if len(lines) > sentence.MaxLocales {
		return c, errors.New("telegram: too many locales of lines")
	}
	for _, locale := range slices.Sorted(maps.Keys(lines)) {
		if !sentence.ValidLocale(locale) {
			return c, errors.New("telegram: a locale of lines is not a BCP 47 tag such as en or pt-BR")
		}
		if _, twice := c.byLocale[strings.ToLower(locale)]; twice {
			return c, errors.New("telegram: a locale of lines is there twice")
		}
		l := lines[locale]
		own := english
		base := own.fields()
		for i, f := range l.fields() {
			v := *f.value
			if v == "" {
				continue
			}
			if !sentence.Printable(v, false) || strings.TrimSpace(v) != v || sentence.Unsafe(v) || core.UTF16Len(v) > f.limit {
				return c, fmt.Errorf("telegram: the line %q of locale %s is one printable line of at most %d, with no link and no token",
					f.name, locale, f.limit)
			}
			*base[i].value = v
		}
		c.byLocale[strings.ToLower(locale)] = own
	}
	return c, nil
}

// in is the lines of a locale, else those of the default locale, else English.
func (c catalog) in(locale string) Lines {
	for _, l := range []string{strings.ToLower(locale), c.fallback} {
		if lines, ok := c.byLocale[l]; ok {
			return lines
		}
	}
	return english
}
