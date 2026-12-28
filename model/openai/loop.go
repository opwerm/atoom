package openai

import (
	"bytes"
	"unicode"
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
	back := make([]rune, 0, loopTail) // the end of the text, from its last character
	for rest := text; len(rest) > 0 && len(back) < loopTail; {
		r, n := utf8.DecodeLastRune(rest)
		back, rest = append(back, r), rest[:len(rest)-n]
	}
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

// unlooped is the text without the loop at its end, and whether there was one.
func unlooped(text []byte) (string, bool) {
	cut, ok := loopStart(text)
	if !ok {
		return string(text), false
	}
	return string(bytes.TrimRightFunc(text[:cut], unicode.IsSpace)), true
}
