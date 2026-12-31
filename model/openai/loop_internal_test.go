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

func TestTheEndOfACutAnswer(t *testing.T) {
	const open = `{"description":"`
	var emoji strings.Builder // different characters, each written as a surrogate pair
	for i := range 1000 {
		fmt.Fprintf(&emoji, `\ud83d\u%04x`, 0xde00+i%64+i/64)
	}
	// An empty row of a form as JSON writes it: decoded it has no letter, so 20 of them are no loop.
	row := "| " + strings.Repeat("     | ", 12) + `\n`
	// A long part of a list, with quotes: far longer than a unit of a loop that is ended.
	var part, similar strings.Builder
	for i := range 12 {
		fmt.Fprintf(&part, "- a \"sign\" on shelf %d, with the word \"open\" in red letters\n", i)
	}
	for i := range 80 {
		fmt.Fprintf(&similar, "- a \"sign\" on shelf %d, with the word \"open\" in red letters\n", i)
	}
	// 400 characters that repeat, and before them one that ends the repetition.
	four := strings.Repeat("abcd ", 80)
	before := rows(10) + "#"
	asJSON := strings.NewReplacer(`"`, `\"`, "\n", `\n`).Replace
	three := "The list:\n" + strings.Repeat(part.String(), 3) + part.String()[:333]
	for name, c := range map[string]struct {
		text string
		json bool
		want string
	}{
		"a long part of a list":       {three, false, endRepeats},
		"a long part, JSON":           {open + asJSON(three), true, endRepeats},
		"a long part, cut in a quote": {open + asJSON("The list:\n"+strings.Repeat(part.String(), 3)) + `- a \`, true, endRepeats},
		"a long part, twice":          {"The list:\n" + strings.Repeat(part.String(), 2), false, endGoesOn},
		"similar items":               {similar.String(), false, endGoesOn},
		"similar items, JSON":         {open + asJSON(similar.String()), true, endGoesOn},
		"a line, some times":          {rows(10) + strings.Repeat("a \"sign\" with the word \"open\" in red\n", 12), false, endRepeats},
		"a few alike at the end":      {rows(10) + strings.Repeat("- an empty box\n", 5), false, endGoesOn},
		"a repeated line":             {strings.Repeat("the same line\n", 80), false, endRepeats},
		"a broken last character":     {strings.Repeat("я ", 600) + "\xd1", false, endRepeats},
		"a replaced last character":   {strings.Repeat("ja ", 400) + "\ufffd", false, endRepeats},
		"a page":                      {rows(60), false, endGoesOn},
		"399 characters, repeating":   {four[1:], false, endUnknown},
		"400 characters, repeating":   {four, false, endRepeats},
		"an end of 399 that repeats":  {before + four[1:], false, endGoesOn},
		"an end of 400 that repeats":  {before + four, false, endRepeats},
		"a very long piece":           {strings.Repeat(rows(40), 3), false, endRepeats},
		"a broken 4-byte character":   {strings.Repeat("я ", 600) + "\xf0\x9f\x98", false, endRepeats},
		"stuck on broken characters":  {rows(10) + strings.Repeat("\ufffd", 900), false, endRepeats},
		"399 blank characters":        {strings.Repeat(" \n\t", 133), false, endUnknown},
		"400 blank characters":        {strings.Repeat(" \n\t", 133) + " ", false, endRepeats},
		"a blank end":                 {rows(10) + strings.Repeat("\n  \n \n\n ", 60), false, endRepeats},
		"JSON, a wrong escape":        {open + `\uzzzz ` + strings.Repeat(`the same line\n`, 80), true, endRepeats},
		"JSON, a wrong escape, on":    {open + `\uzzzz ` + strings.ReplaceAll(rows(60), "\n", `\n`), true, endGoesOn},
		"short":                       {"half a descr", false, endUnknown},
		"a short repetition":          {strings.Repeat("ja ", 100), false, endUnknown},
		"nothing":                     {"", false, endUnknown},
		"nothing of JSON":             {"", true, endUnknown},
		"JSON, lines":                 {open + strings.Repeat(`the same line\n`, 80) + `the sa`, true, endRepeats},
		"JSON, cut after a backslash": {open + strings.Repeat(`a \"sign\"\t\\ `, 100) + `a \`, true, endRepeats},
		"JSON, cut in a \\u escape":   {open + strings.Repeat(`\u044f `, 900) + `\u04`, true, endRepeats},
		"JSON, cut in a pair":         {open + strings.Repeat(`\ud83d\ude00`, 900) + `\ud83d`, true, endRepeats},
		"JSON, pairs that differ":     {open + emoji.String(), true, endGoesOn},
		"JSON, only newlines":         {open + strings.Repeat(`\n`, 900), true, endRepeats},
		"JSON, twenty empty rows":     {open + rows(10) + strings.Repeat(row, 20), true, endGoesOn},
		"JSON, the same elements":     {`{"items":[` + strings.Repeat(`{"name":""},`, 100), true, endRepeats},
		"JSON, goes on":               {open + strings.ReplaceAll(rows(60), "\n", `\n`), true, endGoesOn},
		"JSON, short once decoded":    {open + strings.Repeat(`\u044f`, 200), true, endUnknown},
	} {
		if got := cutEnd(c.text, c.json); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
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
