package convert

import (
	"strings"
	"unicode"
	"unicode/utf8"

	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
)

// PieceBytes is what a piece counts towards text_bytes besides its text, its language and the unit of its section: the room its place,
// its marks and its framing take in an answer. It keeps an answer of many small pieces within twice text_bytes, also in JSON.
const PieceBytes = 128

// Clean makes the text of an engine fit a piece. It removes bytes that are not UTF-8, every control character but line feed and tab,
// the characters that turn the direction of text (U+202A to U+202E, U+2066 to U+2069) and the byte order mark (U+FEFF); the line and
// paragraph separators (U+2028, U+2029) become a line feed. Everything else stays, the joiners (U+200B to U+200D) too.
func Clean(s string) string {
	s = strings.ToValidUTF8(s, "")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == '\u2028' || r == '\u2029':
			return '\n'
		case unicode.IsControl(r), r >= '\u202a' && r <= '\u202e', r >= '\u2066' && r <= '\u2069', r == '\ufeff':
			return -1
		}
		return r
	}, s)
}

// Cut keeps the pieces that fit into textBytes, in their order, and cuts the text of the last one on a character boundary. A piece
// counts the bytes of its text, its language and the unit of its section, and [PieceBytes]. A piece with no text is left out. cut says
// that text was dropped. The piece that is cut is changed in place.
func Cut(pieces []*convertv1alpha1.Piece, textBytes uint64) (kept []*convertv1alpha1.Piece, cut bool) {
	left := textBytes
	for _, p := range pieces {
		text := p.GetText()
		if text == "" {
			continue
		}
		around := uint64(PieceBytes + len(p.GetLanguage()) + len(p.GetSection().GetUnit()))
		if around+uint64(len(text)) > left {
			if left > around {
				n := int(left - around) //nolint:gosec // below len(text)
				for n > 0 && !utf8.RuneStart(text[n]) {
					n--
				}
				if n > 0 {
					p.Text = text[:n]
					kept = append(kept, p)
				}
			}
			return kept, true
		}
		left -= around + uint64(len(text))
		kept = append(kept, p)
	}
	return kept, false
}
