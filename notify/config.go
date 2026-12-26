package notify

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"atoom.id/sentence"
)

// The urgencies of a template.
const (
	UrgencyNormal = "normal"
	UrgencyUrgent = "urgent"
)

// The limits of a configuration.
const (
	maxTemplates    = 200
	maxDestinations = 100
	maxClasses      = 50
	maxAddresses    = 100
	maxDomains      = 100
	maxExpected     = 100
)

// HeartbeatField is the one field of the template of a heartbeat: the number of expected timers that started anew at this start,
// because the state file had nothing usable for them.
const HeartbeatField = "started_anew"

// The defaults of a configuration that sets none.
var (
	DefaultRateNormal = sentence.Rate{Count: 60, Per: sentence.Duration(time.Hour)}
	DefaultRateUrgent = sentence.Rate{Count: 30, Per: sentence.Duration(time.Hour)}
	// DefaultRateRecipient is the limit of one recipient of a class, for each caller and urgency.
	DefaultRateRecipient = sentence.Rate{Count: 5, Per: sentence.Duration(time.Hour)}
	// DefaultProbeRecipients is how many different recipients one caller may name.
	DefaultProbeRecipients = sentence.Rate{Count: 100, Per: sentence.Duration(time.Hour)}
	// DefaultProbeRefusals is how many refused sends to a class one caller may make.
	DefaultProbeRefusals = sentence.Rate{Count: 20, Per: sentence.Duration(time.Hour)}
)

// The defaults of the key memory.
const (
	DefaultKeyMemory     = 48 * time.Hour
	DefaultKeysPerCaller = 10_000
)

// Config is the configuration of a [Service]: what may be said, to whom and by whom. It holds no secret.
type Config struct {
	// DefaultLocale is the locale every delivered template has a text for; "" is "en".
	DefaultLocale string                 `json:"defaultLocale,omitempty"`
	Templates     map[string]Template    `json:"templates"`
	Destinations  map[string]Destination `json:"destinations,omitempty"`
	Classes       map[string]Class       `json:"classes,omitempty"`
	// Rates are the limits of one destination and caller, for each urgency.
	Rates Rates `json:"rates,omitempty"`
	// Probe limits what one caller can learn about recipients.
	Probe Probe `json:"probe,omitempty"`
	// KeyMemory is how long an idempotency key is remembered; 0 is [DefaultKeyMemory].
	KeyMemory sentence.Duration `json:"keyMemory,omitempty"`
	// KeysPerCaller is how many keys of one caller are remembered; the oldest goes first. 0 is [DefaultKeysPerCaller].
	KeysPerCaller int        `json:"keysPerCaller,omitempty"`
	Expected      []Expected `json:"expected,omitempty"`
	Heartbeat     *Heartbeat `json:"heartbeat,omitempty"`
	// StateFile keeps the time of the last call of each expected template. It is required with Expected.
	StateFile string `json:"stateFile,omitempty"`
}

// Template is one fixed sentence.
type Template struct {
	Urgency string   `json:"urgency"`
	Callers []string `json:"callers,omitempty"`
	// Counted marks a template that counts and is not delivered.
	Counted bool `json:"counted,omitempty"`
	// Also names a second destination that an urgent template is sent to as well.
	Also string `json:"also,omitempty"`
	sentence.Template
}

// Destination is a named address list or chat.
type Destination struct {
	To      []string `json:"to"`
	Callers []string `json:"callers,omitempty"`
	Rates   Rates    `json:"rates,omitempty"` // replaces the limits of Config.Rates
}

// Class is a rule for who may receive.
type Class struct {
	Callers   []string `json:"callers,omitempty"`
	Templates []string `json:"templates"`
	// Domains are the domains a mail recipient may be in; a driver of another provider takes none.
	Domains []string `json:"domains,omitempty"`
	Rates   Rates    `json:"rates,omitempty"`
	// Recipient is the limit of one recipient, for each caller and urgency.
	Recipient sentence.Rate `json:"recipient,omitempty"`
}

// Rates are the limits of the two urgencies.
type Rates struct {
	Normal sentence.Rate `json:"normal,omitempty"`
	Urgent sentence.Rate `json:"urgent,omitempty"`
}

func (r Rates) or(d Rates) Rates {
	return Rates{Normal: r.Normal.Or(d.Normal), Urgent: r.Urgent.Or(d.Urgent)}
}

func (r Rates) of(urgent bool) sentence.Rate {
	if urgent {
		return r.Urgent
	}
	return r.Normal
}

// Probe are the limits on the recipients and the refusals of one caller.
type Probe struct {
	Recipients sentence.Rate `json:"recipients,omitempty"`
	Refusals   sentence.Rate `json:"refusals,omitempty"`
}

// Expected is a template that a caller sends at least every so often, and the notice that goes out when none came.
type Expected struct {
	Template    string            `json:"template"`
	Caller      string            `json:"caller"`
	Every       sentence.Duration `json:"every"`
	Notice      string            `json:"notice"`      // an urgent template with no field
	Destination string            `json:"destination"` // a named one
}

// Heartbeat is a template sent at a fixed interval, counted from the start.
type Heartbeat struct {
	Template    string            `json:"template"` // its one field is the number HeartbeatField
	Destination string            `json:"destination"`
	Every       sentence.Duration `json:"every"`
}

type template struct {
	name   string
	cfg    Template
	urgent bool
	c      *sentence.Compiled // nil fields and no text for a counted template without text
}

type config struct {
	Config
	templates map[string]*template
	textLimit int
	digest    string // of the templates
}

func compile(cfg Config, d Driver) (*config, error) {
	c := &config{Config: cfg, templates: map[string]*template{}, textLimit: d.TextLimit()}
	if c.textLimit < 1 {
		return nil, errors.New("notify: the driver states no text limit")
	}
	if c.DefaultLocale == "" {
		c.DefaultLocale = "en"
	}
	if !sentence.ValidLocale(c.DefaultLocale) {
		return nil, errors.New("notify: defaultLocale is not a locale")
	}
	switch {
	case len(c.Templates) == 0:
		return nil, errors.New("notify: no template")
	case len(c.Templates) > maxTemplates || len(c.Destinations) > maxDestinations || len(c.Classes) > maxClasses || len(c.Expected) > maxExpected:
		return nil, errors.New("notify: too many templates, destinations, classes or expected templates")
	}
	c.Rates = c.Rates.or(Rates{DefaultRateNormal, DefaultRateUrgent})
	c.Probe.Recipients = c.Probe.Recipients.Or(DefaultProbeRecipients)
	c.Probe.Refusals = c.Probe.Refusals.Or(DefaultProbeRefusals)
	if c.KeyMemory == 0 {
		c.KeyMemory = sentence.Duration(DefaultKeyMemory)
	}
	if c.KeysPerCaller == 0 {
		c.KeysPerCaller = DefaultKeysPerCaller
	}
	if c.KeyMemory < sentence.Duration(time.Second) || c.KeyMemory > sentence.Duration(31*24*time.Hour) || c.KeysPerCaller < 1 || c.KeysPerCaller > 100_000 {
		return nil, errors.New("notify: keyMemory is 1s to 744h and keysPerCaller 1 to 100000")
	}
	for _, r := range []sentence.Rate{c.Rates.Normal, c.Rates.Urgent, c.Probe.Recipients, c.Probe.Refusals} {
		if err := r.Check(); err != nil {
			return nil, fmt.Errorf("notify: %w", err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Templates)) {
		t, err := c.compileTemplate(name, c.Templates[name])
		if err != nil {
			return nil, fmt.Errorf("notify: template %q: %w", name, err)
		}
		c.templates[name] = t
	}
	if err := c.checkDestinations(d); err != nil {
		return nil, err
	}
	if err := c.checkTimers(); err != nil {
		return nil, err
	}
	b, err := json.Marshal(struct {
		L string
		T map[string]Template
	}{c.DefaultLocale, c.Templates})
	if err != nil {
		return nil, fmt.Errorf("notify: %w", err)
	}
	sum := sha256.Sum256(b)
	c.digest = hex.EncodeToString(sum[:6])
	return c, nil
}

func (c *config) compileTemplate(name string, t Template) (*template, error) {
	if !sentence.ValidName(name) {
		return nil, errors.New("not a name (1 to 64 of a-z, 0-9, _ . -)")
	}
	if t.Urgency != UrgencyNormal && t.Urgency != UrgencyUrgent {
		return nil, errors.New("urgency is normal or urgent")
	}
	if err := sentence.CheckCallers(t.Callers); err != nil {
		return nil, err
	}
	compiled, err := sentence.Compile(t.Template, c.DefaultLocale, c.textLimit, t.Counted)
	if err != nil {
		return nil, err
	}
	if t.Also != "" {
		if _, ok := c.Destinations[t.Also]; !ok || t.Urgency != UrgencyUrgent || t.Counted {
			return nil, errors.New("also names a named destination that exists, for an urgent template that is delivered")
		}
	}
	return &template{name: name, cfg: t, urgent: t.Urgency == UrgencyUrgent, c: compiled}, nil
}

func (c *config) checkDestinations(d Driver) error {
	for _, name := range slices.Sorted(maps.Keys(c.Destinations)) {
		dst := c.Destinations[name]
		err := func() error {
			if !sentence.ValidName(name) {
				return errors.New("not a name")
			}
			if len(dst.To) == 0 || len(dst.To) > maxAddresses {
				return fmt.Errorf("1 to %d addresses", maxAddresses)
			}
			if err := sentence.CheckCallers(dst.Callers); err != nil {
				return err
			}
			rates := dst.Rates.or(c.Rates)
			if err := errors.Join(rates.Normal.Check(), rates.Urgent.Check()); err != nil {
				return err
			}
			return d.CheckDestination(slices.Clone(dst.To))
		}()
		if err != nil {
			return fmt.Errorf("notify: destination %q: %w", name, err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Classes)) {
		cl := c.Classes[name]
		err := func() error {
			if !sentence.ValidName(name) {
				return errors.New("not a name")
			}
			if _, ok := c.Destinations[name]; ok {
				return errors.New("a destination has the same name")
			}
			if len(cl.Templates) == 0 || len(cl.Templates) > maxTemplates || len(cl.Domains) > maxDomains {
				return errors.New("a class names at least one template")
			}
			for _, t := range cl.Templates {
				if _, ok := c.templates[t]; !ok {
					return errors.New("a template it names does not exist")
				}
			}
			if err := sentence.CheckCallers(cl.Callers); err != nil {
				return err
			}
			rates := cl.Rates.or(c.Rates)
			if err := errors.Join(rates.Normal.Check(), rates.Urgent.Check(), cl.Recipient.Or(DefaultRateRecipient).Check()); err != nil {
				return err
			}
			return d.CheckClass(cl)
		}()
		if err != nil {
			return fmt.Errorf("notify: class %q: %w", name, err)
		}
	}
	return nil
}

func (c *config) checkTimers() error {
	seen := map[string]bool{}
	for i, e := range c.Expected {
		err := func() error {
			t, ok := c.templates[e.Template]
			if !ok || !slices.Contains(t.cfg.Callers, e.Caller) {
				return errors.New("the template does not exist, or the caller may not send it")
			}
			if seen[e.Template+" "+e.Caller] {
				return errors.New("this template of this caller is expected twice")
			}
			seen[e.Template+" "+e.Caller] = true
			if e.Every < sentence.Duration(time.Second) || e.Every > sentence.Duration(366*24*time.Hour) {
				return errors.New("every is 1s to a year")
			}
			n, ok := c.templates[e.Notice]
			if !ok || !n.urgent || n.cfg.Counted || len(n.cfg.Fields) != 0 {
				return errors.New("the notice is an urgent template that is delivered and has no field")
			}
			if _, ok := c.Destinations[e.Destination]; !ok {
				return errors.New("the destination is not a named one")
			}
			return nil
		}()
		if err != nil {
			return fmt.Errorf("notify: expected %d: %w", i+1, err)
		}
	}
	if len(c.Expected) > 0 && c.StateFile == "" {
		return errors.New("notify: expected templates need a stateFile")
	}
	h := c.Heartbeat
	if h == nil {
		return nil
	}
	t, ok := c.templates[h.Template]
	if !ok || t.cfg.Counted {
		return errors.New("notify: heartbeat: the template does not exist or is not delivered")
	}
	f, ok := t.c.Field(HeartbeatField)
	if !ok || len(t.cfg.Fields) != 1 || f.Type != sentence.TypeNumber || *f.Min > 0 || *f.Max < maxExpected {
		return fmt.Errorf("notify: heartbeat: the template has one field, the number %s from 0 to at least %d", HeartbeatField, maxExpected)
	}
	if _, ok := c.Destinations[h.Destination]; !ok {
		return errors.New("notify: heartbeat: the destination is not a named one")
	}
	if h.Every < sentence.Duration(time.Second) || h.Every > sentence.Duration(366*24*time.Hour) {
		return errors.New("notify: heartbeat: every is 1s to a year")
	}
	return nil
}
