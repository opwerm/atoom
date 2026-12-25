package convert

import (
	"unicode/utf8"

	"atoom.id/common/cleantext"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
)

// PieceBytes is what a piece counts towards text_bytes besides its text, its language and the unit of its section: the room its place,
// its marks and its framing take in an answer. It keeps an answer of many small pieces within twice text_bytes, also in JSON.
const PieceBytes = 128

// Clean makes the text of an engine fit a piece, as [cleantext.Clean] says: no control character but line feed and tab, none of
// the characters that turn the direction of text or that show as nothing.
func Clean(s string) string { return cleantext.Clean(s) }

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
