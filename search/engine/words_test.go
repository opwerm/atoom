package engine

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"atoom.id/search"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/words"
)

func library(t *testing.T, languages ...string) *words.Words {
	t.Helper()
	w, err := words.New(words.Options{Languages: languages})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// The engine marks what the words library marks.
func TestMarkIsTheLibrarys(t *testing.T) {
	w := library(t, "en", "nl", "ru")
	some := strings.Fields(`contract contracts huis huizen the of the договор договоры e-mail a a b ½ Straße strasse contractor "a b" "a b a" "the contract" con* hui* OR -b x² ﬁn`)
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
		var got []words.Span
		for _, s := range mark(e, w.Tokens(text, "")) {
			got = append(got, words.Span{Start: int(s.GetStart()), End: int(s.GetEnd())})
		}
		if want := w.Mark(e, text, ""); !slices.Equal(got, want) {
			t.Fatalf("seed %d: %q in %q: %v, want %v", seed, query, text, got, want)
		}
		marked += len(got)
	}
	if marked == 0 {
		t.Error("nothing was marked")
	}
}

// A reader may send the largest text and query again and again.
func TestMarkOfTheLargestTextIsQuick(t *testing.T) {
	w := library(t, words.Known()...)
	var query strings.Builder
	for i := range 64 {
		query.WriteString("é" + letters(i) + " ")
	}
	e, err := w.Parse(query.String())
	if err != nil {
		t.Fatal(err)
	}
	text := w.Tokens(strings.Repeat("à ", 1<<20/3), "")
	begin := time.Now()
	mark(e, text)
	if took := time.Since(begin); took > 5*time.Second {
		t.Errorf("%d words took %s", len(text), took)
	}
}

// Whatever the words are, a place stays below what a tsvector holds: 1,048,575 bytes of words and positions.
func TestAPlaceFitsATsvector(t *testing.T) {
	schema, err := search.NewSchema(&searchv1alpha1.Declaration{Languages: words.Known()})
	if err != nil {
		t.Fatal(err)
	}
	w, err := OpenWords(schema, "")
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"many forms": strings.Join(each(6000, func(i int) string {
			return "é" + letters(i)
		}), " "),
		"long words": strings.Join(each(6000, func(i int) string {
			return strings.Repeat("é", 190) + letters(i)
		}), " "),
		"one letter": strings.Repeat("x ", 6000),
	} {
		places := w.cut(&searchv1alpha1.Part{Text: text})
		if len(places) < 2 {
			t.Errorf("%s: %d places", name, len(places))
		}
		for _, p := range places {
			v := vector(p.words)
			// Quotes, colons and spaces are in the text and not in the vector, and a position is two bytes and at most four digits and a letter.
			if len(v) > 1<<20-1 {
				t.Errorf("%s: a place of %d words is %d bytes", name, len(p.words), len(v))
			}
		}
	}
}

func each(n int, f func(int) string) (out []string) {
	for i := range n {
		out = append(out, f(i))
	}
	return out
}

// letters writes a number as three letters.
func letters(i int) string {
	const all = "abcdefghijklmnopqrstuvwxyz"
	return string([]byte{all[i%26], all[i/26%26], all[i/676%26]})
}
