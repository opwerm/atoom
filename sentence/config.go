package sentence

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"time"

	"atoom.id/strictjson"
)

// MaxConfigBytes is the largest configuration file.
const MaxConfigBytes = 1 << 20

// Duration is a time.Duration written in a configuration as a string such as "90s" or "48h".
type Duration time.Duration

// UnmarshalJSON reads the string form. A negative duration is refused.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New(`a duration is a string such as "90s" or "48h"`)
	}
	v, err := time.ParseDuration(s)
	if err != nil || v < 0 {
		return errors.New(`a duration is a string such as "90s" or "48h", and not negative`)
	}
	*d = Duration(v)
	return nil
}

// MarshalJSON writes the string form.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// ReadConfig reads one configuration document into v, under the strict profile of atoom.id/strictjson: one JSON object, no duplicate
// member, at most 64 levels; an unknown member is an error. r is read up to [MaxConfigBytes].
func ReadConfig(r io.Reader, v any) error {
	b, err := io.ReadAll(io.LimitReader(r, MaxConfigBytes+1))
	if err != nil {
		return fmt.Errorf("read the configuration: %w", err)
	}
	if len(b) > MaxConfigBytes {
		return errors.New("the configuration is larger than 1 MiB")
	}
	if _, ok := strictjson.ParseObject(b); !ok {
		return errors.New("the configuration is not one strict JSON object (a duplicate member, a syntax error or too deep)")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("the configuration: %w", err)
	}
	return nil
}

var (
	nameForm   = regexp.MustCompile(`\A[a-z0-9][a-z0-9_.-]{0,63}\z`)
	fieldForm  = regexp.MustCompile(`\A[a-z][a-z0-9_]{0,31}\z`)
	localeForm = regexp.MustCompile(`\A[a-z]{2,3}(-[A-Za-z0-9]{2,8})*\z`)
	callerForm = regexp.MustCompile(`\A(uid:(0|[1-9][0-9]{0,9})|sa:[a-z0-9-]{1,63}/[a-z0-9.-]{1,253})\z`)
)

// MaxName is the longest name of a template, a destination or a class.
const MaxName = 64

// ValidName says that s is a name of a template, a destination or a class: 1 to 64 of a-z, 0-9, "_", "." and "-", not starting with
// one of the last three.
func ValidName(s string) bool { return nameForm.MatchString(s) }

// MaxLocale is the longest locale of a request.
const MaxLocale = 35

// ValidLocale says that s is a locale of a configuration: a BCP 47 tag of the usual form.
func ValidLocale(s string) bool { return len(s) <= MaxLocale && localeForm.MatchString(s) }

// MaxCallers is the most callers one list may name.
const MaxCallers = 100

// CheckCallers checks a list of callers of a configuration: "uid:<number>" for a process on a UNIX socket, or
// "sa:<namespace>/<name>" for a workload on a network listener. An empty list admits nobody.
func CheckCallers(callers []string) error {
	if len(callers) > MaxCallers {
		return fmt.Errorf("more than %d callers", MaxCallers)
	}
	for _, c := range callers {
		if !callerForm.MatchString(c) {
			return errors.New(`a caller is "uid:<number>" or "sa:<namespace>/<name>"`)
		}
	}
	return nil
}
