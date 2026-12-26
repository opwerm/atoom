package sentence_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"atoom.id/sentence"
)

func TestContentThatIsNeverSent(t *testing.T) {
	for _, bad := range []string{
		"see https://example.com/x", "see http://192.0.2.1/", "mailto:person@example.com", "tel:+100000000", "www.example", "go to example.com now",
		"example。com", "ask @somebody", "data:text/html,x",
		"-----BEGIN PRIVATE KEY-----", "eyJhbGciOi.eyJzdWIiOi.c2ln", "ghp_" + strings.Repeat("a", 36), "github_pat_" + strings.Repeat("a", 30),
		"glpat-" + strings.Repeat("a", 20), "AKIA" + strings.Repeat("A", 16), "xoxb-1234567890-abc", "123456789:" + strings.Repeat("a", 35),
		"AIza" + strings.Repeat("a", 35), "sk-" + strings.Repeat("a", 30), "sk_live_" + strings.Repeat("a", 24), "AGE-SECRET-KEY-1" + strings.Repeat("Q", 30),
	} {
		if !sentence.Unsafe(bad) {
			t.Errorf("passes: %q", bad)
		}
	}
	for _, good := range []string{"3 of 5 backups failed.", "Address 192.0.2.1 and 2001:db8::1, version 1.2.3", "Deploy 0a1b2c3d?", "Note: done. Next: none."} {
		if sentence.Unsafe(good) {
			t.Errorf("refused: %q", good)
		}
	}
	for _, bad := range []string{"a\nb", "a\rb", "a\tb", "a\x00b", "a\u2028b", "a\u202eb", "a\u200bb", "a\xffb"} {
		if sentence.Printable(bad, false) {
			t.Errorf("printable: %q", bad)
		}
	}
}

func text(s string) sentence.Template { return sentence.Template{Text: map[string]string{"en": s}} }

func one(f sentence.FieldSpec, s string) sentence.Template {
	return sentence.Template{Fields: map[string]sentence.FieldSpec{"a": f}, Text: map[string]string{"en": s}}
}

func TestATemplateIsCheckedWholeAtStart(t *testing.T) {
	lo, hi := int64(0), int64(9)
	number := sentence.FieldSpec{Type: sentence.TypeNumber, Min: &lo, Max: &hi}
	for name, tpl := range map[string]sentence.Template{
		"no text":                      {},
		"no default locale":            {Text: map[string]string{"ru": "x"}},
		"a bad locale":                 {Text: map[string]string{"en": "x", "EN!": "x"}},
		"an empty first line":          text("\nbody"),
		"a control character":          text("a\tb"),
		"an unknown placeholder":       text("{b}"),
		"an open brace":                text("{a"),
		"a lone brace":                 text("a}"),
		"a link":                       text("see https://example.com"),
		"too long":                     text(strings.Repeat("x", 101)),
		"too long with its fields":     one(sentence.FieldSpec{Type: sentence.TypeString, Pattern: "x*", MaxLength: 100}, "a{a}"),
		"a link in a word":             one(sentence.FieldSpec{Type: sentence.TypeWord, Words: []string{"ok", "example.com"}}, "{a}"),
		"a string without a pattern":   one(sentence.FieldSpec{Type: sentence.TypeString, MaxLength: 5}, "{a}"),
		"a string without a length":    one(sentence.FieldSpec{Type: sentence.TypeString, Pattern: "x"}, "{a}"),
		"a string too long":            one(sentence.FieldSpec{Type: sentence.TypeString, Pattern: "x", MaxLength: 129}, "{a}"),
		"a number without bounds":      one(sentence.FieldSpec{Type: sentence.TypeNumber}, "{a}"),
		"a time with bounds":           one(sentence.FieldSpec{Type: sentence.TypeTime, Min: &lo}, "{a}"),
		"an unknown type":              one(sentence.FieldSpec{Type: "text"}, "{a}"),
		"a second locale with a link":  {Text: map[string]string{"en": "x", "ru": "www.example"}},
		"a pattern that escapes group": one(sentence.FieldSpec{Type: sentence.TypeString, Pattern: "a)|(b", MaxLength: 5}, "{a}"),
	} {
		if _, err := sentence.Compile(tpl, "en", 100, false); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := sentence.Compile(one(number, "{a}"), "en", 100, false); err != nil {
		t.Fatal(err)
	}
}

func TestValuesAreTypedAndLocalesFallBack(t *testing.T) {
	lo, hi := int64(0), int64(9)
	c, err := sentence.Compile(sentence.Template{
		Fields: map[string]sentence.FieldSpec{
			"n": {Type: sentence.TypeNumber, Min: &lo, Max: &hi},
			"s": {Type: sentence.TypeString, Pattern: "[a-z.]+", MaxLength: 20},
		},
		Text: map[string]string{"en": "n={n} s={s}", "ru": "н={n} с={s}"},
	}, "en", 100, false)
	if err != nil {
		t.Fatal(err)
	}
	n := sentence.Value{Type: sentence.TypeNumber, Number: 1}
	s := func(v string) sentence.Value { return sentence.Value{Type: sentence.TypeString, Text: v} }
	for name, c2 := range map[string]map[string]sentence.Value{
		"missing": {"n": n}, "extra": {"n": n, "s": s("a"), "x": n}, "another type": {"n": s("1"), "s": s("a")},
		"out of range": {"n": {Type: sentence.TypeNumber, Number: 10}, "s": s("a")}, "outside the pattern": {"n": n, "s": s("A")},
		"part of it fits": {"n": n, "s": s("a A")}, "too long": {"n": n, "s": s(strings.Repeat("a", 21))},
	} {
		if _, err := c.Values(c2); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	v, err := c.Values(map[string]sentence.Value{"n": n, "s": s("example.com")})
	if err != nil {
		t.Fatal(err)
	}
	// A value that passes its pattern and reads as a link is refused when the sentence is made.
	if _, reason := c.Render("en", v, 100); reason != sentence.ReasonContent {
		t.Errorf("a link in a value: %q", reason)
	}
	for asked, want := range map[string]string{"ru": "ru", "RU": "ru", "ru-RU": "en", "de": "en", "": "en"} {
		if got := c.Locale(asked); got != want {
			t.Errorf("%q: %q", asked, got)
		}
	}
}

func TestLimitsAreTakenTogetherOrNotAtAll(t *testing.T) {
	var l sentence.Limiter
	now := time.Unix(1000, 0)
	rate := func(n int) sentence.Rate { return sentence.Rate{Count: n, Per: sentence.Duration(time.Hour)} }
	a, b := sentence.Limit{Key: "a", Rate: rate(1)}, sentence.Limit{Key: "b", Rate: rate(2)}
	if ok, _ := l.Take(now, a, b); !ok {
		t.Fatal("first")
	}
	if ok, wait := l.Take(now, a, b); ok || wait <= 0 || wait > time.Hour {
		t.Fatal("a is empty", wait)
	}
	if ok, _ := l.Take(now, b); !ok {
		t.Fatal("the refusal took from b")
	}
	if ok, _ := l.Take(now.Add(time.Hour), a, b); !ok {
		t.Fatal("refill")
	}
}

func TestKeyMemory(t *testing.T) {
	ctx, now := context.Background(), time.Unix(1000, 0)
	m := sentence.Memory[int]{PerCaller: 2}
	h := sentence.NewHasher()
	begin := func(at time.Time, caller, key, request string) (sentence.Lookup, int, *sentence.Claim[int]) {
		l, v, c, err := m.Begin(ctx, at, caller, key, h.Sum(request))
		if err != nil {
			t.Fatal(err)
		}
		return l, v, c
	}
	_, _, c := begin(now, "u", "k", "r")
	// A second call with the key waits for the first.
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, _, _, err := m.Begin(short, now, "u", "k", h.Sum("r")); err == nil {
		t.Fatal("did not wait")
	}
	c.Keep(7, now.Add(time.Minute))
	c.Drop()
	if l, v, _ := begin(now, "u", "k", "r"); l != sentence.Repeat || v != 7 {
		t.Fatal("repeat", l, v)
	}
	if l, _, _ := begin(now, "u", "k", "other"); l != sentence.Conflict {
		t.Fatal("conflict", l)
	}
	if l, _, c := begin(now, "v", "k", "other"); l != sentence.Mine {
		t.Fatal("another caller", l)
	} else {
		c.Drop()
	}
	if l, _, c := begin(now.Add(time.Minute), "u", "k", "other"); l != sentence.Mine {
		t.Fatal("expired", l)
	} else {
		c.Keep(1, now.Add(time.Hour))
	}
	for _, key := range []string{"k2", "k3"} {
		_, _, c := begin(now, "u", key, "r")
		c.Keep(1, now.Add(time.Hour))
	}
	if l, _, _ := begin(now, "u", "k", "other"); l != sentence.Mine {
		t.Fatal("the oldest key of a caller goes first", l)
	}
	if h.Sum("ab", "c") == h.Sum("a", "bc") {
		t.Fatal("parts run together")
	}
}

func TestKeysCallersAndConfiguration(t *testing.T) {
	for _, bad := range []string{"", "a b", "a\nb", strings.Repeat("a", 129)} {
		if sentence.ValidKey(bad) {
			t.Errorf("key %q", bad)
		}
	}
	for _, bad := range []string{"root", "uid:-1", "uid:01", "sa:x", "*"} {
		if sentence.CheckCallers([]string{bad}) == nil {
			t.Errorf("caller %q", bad)
		}
	}
	var v struct {
		A string            `json:"a"`
		D sentence.Duration `json:"d"`
	}
	for _, bad := range []string{`{"b":1}`, `{"a":"x","a":"y"}`, `{"d":5}`, `{"d":"-1s"}`, `[]`, `{} {}`, `{"a":"` + strings.Repeat("x", sentence.MaxConfigBytes) + `"}`} {
		if sentence.ReadConfig(strings.NewReader(bad), &v) == nil {
			t.Errorf("configuration %.20q", bad)
		}
	}
	if err := sentence.ReadConfig(strings.NewReader(`{"a":"x","d":"48h"}`), &v); err != nil || time.Duration(v.D) != 48*time.Hour {
		t.Fatal(err, v)
	}
}
