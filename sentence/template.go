package sentence

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The types of a field.
const (
	TypeNumber = "number" // a whole number from Min to Max
	TypeTime   = "time"   // a time, rendered in UTC to the minute
	TypeIP     = "ip"     // one IPv4 or IPv6 address
	TypeWord   = "word"   // one of Words
	TypeString = "string" // one line that fits Pattern, at most MaxLength characters
)

// The limits of a template.
const (
	MaxFields      = 16
	MaxWords       = 200
	MaxWordLength  = 64
	MaxFieldString = 128  // the largest MaxLength of a string field
	MaxSource      = 8192 // the bytes of the text of one locale, as written
	MaxLocales     = 32
)

// The years a time may be in.
const minYear, maxYear = 1970, 2199

const timeLayout = "2006-01-02 15:04 UTC"

// FieldSpec declares one field of a template.
type FieldSpec struct {
	Type      string   `json:"type"`
	Min       *int64   `json:"min,omitempty"`       // number
	Max       *int64   `json:"max,omitempty"`       // number
	Words     []string `json:"words,omitempty"`     // word
	Pattern   string   `json:"pattern,omitempty"`   // string: an RE2 expression the whole value matches
	MaxLength int      `json:"maxLength,omitempty"` // string, in characters
}

// Template is a fixed sentence as a configuration writes it: its fields, and its text for each locale, where "{name}" stands for the
// field of that name.
type Template struct {
	Fields map[string]FieldSpec `json:"fields,omitempty"`
	Text   map[string]string    `json:"text,omitempty"`
}

// Value is the value of one field in a call: the type the caller sent, and the number, the time or the text.
type Value struct {
	Type   string
	Number int64
	Time   time.Time
	// TimeInvalid says that the time of the message could not be read at all.
	TimeInvalid bool
	Text        string // ip, word, string
}

// The reasons of a [FieldError], which are reasons of both ports.
const (
	ReasonSchema  = "schema"
	ReasonContent = "content"
	ReasonBound   = "bound"
)

// FieldError is a value that a template does not take. It holds no value: Field is the name of a field that the template declares, or
// "" when the fault is a field it does not declare or the fields as a whole.
type FieldError struct {
	Reason string // schema or content
	Field  string
}

// Error names the reason and the field.
func (e *FieldError) Error() string { return "sentence: " + e.Reason + " " + e.Field }

type field struct {
	spec    FieldSpec
	pattern *regexp.Regexp
}

type part struct {
	text  string
	field string // "" for fixed text
}

// Compiled is a template that passed the checks of the start.
type Compiled struct {
	fields        map[string]field
	text          map[string][]part
	defaultLocale string
}

// Compile checks a template and makes it ready: its fields, its placeholders, a text for the default locale, and, for every locale
// with its longest allowed fields, that the text is at most limit characters and has no link or secret. A string field is filled to
// its stated length with zeros, as a pattern does not give its longest match: that proves the length, and the content for the fixed
// text only. A template with no text at all is allowed when noText is set (one that is counted and never delivered).
func Compile(t Template, defaultLocale string, limit int, noText bool) (*Compiled, error) {
	if len(t.Fields) > MaxFields {
		return nil, fmt.Errorf("more than %d fields", MaxFields)
	}
	if len(t.Text) > MaxLocales {
		return nil, fmt.Errorf("more than %d locales", MaxLocales)
	}
	c := &Compiled{fields: map[string]field{}, text: map[string][]part{}, defaultLocale: defaultLocale}
	for _, name := range slices.Sorted(maps.Keys(t.Fields)) {
		f, err := compileField(name, t.Fields[name])
		if err != nil {
			return nil, fmt.Errorf("field %q: %w", name, err)
		}
		c.fields[name] = f
	}
	if len(t.Text) == 0 {
		if noText {
			return c, nil
		}
		return nil, errors.New("no text")
	}
	if _, ok := t.Text[defaultLocale]; !ok {
		return nil, fmt.Errorf("no text for the default locale %q", defaultLocale)
	}
	for _, locale := range slices.Sorted(maps.Keys(t.Text)) {
		if !ValidLocale(locale) {
			return nil, errors.New("a locale is not a BCP 47 tag such as en or pt-BR")
		}
		parts, err := c.parse(t.Text[locale])
		if err != nil {
			return nil, fmt.Errorf("locale %s: %w", locale, err)
		}
		c.text[locale] = parts
		if err := c.checkLongest(locale, limit); err != nil {
			return nil, fmt.Errorf("locale %s: %w", locale, err)
		}
	}
	return c, nil
}

func compileField(name string, s FieldSpec) (field, error) {
	f := field{spec: s}
	if !fieldForm.MatchString(name) {
		return f, errors.New("a field name is 1 to 32 of a-z, 0-9 and _, starting with a letter")
	}
	number := s.Min != nil || s.Max != nil
	words := s.Words != nil
	str := s.Pattern != "" || s.MaxLength != 0
	switch s.Type {
	case TypeNumber:
		if s.Min == nil || s.Max == nil || *s.Min > *s.Max || words || str {
			return f, errors.New("a number states min and max, min at most max, and nothing else")
		}
	case TypeTime, TypeIP:
		if number || words || str {
			return f, errors.New("a time and an ip state nothing but their type")
		}
	case TypeWord:
		if number || str || len(s.Words) == 0 || len(s.Words) > MaxWords {
			return f, fmt.Errorf("a word states 1 to %d words and nothing else", MaxWords)
		}
		for _, w := range s.Words {
			if w == "" || utf8.RuneCountInString(w) > MaxWordLength || !Printable(w, false) || strings.ContainsAny(w, "{}") {
				return f, fmt.Errorf("a word is 1 to %d printable characters without braces", MaxWordLength)
			}
		}
		f.spec.Words = slices.Clone(s.Words)
	case TypeString:
		if number || words || s.Pattern == "" || s.MaxLength < 1 || s.MaxLength > MaxFieldString || len(s.Pattern) > 512 {
			return f, fmt.Errorf("a string states a pattern and a maxLength of 1 to %d, and nothing else", MaxFieldString)
		}
		if _, err := regexp.Compile(s.Pattern); err != nil {
			return f, errors.New("the pattern is not an RE2 expression")
		}
		p, err := regexp.Compile(`\A(?:` + s.Pattern + `)\z`)
		if err != nil {
			return f, errors.New("the pattern is not an RE2 expression")
		}
		f.pattern = p
	default:
		return f, errors.New("a type is number, time, ip, word or string")
	}
	return f, nil
}

// parse cuts a text into fixed parts and fields. A brace stands for a field and for nothing else.
func (c *Compiled) parse(s string) ([]part, error) {
	if s == "" || len(s) > MaxSource || !Printable(s, true) || strings.TrimSpace(firstLine(s)) == "" {
		return nil, fmt.Errorf("a text is 1 to %d bytes of printable characters and line feeds, with a first line", MaxSource)
	}
	var out []part
	for s != "" {
		i := strings.IndexAny(s, "{}")
		if i < 0 {
			out = append(out, part{text: s})
			break
		}
		if s[i] == '}' {
			return nil, errors.New("a } without its {")
		}
		end := strings.IndexByte(s[i:], '}')
		if end < 0 {
			return nil, errors.New("a { without its }")
		}
		name := s[i+1 : i+end]
		if _, ok := c.fields[name]; !ok {
			return nil, errors.New("a placeholder names no declared field")
		}
		if i > 0 {
			out = append(out, part{text: s[:i]})
		}
		out = append(out, part{field: name})
		s = s[i+end+1:]
	}
	return out, nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// longest is the longest a field may render, and every word of a word field, each of which is checked.
func (f field) longest() (long string, all []string) {
	switch f.spec.Type {
	case TypeNumber:
		a, b := strconv.FormatInt(*f.spec.Min, 10), strconv.FormatInt(*f.spec.Max, 10)
		if len(b) > len(a) {
			a = b
		}
		return a, nil
	case TypeTime:
		return time.Date(maxYear, 12, 31, 23, 59, 0, 0, time.UTC).Format(timeLayout), nil
	case TypeIP:
		return "ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff", nil
	case TypeWord:
		long = slices.MaxFunc(f.spec.Words, func(a, b string) int { return utf8.RuneCountInString(a) - utf8.RuneCountInString(b) })
		return long, f.spec.Words
	default:
		return strings.Repeat("0", f.spec.MaxLength), nil
	}
}

func (c *Compiled) checkLongest(locale string, limit int) error {
	long := map[string]string{}
	for name, f := range c.fields {
		long[name], _ = f.longest()
	}
	text := c.render(locale, long)
	if utf8.RuneCountInString(text) > limit {
		return fmt.Errorf("with its longest fields the text is longer than %d characters", limit)
	}
	if Unsafe(text) {
		return errors.New("the text has the form of a link or a secret")
	}
	for name, f := range c.fields {
		_, words := f.longest()
		for _, w := range words {
			one := maps.Clone(long)
			one[name] = w
			if Unsafe(c.render(locale, one)) {
				return fmt.Errorf("with a word of field %q the text has the form of a link or a secret", name)
			}
		}
	}
	return nil
}

func (c *Compiled) render(locale string, values map[string]string) string {
	var b strings.Builder
	for _, p := range c.text[locale] {
		if p.field == "" {
			b.WriteString(p.text)
		} else {
			b.WriteString(values[p.field])
		}
	}
	return b.String()
}

// Locales are the locales the template has a text for, sorted.
func (c *Compiled) Locales() []string { return slices.Sorted(maps.Keys(c.text)) }

// DefaultLocale is the locale used when a call asks for none.
func (c *Compiled) DefaultLocale() string { return c.defaultLocale }

// Field returns the declaration of a field.
func (c *Compiled) Field(name string) (FieldSpec, bool) {
	f, ok := c.fields[name]
	return f.spec, ok
}

// Values checks the fields of a call against the declaration, every field and no other, and returns how each renders. The error is a
// [*FieldError].
func (c *Compiled) Values(values map[string]Value) (map[string]string, error) {
	if len(values) > MaxFields {
		return nil, &FieldError{Reason: ReasonSchema}
	}
	for name := range values {
		if _, ok := c.fields[name]; !ok {
			return nil, &FieldError{Reason: ReasonSchema}
		}
	}
	out := make(map[string]string, len(c.fields))
	for _, name := range slices.Sorted(maps.Keys(c.fields)) {
		v, ok := values[name]
		if !ok {
			return nil, &FieldError{Reason: ReasonSchema, Field: name}
		}
		s, reason := c.fields[name].value(v)
		if reason != "" {
			return nil, &FieldError{Reason: reason, Field: name}
		}
		out[name] = s
	}
	return out, nil
}

func (f field) value(v Value) (rendered, reason string) {
	if v.Type != f.spec.Type {
		return "", ReasonSchema
	}
	switch f.spec.Type {
	case TypeNumber:
		if v.Number < *f.spec.Min || v.Number > *f.spec.Max {
			return "", ReasonSchema
		}
		return strconv.FormatInt(v.Number, 10), ""
	case TypeTime:
		t := v.Time.UTC()
		if v.TimeInvalid || t.Year() < minYear || t.Year() > maxYear {
			return "", ReasonSchema
		}
		return t.Format(timeLayout), ""
	case TypeIP:
		a, err := netip.ParseAddr(v.Text)
		if err != nil || a.Zone() != "" {
			return "", ReasonSchema
		}
		return a.String(), ""
	case TypeWord:
		if !slices.Contains(f.spec.Words, v.Text) {
			return "", ReasonContent
		}
		return v.Text, ""
	default:
		if len(v.Text) > f.spec.MaxLength*utf8.UTFMax || utf8.RuneCountInString(v.Text) > f.spec.MaxLength ||
			!Printable(v.Text, false) || !f.pattern.MatchString(v.Text) {
			return "", ReasonContent
		}
		return v.Text, ""
	}
}

// Locale is the locale used for a request that asks for asked: asked where the template has a text for it (compared without case),
// else the default. It is never a refusal.
func (c *Compiled) Locale(asked string) string {
	for l := range c.text {
		if strings.EqualFold(l, asked) {
			return l
		}
	}
	return c.defaultLocale
}

// Render is the text of the template in locale (one of [Compiled.Locale]) with the values of [Compiled.Values]. It returns the reason
// bound when the text is longer than limit characters, and content when it has the form of a link or a secret.
func (c *Compiled) Render(locale string, values map[string]string, limit int) (text, reason string) {
	text = c.render(locale, values)
	switch {
	case utf8.RuneCountInString(text) > limit:
		return "", ReasonBound
	case Unsafe(text):
		return "", ReasonContent
	}
	return text, ""
}
