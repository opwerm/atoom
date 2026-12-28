package openai

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

// rows are n different rows of a page.
func rows(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "Chapter %d, about the %d. thing %s %d\n", i, i*7, strings.Repeat(".", 60+i%9), i*3)
	}
	return b.String()
}

func TestLoops(t *testing.T) {
	const good = "Straat 1\nабв, een goede tekst.\n"
	blank := "| " + strings.Repeat("     | ", 12) + "\n" // an empty row of a form, 87 characters
	for name, c := range map[string]struct {
		text string
		keep string // "" is no loop
	}{
		"a line":                       {good + strings.Repeat("the same line\n", 80), good + "the same line"},
		"a word":                       {good + strings.Repeat("ja ", 400), good + "ja"},
		"a letter":                     {good + strings.Repeat("я", 900), good + "я"},
		"two rows in turn":             {good + strings.Repeat("| 1 | a |\n| 2 | b |\n", 60), good + "| 1 | a |\n| 2 | b |"},
		"it stops inside a row":        {good + strings.Repeat("| 1 | a |\n", 100) + "| 1 |", good + "| 1 | a |"},
		"empty cells":                  {good + strings.Repeat("|   ", 500), strings.TrimSpace(good)},
		"dots without end":             {good + "Total " + strings.Repeat(".", 900), good + "Total"},
		"nothing before it":            {strings.Repeat("- ", 500), "-none-"},
		"a unit of 400 characters":     {good + strings.Repeat("ю"+strings.Repeat("x", 398)+"\n", 14), good + "ю" + strings.Repeat("x", 398)},
		"a page":                       {rows(60), ""},
		"a list of contents, all dots": {good + "Chapter " + strings.Repeat(".", 700), ""},
		"twenty empty rows of a form":  {good + strings.Repeat(blank, 20), ""},
		"sixty empty rows":             {good + strings.Repeat(blank, 60), strings.TrimSpace(good)},
		"a short row, 60 times":        {good + strings.Repeat("| 0 | 0 |\n", 60), ""},
		"eleven long rows, all alike":  {good + strings.Repeat(strings.Repeat("z", 99)+"\n", 11), ""},
		"a loop that ended":            {good + strings.Repeat("the same line\n", 80) + rows(3), ""},
		"nothing":                      {"", ""},
	} {
		got, looped := unlooped([]byte(c.text))
		switch want := strings.TrimPrefix(c.keep, "-none-"); {
		case looped != (c.keep != ""):
			t.Errorf("%s: looped %v", name, looped)
		case looped && got != want:
			t.Errorf("%s: kept %q", name, got)
		case !looped && got != c.text:
			t.Errorf("%s: changed", name)
		}
	}
}

// Whatever the text is, what is kept is a start of it and whole characters.
func FuzzLoops(f *testing.F) {
	f.Add("Straat 1\n", "абв ", uint16(300))
	f.Add("", "\xff", uint16(900))
	f.Add("a", "€\xe2", uint16(500))
	f.Fuzz(func(t *testing.T, start, unit string, n uint16) {
		text := start + strings.Repeat(unit, int(n)%2000)
		if len(text) > 1<<20 {
			return
		}
		got, looped := unlooped([]byte(text))
		if !strings.HasPrefix(text, got) || !looped && got != text || utf8.ValidString(text) && !utf8.ValidString(got) {
			t.Errorf("%q of %q %q %d", got, start, unit, n)
		}
	})
}

func BenchmarkALookAtTheEnd(b *testing.B) {
	for name, text := range map[string]string{"page": rows(400), "almost a loop": strings.Repeat("a", 799)} {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				loopStart([]byte(text))
			}
		})
	}
}
