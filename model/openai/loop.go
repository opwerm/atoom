package openai

import (
	"bytes"
	"slices"
	"strconv"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// A model that writes freely may get stuck: after good text it writes one thing again and again until its token limit. A loop is
// text whose end repeats one unit of at most loopUnit characters, loopTimes times after the first and over at least loopRunes
// characters. The numbers are far above what a page holds: a line of dots or a rule of dashes is none. A unit with no letter and
// no digit must be there loopBlankTimes times more, because a form may hold many empty rows that are all alike.
const (
	loopUnit       = 400
	loopTimes      = 12
	loopRunes      = 800
	loopBlankTimes = 40
	// loopStep is how many bytes come in between two looks at the end.
	loopStep = 256
	// loopTail is the characters at the end that hold every loop of loopTimes.
	loopTail = loopUnit * (loopTimes + 1)
)

// loopStart says whether the text ends in a loop, and how many bytes come before what is to be left out: the whole loop, or all of
// it but the first unit when that holds a letter or a digit. A look takes time in line with loopTail, not with the text.
func loopStart(text []byte) (int, bool) {
	back := lastRunes(text, loopTail)
	unit := loopUnitOf(back)
	if unit == 0 {
		return 0, false
	}
	size := 0
	for _, r := range back[:unit] {
		size += max(utf8.RuneLen(r), 1)
	}
	if size > len(text) { // only with bytes that are no UTF-8, which JSON does not give
		return 0, false
	}
	// The loop may begin before the tail.
	start := len(text) - size
	for start > 0 && text[start-1] == text[start-1+size] {
		start--
	}
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	one := text[start : start+size]
	if !bytes.ContainsFunc(one, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) {
		return start, len(text)-start >= size*(loopBlankTimes+1)
	}
	// The loop may begin inside a line or a word: the first unit goes on to its end.
	cut, sep := start+size, unicode.IsSpace
	if bytes.ContainsRune(one, '\n') {
		sep = func(r rune) bool { return r == '\n' }
	}
	if i := bytes.IndexFunc(text[cut-1:min(cut+size, len(text))], sep); i > 0 {
		cut += i - 1
	}
	return cut, true
}

// loopUnitOf is the length of the shortest unit that a text repeats at its end, or 0. back is the text from its last character: a
// suffix that repeats is a start of back that repeats, and the Z function gives how far for every length of the unit.
func loopUnitOf(back []rune) int {
	z := make([]int, min(loopUnit+1, len(back)))
	for p, left, right := 1, 0, 0; p < len(z); p++ {
		if p < right {
			z[p] = min(right-p, z[p-left])
		}
		for p+z[p] < len(back) && back[z[p]] == back[p+z[p]] {
			z[p]++
		}
		if p+z[p] > right {
			left, right = p, p+z[p]
		}
		if z[p] >= max(loopRunes, loopTimes*p) {
			return p
		}
	}
	return 0
}

// How a cut answer ends, in the words of the log.
const (
	endRepeats = "repeats" // the end is one piece again and again
	endGoesOn  = "goes_on" // it is not
	endUnknown = "unknown" // too short to hold such an end
)

// What the log calls a repetition is looser than the loop that the client ends ([loopStart]): it changes no answer, so a wrong
// word costs no more than a wrong advice. The end counts when it repeats one piece character for character, and that repeating
// end is at least endTimes pieces long and at least endRunes characters; the pieces need not start or end where the text's words
// and lines do, and the last may be cut. So the longest piece that is seen is endTail/endTimes characters. Items of a list that
// differ in anything are no repetition. A piece with no letter and no digit, such as an empty row of a form, counts only as it
// does for a loop; but an end of white space alone is a repetition from endRunes characters on, whatever its pattern.
const (
	endTimes = 3
	endRunes = 400
	// endTail is the most characters at the end that are looked at.
	endTail = 1 << 16
)

// cutEnd says how a cut answer ends. It only reads the text. An answer with a schema is JSON that is cut anywhere, mostly inside a
// string: its escapes are decoded first, so that an empty row in it counts as one, with no letter of a \n.
func cutEnd(content string, isJSON bool) string {
	text := []byte(content)
	if isJSON {
		text = unescaped(text)
	}
	// The cut may have broken the last character: what is left of one is at most three broken bytes. More are the model's.
	for range utf8.UTFMax - 1 {
		r, size := utf8.DecodeLastRune(text)
		if r != utf8.RuneError {
			break
		}
		text = text[:len(text)-size]
	}
	back := lastRunes(text, endTail)
	switch {
	case repeatsAtEnd(back):
		return endRepeats
	case len(back) < endRunes:
		return endUnknown
	}
	return endGoesOn
}

// repeatsAtEnd says whether back, a text from its last character, starts with a repetition. It takes time in line with the length
// of back: z is the Z function of [loopUnitOf], here for a unit of every length.
func repeatsAtEnd(back []rune) bool {
	word := slices.IndexFunc(back, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) })
	space := slices.IndexFunc(back, func(r rune) bool { return !unicode.IsSpace(r) })
	if space < 0 {
		space = len(back)
	}
	if space >= endRunes {
		return true
	}
	z := make([]int, len(back))
	for p, left, right := 1, 0, 0; p < len(back); p++ {
		if p < right {
			z[p] = min(right-p, z[p-left])
		}
		for p+z[p] < len(back) && back[z[p]] == back[p+z[p]] {
			z[p]++
		}
		if p+z[p] > right {
			left, right = p, p+z[p]
		}
		enough := max(endRunes, endTimes*p)
		if word < 0 || word >= p { // the unit has no letter and no digit
			enough = max(loopRunes, (loopBlankTimes+1)*p)
		}
		if p+z[p] >= enough {
			return true
		}
	}
	return false
}

// lastRunes are the last characters of a text, at most n, from the last one.
func lastRunes(text []byte, n int) []rune {
	back := make([]rune, 0, min(n, len(text)))
	for rest := text; len(rest) > 0 && len(back) < n; {
		r, size := utf8.DecodeLastRune(rest)
		back, rest = append(back, r), rest[:len(rest)-size]
	}
	return back
}

// unescaped is a copy of JSON text with its escapes decoded. An escape that the cut broke is left out; one that is wrong in the
// middle stays as it is.
func unescaped(text []byte) []byte {
	out := make([]byte, 0, len(text))
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c != '\\' {
			out = append(out, c)
			continue
		}
		if i++; i == len(text) {
			break
		}
		switch c = text[i]; c {
		case 'n':
			c = '\n'
		case 't':
			c = '\t'
		case 'r':
			c = '\r'
		case 'b', 'f':
			c = ' '
		case 'u':
			r, ok := hexRune(text[i+1:])
			if !ok {
				if len(text)-(i+1) < 4 { // the cut
					return out
				}
				out = append(out, '\\', 'u')
				continue
			}
			i += 4
			if utf16.IsSurrogate(r) && bytes.HasPrefix(text[i+1:], []byte(`\u`)) {
				if low, ok := hexRune(text[i+3:]); ok {
					r, i = utf16.DecodeRune(r, low), i+6
				}
			}
			out = utf8.AppendRune(out, r)
			continue
		}
		out = append(out, c)
	}
	return out
}

// hexRune reads the four digits of a \u escape.
func hexRune(text []byte) (rune, bool) {
	if len(text) < 4 {
		return 0, false
	}
	n, err := strconv.ParseUint(string(text[:4]), 16, 16)
	return rune(n), err == nil
}

// unlooped is the text without the loop at its end, and whether there was one.
func unlooped(text []byte) (string, bool) {
	cut, ok := loopStart(text)
	if !ok {
		return string(text), false
	}
	return string(bytes.TrimRightFunc(text[:cut], unicode.IsSpace)), true
}
