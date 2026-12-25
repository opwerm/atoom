package engine

import (
	"strings"
	"testing"

	"atoom.id/search"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/words"
)

// The cut by bytes that the contract states is the one that the words library makes.
func TestTheCutIsTheContracts(t *testing.T) {
	if words.MaxPlaceBytes != search.PlaceBytes || words.WordBytes != search.WordBytes {
		t.Error(words.MaxPlaceBytes, words.WordBytes)
	}
}

// The words beside all places of one document have a bound of their own, which the test makes small: what is over it is left out, of
// the later places first, and the document is partly searchable.
func TestTheBoundOfADocumentBesideItsPlaces(t *testing.T) {
	schema, err := search.NewSchema(&searchv1alpha1.Declaration{Languages: []string{"en"}, ExactParts: []string{"from"}})
	if err != nil {
		t.Fatal(err)
	}
	w, err := OpenWords(schema, "")
	if err != nil {
		t.Fatal(err)
	}
	if w.besideBytes != search.BesideBytes {
		t.Fatal("the bound is", w.besideBytes)
	}
	// A name of one word of one letter, which each of three texts gets beside it: 11 bytes each.
	parts := []*searchv1alpha1.Part{{Name: "from", Text: "x"}, {Name: "page", Text: "one"}, {Name: "page", Text: "two"}, {Name: "page", Text: "three"}}
	for bound, want := range map[int]int{33: 3, 32: 2, 11: 1, 10: 0} {
		w.besideBytes = bound
		places, partly := w.places(parts)
		n := 0
		for _, p := range places {
			n += len(p.beside)
		}
		if n != want || partly != (want < 3) {
			t.Errorf("a bound of %d bytes: %d words beside, partly %v", bound, n, partly)
		}
	}
}

// Whatever the words are, a place stays below what a tsvector holds: 1,048,575 bytes of words and positions.
func TestAPlaceFitsATsvector(t *testing.T) {
	schema, err := search.NewSchema(&searchv1alpha1.Declaration{Languages: words.Known(), ExactParts: []string{"from"}, BesideNames: search.MaxBeside, BesideText: search.MaxBeside})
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
		// Twice as a text, whose pieces stand beside one another, and as names, which are beside them all.
		places, _ := w.places([]*searchv1alpha1.Part{{Name: "page", Text: text}, {Name: "from", Text: text}})
		if len(places) < 4 {
			t.Errorf("%s: %d places", name, len(places))
		}
		for _, p := range places {
			if n := stored(vector(p)); n > 1<<20-1 {
				t.Errorf("%s: a place of %d words and %d beside them is %d bytes", name, len(p.words), len(p.beside), n)
			}
		}
	}
}

// stored is what PostgreSQL counts of a tsvector written as this text: the bytes of each word, and where it has positions, their number
// and each of them in two bytes, at an even byte.
func stored(text string) (n int) {
	for _, lexeme := range strings.Fields(text) {
		end := strings.LastIndexByte(lexeme, '\'')
		n += end - 1
		if positions := lexeme[end+1:]; positions != "" {
			n += n%2 + 2 + 2*(1+strings.Count(positions, ","))
		}
	}
	return n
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
