package convert

import (
	"strings"
	"unicode"
	"unicode/utf8"

	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
)

// Clean makes the text of an engine fit a piece: it removes bytes that are not UTF-8 and every control character but line feed and
// tab.
func Clean(s string) string {
	s = strings.ToValidUTF8(s, "")
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// Cut keeps at most textBytes of text of the pieces, in their order, and cuts on a character boundary; a textBytes of 0 means no
// limit. A piece with no text is left out. cut says that text was dropped. The pieces that are cut are changed in place.
func Cut(pieces []*convertv1alpha1.Piece, textBytes uint64) (kept []*convertv1alpha1.Piece, cut bool) {
	left := textBytes
	for _, p := range pieces {
		text := p.GetText()
		if text == "" {
			continue
		}
		if textBytes != 0 && uint64(len(text)) > left {
			n := int(left) //nolint:gosec // below len(text)
			for n > 0 && !utf8.RuneStart(text[n]) {
				n--
			}
			if n > 0 {
				p.Text = text[:n]
				kept = append(kept, p)
			}
			return kept, true
		}
		if textBytes != 0 {
			left -= uint64(len(text))
		}
		kept = append(kept, p)
	}
	return kept, false
}
