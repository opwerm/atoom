package words

import (
	"bytes"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"reflect"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "write the expected answers of the vectors again")

func smallDigest(t testing.TB) string {
	b, err := os.ReadFile("testdata/lists/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	h := sha512.Sum384(b)
	return hex.EncodeToString(h[:])
}

func small(t testing.TB, o Options) *Words {
	t.Helper()
	o.Lists, o.Digest = "testdata/lists", smallDigest(t)
	if o.Languages == nil {
		o.Languages = []string{"en", "ru", "nl"}
	}
	w, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

type vector struct {
	Text      string   `json:"text,omitempty"`
	Repeat    [][2]any `json:"repeat,omitempty"`
	Hint      string   `json:"hint,omitempty"`
	Query     *string  `json:"query,omitempty"`
	Languages []string `json:"languages,omitempty"`
	Error     string   `json:"error,omitempty"`
	Tokens    [][4]any `json:"tokens,omitempty"`
	All       [][]any  `json:"all,omitempty"`
	Not       []any    `json:"not,omitempty"`
	Marks     [][2]int `json:"marks,omitempty"`
	Places    []int    `json:"places,omitempty"`
}

func term(t Term) any {
	m := map[string]any{"kind": []string{"any", "phrase", "begin"}[t.Kind], "exact": t.Exact}
	if t.Forms != nil {
		m["forms"] = t.Forms
	}
	if t.Begun {
		m["begun"] = true
	}
	return m
}

func (v *vector) answer(w *Words, file string) {
	v.Error, v.Tokens, v.All, v.Not, v.Marks, v.Places = "", nil, nil, nil, nil, nil
	var e Expr
	if v.Query != nil {
		var err error
		e, err = w.Parse(*v.Query, v.Languages...)
		for name, x := range map[string]error{"language": ErrLanguage, "no word": ErrNoWord, "prefix": ErrPrefix} {
			if errors.Is(err, x) {
				v.Error = name
			}
		}
	}
	switch file {
	case "text":
		for _, t := range w.Tokens(v.Text, v.Hint) {
			if t.Forms == nil {
				t.Forms = []string{}
			}
			v.Tokens = append(v.Tokens, [4]any{t.Exact, t.Start, t.End, t.Forms})
		}
	case "query":
		for _, g := range e.All {
			var o []any
			for _, t := range g {
				o = append(o, term(t))
			}
			v.All = append(v.All, o)
		}
		for _, t := range e.Not {
			v.Not = append(v.Not, term(t))
		}
	case "mark":
		for _, s := range w.Mark(e, v.Text, v.Hint) {
			v.Marks = append(v.Marks, [2]int{s.Start, s.End})
		}
	case "cut":
		var b strings.Builder
		for _, r := range v.Repeat {
			b.WriteString(strings.Repeat(r[0].(string)+" ", int(r[1].(float64))))
		}
		for _, p := range w.Prepare(b.String(), v.Hint) {
			v.Places = append(v.Places, len(p.Exact))
		}
	}
}

func TestVectors(t *testing.T) {
	w := small(t, Options{})
	for _, file := range []string{"text", "query", "mark", "cut"} {
		path := "testdata/" + file + ".json"
		b, err := os.ReadFile(path) //nolint:gosec // files of a test
		if err != nil {
			t.Fatal(err)
		}
		var in struct {
			Digest string   `json:"digest"`
			Cases  []vector `json:"cases"`
		}
		if err = json.Unmarshal(b, &in); err != nil {
			t.Fatal(err)
		}
		if !*update && in.Digest != smallDigest(t) {
			t.Errorf("%s was written for other lists", file)
		}
		in.Digest = smallDigest(t)
		for i := range in.Cases {
			got := in.Cases[i]
			got.answer(w, file)
			x, _ := json.Marshal(got)
			y, _ := json.Marshal(in.Cases[i])
			if !*update && !bytes.Equal(x, y) {
				t.Errorf("%s, case %d:\ngot  %s\nwant %s", file, i, x, y)
			}
			in.Cases[i] = got
		}
		if *update {
			var o strings.Builder
			o.WriteString(`{"digest": "` + in.Digest + "\", \"cases\": [\n")
			for i, c := range in.Cases {
				var l bytes.Buffer
				e := json.NewEncoder(&l)
				e.SetEscapeHTML(false)
				if err := e.Encode(c); err != nil {
					t.Fatal(err)
				}
				o.WriteString("  " + strings.TrimSpace(l.String()))
				if i < len(in.Cases)-1 {
					o.WriteString(",")
				}
				o.WriteString("\n")
			}
			o.WriteString("]}\n")
			if err = os.WriteFile(path, []byte(o.String()), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	table := func(file string, answer func(c []string) string) {
		b, err := os.ReadFile("testdata/" + file) //nolint:gosec // files of a test
		if err != nil {
			t.Fatal(err)
		}
		var o strings.Builder
		n := 0
		for l := range strings.Lines(string(b)) {
			c := strings.Split(strings.TrimSuffix(l, "\n"), "\t")
			if l[0] == '#' {
				o.WriteString(l)
				continue
			}
			n++
			got, last := answer(c), len(c)-1
			if !*update && c[last] != got {
				t.Errorf("%s: %q gives %q", file, c, got)
			}
			o.WriteString(strings.Join(append(c[:last:last], got), "\t") + "\n")
		}
		if n < 20 {
			t.Errorf("%s holds %d lines", file, n)
		}
		if *update {
			if err := os.WriteFile("testdata/"+file, []byte(o.String()), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	table("fold.tsv", func(c []string) string {
		if Fold(c[1]) != c[1] {
			t.Errorf("%q changes when it is folded again", c[1])
		}
		return Fold(c[0])
	})
	table("stem.tsv", func(c []string) string { return strings.Join(languages[c[0]].stems(c[1], Fold(c[1])), " ") })
	table("base.tsv", func(c []string) string {
		for _, l := range w.langs {
			if b := l.list.bases(c[1]); l.tag == c[0] && b != nil {
				return strings.Join(b, " ")
			}
		}
		return "-"
	})
}

func TestVectorsWithoutCache(t *testing.T) {
	a, b := small(t, Options{}), small(t, Options{Cache: -1})
	text := "The children went home. Мы купили дом вчера. De kinderen gingen naar huis."
	for range 2 {
		if !reflect.DeepEqual(a.Tokens(text, ""), b.Tokens(text, "")) {
			t.Fatal("the cache changes an answer")
		}
	}
}
