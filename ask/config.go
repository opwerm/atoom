package ask

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"atoom.id/sentence"
)

// The limits of the port.
const (
	DefaultExpiry = 5 * time.Minute
	MaxExpiry     = 15 * time.Minute
	MinExpiry     = time.Second
	MaxWait       = 60 * time.Second
	MinAnswers    = 2
	MaxAnswers    = 4
	LabelLimit    = 32 // characters
	MaxNumber     = 999

	maxTemplates    = 200
	maxDestinations = 100
	maxPeople       = 100
	maxAddresses    = 10
)

// The defaults of a configuration that sets none.
const (
	DefaultOpenPerCaller = 10
	DefaultOpenTotal     = 100
)

// DefaultRate is the limit of the questions of one caller to one destination.
var DefaultRate = sentence.Rate{Count: 30, Per: sentence.Duration(time.Hour)}

// Config is the configuration of a [Service]: what may be asked, of whom and by whom. It holds no secret.
type Config struct {
	// DefaultLocale is the locale every template and label has a text for; "" is "en".
	DefaultLocale string                 `json:"defaultLocale,omitempty"`
	Templates     map[string]Template    `json:"templates"`
	Destinations  map[string]Destination `json:"destinations"`
	// Rate is the limit of the questions of one caller to one destination.
	Rate sentence.Rate `json:"rate,omitempty"`
	// OpenPerCaller and OpenTotal are the open questions at once; 0 is the defaults.
	OpenPerCaller int `json:"openPerCaller,omitempty"`
	OpenTotal     int `json:"openTotal,omitempty"`
}

// Template is one question.
type Template struct {
	Callers []string `json:"callers,omitempty"`
	Answers []Answer `json:"answers"`
	sentence.Template
}

// Answer is one button: a fixed label for each locale, or the number of one field.
type Answer struct {
	Name string            `json:"name"`
	Text map[string]string `json:"text,omitempty"`
	// Field names a number field of the template, from 0 to 999 at most, whose value is the label.
	Field string `json:"field,omitempty"`
}

// Destination is a chat and the people whose press counts.
type Destination struct {
	To      []string      `json:"to"`
	People  []string      `json:"people"` // the provider's user ids
	Callers []string      `json:"callers,omitempty"`
	Rate    sentence.Rate `json:"rate,omitempty"` // replaces Config.Rate
}

type template struct {
	name string
	cfg  Template
	c    *sentence.Compiled
}

type config struct {
	Config
	templates map[string]*template
	textLimit int
	digest    string
}

func compile(cfg Config, d Driver) (*config, error) {
	c := &config{Config: cfg, templates: map[string]*template{}, textLimit: d.TextLimit()}
	if c.textLimit < 1 {
		return nil, errors.New("ask: the driver states no text limit")
	}
	if c.DefaultLocale == "" {
		c.DefaultLocale = "en"
	}
	if !sentence.ValidLocale(c.DefaultLocale) {
		return nil, errors.New("ask: defaultLocale is not a locale")
	}
	switch {
	case len(c.Templates) == 0 || len(c.Destinations) == 0:
		return nil, errors.New("ask: a configuration has at least one template and one destination")
	case len(c.Templates) > maxTemplates || len(c.Destinations) > maxDestinations:
		return nil, errors.New("ask: too many templates or destinations")
	}
	c.Rate = c.Rate.Or(DefaultRate)
	if err := c.Rate.Check(); err != nil {
		return nil, fmt.Errorf("ask: %w", err)
	}
	if c.OpenPerCaller == 0 {
		c.OpenPerCaller = DefaultOpenPerCaller
	}
	if c.OpenTotal == 0 {
		c.OpenTotal = DefaultOpenTotal
	}
	if c.OpenPerCaller < 1 || c.OpenTotal < 1 || c.OpenPerCaller > 1000 || c.OpenTotal > 10_000 {
		return nil, errors.New("ask: openPerCaller is 1 to 1000 and openTotal 1 to 10000")
	}
	for _, name := range slices.Sorted(maps.Keys(c.Templates)) {
		t, err := c.compileTemplate(name, c.Templates[name])
		if err != nil {
			return nil, fmt.Errorf("ask: template %q: %w", name, err)
		}
		c.templates[name] = t
	}
	for _, name := range slices.Sorted(maps.Keys(c.Destinations)) {
		dst := c.Destinations[name]
		err := func() error {
			if !sentence.ValidName(name) {
				return errors.New("not a name")
			}
			if len(dst.To) == 0 || len(dst.To) > maxAddresses || len(dst.People) == 0 || len(dst.People) > maxPeople {
				return fmt.Errorf("1 to %d addresses and 1 to %d people", maxAddresses, maxPeople)
			}
			if err := sentence.CheckCallers(dst.Callers); err != nil {
				return err
			}
			if err := dst.Rate.Or(c.Rate).Check(); err != nil {
				return err
			}
			return d.CheckDestination(slices.Clone(dst.To), slices.Clone(dst.People))
		}()
		if err != nil {
			return nil, fmt.Errorf("ask: destination %q: %w", name, err)
		}
	}
	b, err := json.Marshal(struct {
		L string
		T map[string]Template
	}{c.DefaultLocale, c.Templates})
	if err != nil {
		return nil, fmt.Errorf("ask: %w", err)
	}
	sum := sha256.Sum256(b)
	c.digest = hex.EncodeToString(sum[:6])
	return c, nil
}

func (c *config) compileTemplate(name string, t Template) (*template, error) {
	if !sentence.ValidName(name) {
		return nil, errors.New("not a name (1 to 64 of a-z, 0-9, _ . -)")
	}
	if err := sentence.CheckCallers(t.Callers); err != nil {
		return nil, err
	}
	compiled, err := sentence.Compile(t.Template, c.DefaultLocale, c.textLimit, false)
	if err != nil {
		return nil, err
	}
	if len(t.Answers) < MinAnswers || len(t.Answers) > MaxAnswers {
		return nil, fmt.Errorf("%d to %d answers", MinAnswers, MaxAnswers)
	}
	names, fields := map[string]bool{}, map[string]bool{}
	for _, a := range t.Answers {
		if !sentence.ValidName(a.Name) || names[a.Name] {
			return nil, errors.New("every answer has a name of its own")
		}
		names[a.Name] = true
		if a.Field != "" {
			f, ok := compiled.Field(a.Field)
			if len(a.Text) != 0 || fields[a.Field] || !ok || f.Type != sentence.TypeNumber || *f.Min < 0 || *f.Max > MaxNumber {
				return nil, fmt.Errorf("answer %q: a field label is a number field from 0 to at most %d, used once, and nothing else", a.Name, MaxNumber)
			}
			fields[a.Field] = true
			continue
		}
		if _, ok := a.Text[c.DefaultLocale]; !ok || len(a.Text) > sentence.MaxLocales {
			return nil, fmt.Errorf("answer %q: a text for the default locale %q", a.Name, c.DefaultLocale)
		}
		for locale, label := range a.Text {
			// No white space around: a provider may drop it, and a driver then sees another label than it sent.
			if !sentence.ValidLocale(locale) || label == "" || strings.TrimSpace(label) != label || utf8.RuneCountInString(label) > LabelLimit ||
				!sentence.Printable(label, false) || sentence.Unsafe(label) {
				return nil, fmt.Errorf("answer %q: a label is 1 to %d characters on one line, with no space around it, no link and no secret", a.Name, LabelLimit)
			}
		}
	}
	// Two fixed labels of one locale are never equal.
	for _, locale := range compiled.Locales() {
		seen := map[string]bool{}
		for _, a := range t.Answers {
			if a.Field != "" {
				continue
			}
			label := a.label(locale, c.DefaultLocale, nil)
			if seen[label] {
				return nil, errors.New("two answers have the same label")
			}
			seen[label] = true
		}
	}
	return &template{name: name, cfg: t, c: compiled}, nil
}

// label is the label of an answer in a locale, or in the default one.
func (a Answer) label(locale, fallback string, values map[string]string) string {
	if a.Field != "" {
		return values[a.Field]
	}
	if s, ok := a.Text[locale]; ok {
		return s
	}
	return a.Text[fallback]
}

// labels are the labels of the buttons; false when two are equal, which a person could not tell apart.
func (t *template) labels(locale, fallback string, values map[string]string) ([]string, bool) {
	out := make([]string, 0, len(t.cfg.Answers))
	for _, a := range t.cfg.Answers {
		l := a.label(locale, fallback, values)
		if slices.Contains(out, l) {
			return nil, false
		}
		out = append(out, l)
	}
	return out, true
}

func (t *template) answers() []string {
	out := make([]string, len(t.cfg.Answers))
	for i, a := range t.cfg.Answers {
		out[i] = a.Name
	}
	return out
}
