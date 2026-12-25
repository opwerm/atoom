// Package cleantext is the one place that says which characters a text from an engine or a model may not hold. The ports that
// answer with such text use it, so that they cannot differ.
package cleantext

import (
	"strings"
	"unicode"
)

// Clean removes from s
//
//   - bytes that are not UTF-8,
//   - every control character but line feed and tab,
//   - U+202A to U+202E and U+2066 to U+2069, which turn the direction of text,
//   - U+FEFF, U+2060 to U+2064 and U+206A to U+206F: the byte order mark, the word joiner, the invisible operators and the
//     deprecated format characters,
//   - U+115F, U+1160, U+3164 and U+FFA0, the fillers of Hangul,
//   - U+1D173 to U+1D17A, the format characters of musical notation,
//   - U+E0000 to U+E007F, the tag characters, and U+E0100 to U+E01EF, the supplementary variation selectors.
//
// The line and paragraph separators (U+2028, U+2029) become a line feed. Everything else stays, also other characters that show
// as nothing: the soft hyphen (U+00AD), the zero width space and the joiners (U+200B to U+200D), the direction marks (U+200E,
// U+200F, U+061C), which Hebrew and Arabic text needs, and the variation selectors of emoji (U+FE00 to U+FE0F). With the tags,
// the flags that are spelled with them lose their letters; without the supplementary selectors, an ideographic variation sequence
// is left with its base character.
func Clean(s string) string {
	s = strings.ToValidUTF8(s, "")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == '\u2028' || r == '\u2029':
			return '\n'
		case Forbidden(r):
			return -1
		}
		return r
	}, s)
}

// Forbidden reports whether a cleaned text never holds r.
func Forbidden(r rune) bool {
	switch {
	case r == '\n' || r == '\t':
		return false
	case r >= '\u2028' && r <= '\u202e', r >= '\u2060' && r <= '\u2064', r >= '\u2066' && r <= '\u206f', r == '\ufeff',
		r == '\u115f', r == '\u1160', r == '\u3164', r == '\uffa0', r >= 0x1d173 && r <= 0x1d17a,
		r >= 0xe0000 && r <= 0xe007f, r >= 0xe0100 && r <= 0xe01ef:
		return true
	}
	return unicode.IsControl(r)
}
