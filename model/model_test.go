package model_test

import (
	"errors"
	"io"
	"math"
	"strings"
	"testing"

	"atoom.id/model"
)

func TestSchema(t *testing.T) {
	for _, s := range []string{
		`{"type":"string","description":"d"}`,
		`{"type":["null","integer"]}`,
		`{"const":1}`,
		`{"enum":["a",null]}`,
		`{"type":"array","items":{"type":"boolean"}}`,
		`{"type":"object","properties":{},"required":[],"additionalProperties":false}`,
	} {
		if _, err := model.ParseSchema(s); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	for _, s := range []string{
		``, `true`, `{"type":"date"}`, `{"type":["string"]}`, `{"type":["null","null"]}`, `{"enum":[]}`, `{"enum":[{}]}`, `{"const":[1]}`,
		`{"type":"string","items":{"type":"string"}}`, `{"type":"string","properties":{}}`, `{"anyOf":[]}`, `{"type":"string"} x`,
		`{"type":"object","properties":{"a":{"type":"string"}},"required":["a","a"],"additionalProperties":false}`,
		`{"type":"object","properties":{},"required":[],"additionalProperties":true}`,
		strings.Repeat(`{"type":"array","items":`, 40) + `{"type":"string"}` + strings.Repeat(`}`, 40),
		strings.Repeat(`[`, 100000),
	} {
		if _, err := model.ParseSchema(s); !errors.Is(err, model.ErrSchema) {
			t.Errorf("%.80s: %v", s, err)
		}
	}
}

func TestAnswer(t *testing.T) {
	schema := func(s string) *model.Schema {
		parsed, err := model.ParseSchema(s)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	for _, c := range []struct {
		schema *model.Schema
		text   string
		cut    bool
		max    uint64
		want   string
		reason string
	}{
		{nil, "a\x00b", false, 10, "ab", ""},
		{nil, "a\U000e0000\U000e0041\U000e007fb\u200e\u200f\u061c", false, 20, "ab\u200e\u200f\u061c", ""},
		{nil, "half", true, 10, "half", ""},
		{nil, "\x00", true, 10, "", "cut"},
		{nil, "  ", false, 10, "", "unfit"},
		{nil, "too long", false, 3, "", "bound"},
		{schema(`{"type":"integer"}`), "1.0", false, 10, "1.0", ""},
		{schema(`{"type":"integer"}`), "1.5", false, 10, "", "unfit"},
		{schema(`{"type":"integer"}`), "1e999999999", false, 20, "", "unfit"},
		{schema(`{"const":12345678901234567890}`), "12345678901234567891", false, 40, "", "unfit"},
		{schema(`{"const":2}`), "2.0", false, 10, "2.0", ""},
		{schema(`{"enum":["<a>"]}`), ` "<a>" `, false, 10, `"<a>"`, ""},
		{schema(`{"type":"string"}`), `"x"`, true, 10, "", "cut"},
		{schema(`{"type":"integer"}`), "1" + strings.Repeat(" ", 59), false, 10, "1", ""},
		{schema(`{"type":"integer"}`), "1" + strings.Repeat(" ", 60), false, 10, "", "bound"},
		{schema(`{"type":["string","null"]}`), `null`, false, 10, "null", ""},
		{schema(`{"type":"array","items":{"type":"number"}}`), "[1, 2]", false, 10, "[1,2]", ""},
		{schema(`{"type":"array","items":{"type":"number"}}`), `[1,"2"]`, false, 10, "", "unfit"},
	} {
		got, reason := model.Answer(c.schema, c.text, c.cut, c.max)
		if got != c.want || reason != c.reason {
			t.Errorf("%q: %q %q, want %q %q", c.text, got, reason, c.want, c.reason)
		}
	}
}

// An integer is judged on its digits.
func TestIntegers(t *testing.T) {
	s, err := model.ParseSchema(`{"type":"integer"}`)
	if err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string]bool{
		"0": true, "-7": true, "1.0": true, "-1.00": true, "1e3": true, "1E+3": true, "1.5e1": true, "100e-2": true, "0.0e-999999999999999999999": true,
		"9007199254740993": true, "9007199254740993.0": true, "12345678901234567890e1": true,
		"1.5": false, "1.0000000000000000000001": false, "9007199254740993.5": false, "101e-2": false, "1e-1": false, "1.55e1": false,
		"1e-400": false, "1e400": false, "1e999999999999999999999": false, "1e-999999999999999999999": false,
	} {
		if _, reason := model.Answer(s, text, false, 100); (reason == "") != want {
			t.Errorf("%s: %q, want an integer: %v", text, reason, want)
		}
	}
}

func TestSetCost(t *testing.T) {
	n := func(v uint64) *uint64 { return &v }
	cost := func(u *model.Usage) uint64 {
		if u.CostMicros == nil {
			return 0
		}
		return *u.CostMicros
	}
	p := &model.Price{Currency: "EUR", InputPerMillionMicros: 3, OutputPerMillionMicros: 5}
	u := &model.Usage{InputTokens: n(1), OutputTokens: n(0)}
	if model.SetCost(u, p); cost(u) != 1 || u.Currency != "EUR" {
		t.Errorf("rounded up: %d %s", cost(u), u.Currency)
	}
	u = &model.Usage{InputTokens: n(math.MaxUint64), OutputTokens: n(math.MaxUint64)}
	if model.SetCost(u, p); cost(u) != math.MaxUint64/1_000_000*8+uint64(8*(math.MaxUint64%1_000_000)+999_999)/1_000_000 {
		t.Errorf("large: %d", cost(u))
	}
	p.InputPerMillionMicros = math.MaxUint64
	if model.SetCost(u, p); cost(u) != math.MaxUint64 {
		t.Errorf("over: %d", cost(u))
	}
	u = &model.Usage{InputTokens: n(1)}
	if model.SetCost(u, p); u.CostMicros != nil {
		t.Errorf("a cost from half the counts: %d", cost(u))
	}
}

func TestClassify(t *testing.T) {
	for reason, want := range map[string]model.Class{
		"bound": model.Never, "cut": model.MoreTokens, "declined": model.Never, "unfit": model.Retry, "slow": model.Retry,
		"quota": model.Pace, "denied": model.Denied, "engine": model.Sick, "killed": model.Retry,
	} {
		err := model.Refuse(reason, &model.Attempt{Build: "b"})
		if got, r := model.Classify(err); got != want || r != reason {
			t.Errorf("%s: %v %s", reason, got, r)
		}
		if a, ok := model.AttemptOf(err); !ok || a.Build != "b" {
			t.Errorf("%s: no attempt", reason)
		}
	}
	// A driver's call cannot make the gate's own refusals.
	if _, r := model.Classify(model.Refuse("reach", nil)); r != "killed" {
		t.Errorf("reach became %s", r)
	}
	if _, ok := model.AttemptOf(model.Refuse("engine", nil)); ok {
		t.Error("an attempt though nothing was sent")
	}
	if c, _ := model.Classify(io.ErrUnexpectedEOF); c != model.Unexplained {
		t.Error("an error of no task")
	}
}
