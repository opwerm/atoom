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
