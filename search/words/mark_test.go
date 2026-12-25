package words

import (
	"encoding/json"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// simpleMark is Mark as directly as it can be written: every term at every word. It is what Mark is held to.
func (w *Words) simpleMark(e Expr, text, hint string) []Span {
	ts := w.Tokens(text, hint)
	hit := make([]bool, len(ts))
	for _, g := range e.All {
		for _, t := range g {
			for i := range ts {
				if n := t.at(ts, i); n > 0 {
					for j := range n {
						hit[i+j] = true
					}
				}
			}
		}
	}
	var out []Span
	for i, t := range ts {
		if hit[i] && (len(out) == 0 || out[len(out)-1].End <= t.Start) {
			out = append(out, Span{t.Start, t.End})
		}
	}
	return out
}

// testTexts gives the texts that the tests of this package hold, by language, and under "" those of no one language.
func testTexts(t *testing.T) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	read := func(name string) []string {
		b, err := os.ReadFile(name) //nolint:gosec // files of a test
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	stems := map[string][]string{}
	for _, l := range read("testdata/stem.tsv") {
		if c := strings.Split(l, "\t"); l[0] != '#' {
			stems[c[0]] = append(stems[c[0]], c[1])
		}
	}
	for tag, s := range stems {
		out[tag] = append(out[tag], strings.Join(s, " "))
	}
	for _, name := range []string{"testdata/text.json", "testdata/mark.json"} {
		var in struct{ Cases []vector }
		b, err := os.ReadFile(name) //nolint:gosec // files of a test
		if err != nil {
			t.Fatal(err)
		}
		if err = json.Unmarshal(b, &in); err != nil {
			t.Fatal(err)
		}
		for _, c := range in.Cases {
			out[""] = append(out[""], c.Text)
		}
	}
	files, err := filepath.Glob("measure/*.tsv")
	if err != nil || len(files) == 0 {
		t.Fatal("no measure files", err)
	}
	for _, f := range files {
		out[""] = append(out[""], strings.Join(read(f), "\n"))
	}
	return out
}

// queries makes queries of every kind from the words of a text.
func queries(text string) []string {
	var ws []string
	for _, x := range split(text) {
		if Fold(x.word) != "" {
			ws = append(ws, x.word)
		}
	}
	out := []string{"", "e-mail OR red", "nothing-of-the-kind"}
	for i := 0; i+2 < len(ws) && i < 400; i += 1 + len(ws)/40 {
		a, b, c := ws[i], ws[i+1], ws[i+2]
		out = append(out, a, a+" "+b+" "+c, `"`+a+" "+b+`"`, `"`+b+" "+c+`" OR "`+a+" "+b+`"`, a+"-"+b+" OR "+c, a+` -`+b)
		if r := []rune(c); len(r) >= minPrefix {
			out = append(out, string(r[:minPrefix])+"*", a+"-"+string(r[:minPrefix])+"* OR "+b)
		}
	}
	return out
}

// Mark gives what the simple one gives, for the texts of the tests, in every language.
func TestMarkIsTheSimpleOne(t *testing.T) {
	texts := testTexts(t)
	for _, tag := range Known() {
		if len(texts[tag]) == 0 {
			t.Errorf("no text in %s", tag)
		}
	}
	for name, w := range map[string]*Words{"23 languages by the rules": every(t), "the small lists": small(t, Options{})} {
		asked, marked := 0, 0
		for hint, of := range texts {
			for _, text := range of {
				for _, q := range queries(text) {
					e, err := w.Parse(q)
					if err != nil {
						continue
					}
					want := w.simpleMark(e, text, hint)
					if got := w.Mark(e, text, hint); !slices.Equal(got, want) {
						t.Fatalf("%s: %q in %.200q: %v, want %v", name, q, text, got, want)
					}
					asked, marked = asked+1, marked+len(want)
				}
			}
		}
		t.Logf("%s: %d queries, %d marks", name, asked, marked)
		if asked < 500 || marked < 500 {
			t.Errorf("%s: only %d queries and %d marks", name, asked, marked)
		}
	}
}

// And for queries and texts that are thrown together from words that meet in many ways.
func TestMarkIsTheSimpleOneAtRandom(t *testing.T) {
	w, err := New(Options{Languages: []string{"en", "nl", "ru"}})
	if err != nil {
		t.Fatal(err)
	}
	some := strings.Fields(`contract contracts huis huizen the of the договор договоры e-mail e-mai* mail e a a b ½ Straße strasse contractor "a b" "a b a" "the contract" con* hui* OR OR -b x² ﬁn`)
	seed := rand.Uint64()               //nolint:gosec // a test that can be repeated
	g := rand.New(rand.NewPCG(seed, 1)) //nolint:gosec // as above
	pick := func(n int) string {
		var s []string
		for range n {
			s = append(s, some[g.IntN(len(some))])
		}
		return strings.Join(s, " ")
	}
	marked := 0
	for range 3000 {
		query, text := pick(1+g.IntN(6)), pick(g.IntN(40))
		e, err := w.Parse(query)
		if err != nil {
			continue
		}
		want := w.simpleMark(e, text, "")
		if got := w.Mark(e, text, ""); !slices.Equal(got, want) {
			t.Fatalf("seed %d: %q in %q: %v, want %v", seed, query, text, got, want)
		}
		marked += len(want)
	}
	if marked == 0 {
		t.Error("nothing was marked")
	}
}

func every(t testing.TB) *Words {
	t.Helper()
	w, err := New(Options{Languages: Known()})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// largest is the largest text to mark, and a query of 64 words that have the most keys, none of which is in it.
func largest(t testing.TB, w *Words) (Expr, string) {
	t.Helper()
	var q []string
	for i := range 64 {
		q = append(q, "é"+string([]rune{rune('a' + i%26), rune('a' + i/26)}))
	}
	e, err := w.Parse(strings.Join(q, " "))
	if err != nil {
		t.Fatal(err)
	}
	return e, strings.Repeat("à ", 1<<20/3)
}

// A reader may send the largest text and query again and again: marking costs little more than cutting the text into words.
func TestMarkOfTheLargestTextIsQuick(t *testing.T) {
	w := every(t)
	e, text := largest(t, w)
	w.Tokens(text, "") // the cache is filled
	begin := time.Now()
	w.Tokens(text, "")
	cutting := time.Since(begin)
	begin = time.Now()
	w.Mark(e, text, "")
	if took := time.Since(begin); took > 2*cutting+500*time.Millisecond {
		t.Errorf("Mark took %s, and cutting the text into words %s", took, cutting)
	}
}

func BenchmarkMarkOfTheLargestText(b *testing.B) {
	w := every(b)
	e, text := largest(b, w)
	b.SetBytes(int64(len(text)))
	for b.Loop() {
		w.Mark(e, text, "")
	}
}

// No place is larger than a database holds, and no word is lost or broken at a cut.
func TestPrepareCutsByBytes(t *testing.T) {
	w := every(t)
	var in []string
	for i := range 6000 {
		in = append(in, strings.Repeat("é", 190)+string([]rune{rune('a' + i%26), rune('a' + i/26%26), rune('a' + i/676)}))
	}
	var out []string
	places := w.Prepare(strings.Join(in, " "), "")
	for _, p := range places {
		n := 0
		for _, s := range append(slices.Clone(p.Exact), p.Forms...) {
			n += len(s) + 10
		}
		if n > 500_000 {
			t.Errorf("a place of %d words is %d bytes", len(p.Exact), n)
		}
		out = append(out, p.Exact...)
	}
	if len(places) < 2 || len(out) != len(in) {
		t.Fatalf("%d places, %d words of %d", len(places), len(out), len(in))
	}
	for i := range in {
		if out[i] != Fold(in[i]) {
			t.Fatalf("word %d is %q", i, out[i])
		}
	}
}
