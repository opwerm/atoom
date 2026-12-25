package model

import (
	"strings"
	"unicode"
)

// Clean makes text of a model fit an answer. It removes bytes that are not UTF-8, every control character but line feed and tab,
// the characters that turn the direction of text (U+202A to U+202E, U+2066 to U+2069), the byte order mark (U+FEFF) and the tag
// characters (U+E0000 to U+E007F), which show as nothing and can carry hidden words into a later prompt (the flags that are
// spelled with them lose their letters); the line and paragraph separators (U+2028, U+2029) become a line feed. Everything else
// stays, the joiners (U+200B to U+200D) and the direction marks (U+200E, U+200F, U+061C), which Hebrew and Arabic text needs, too.
func Clean(s string) string {
	s = strings.ToValidUTF8(s, "")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == '\u2028' || r == '\u2029':
			return '\n'
		case unicode.IsControl(r), r >= '\u202a' && r <= '\u202e', r >= '\u2066' && r <= '\u2069', r == '\ufeff', r >= 0xe0000 && r <= 0xe007f:
			return -1
		}
		return r
	}, s)
}
