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
//   - the characters that turn the direction of text (U+202A to U+202E, U+2066 to U+2069),
//   - the byte order mark (U+FEFF), the word joiner and the invisible operators (U+2060 to U+2064),
//   - the tag characters (U+E0000 to U+E007F) and the supplementary variation selectors (U+E0100 to U+E01EF).
//
// The last three groups show as nothing and can carry hidden words into a later prompt. With them, the flags that are spelled with
// tags lose their letters, and an ideographic variation sequence is left with its base character. The line and paragraph separators
// (U+2028, U+2029) become a line feed. Everything else stays, the joiners (U+200B to U+200D) and the direction marks (U+200E,
// U+200F, U+061C), which Hebrew and Arabic text needs, too.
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
	case r >= '\u2028' && r <= '\u202e', r >= '\u2060' && r <= '\u2064', r >= '\u2066' && r <= '\u2069', r == '\ufeff',
		r >= 0xe0000 && r <= 0xe007f, r >= 0xe0100 && r <= 0xe01ef:
		return true
	}
	return unicode.IsControl(r)
}
