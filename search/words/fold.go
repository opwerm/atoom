package words

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// foldVersion is the version of the rule in Fold. The word lists are folded by the same rule, and a release says by which one.
const foldVersion = 1

// letters that Unicode does not decompose into a letter and an accent
var foldMore = strings.NewReplacer("ß", "ss", "ø", "o", "æ", "ae", "œ", "oe", "ł", "l", "đ", "d", "ð", "d", "þ", "th", "ı", "i", "ς", "σ")

func ascii(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// Fold makes a word simple: small letters without accents. The Russian й stays, because it is a letter of its own.
func Fold(s string) string {
	if ascii(s) {
		return strings.ToLower(s)
	}
	var b strings.Builder
	var last rune
	for _, r := range norm.NFKD.String(strings.ToLower(s)) {
		if !unicode.Is(unicode.Mn, r) || r == '\u0306' && last == 'и' {
			b.WriteRune(r)
		}
		last = r
	}
	return foldMore.Replace(norm.NFC.String(b.String()))
}

// raw is a word of a text before folding: small letters, accents kept (the rules and the detector need them).
type raw struct {
	word       string
	start, end int
	paragraph  bool // the first word after an empty line
	line       bool // the first word after the end of a line
}

func inWord(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r)
}

// silent are signs that a reader does not see and that may stand inside a word: a soft hyphen, joiners and a mark of order.
func silent(r rune) bool {
	return r == '\u00ad' || r == '\u200b' || r == '\u200c' || r == '\u200d' || r == '\u2060' || r == '\ufeff'
}

func split(s string) []raw {
	out := make([]raw, 0, len(s)/6+1)
	breaks, lines := false, 0
	add := func(start, end int, hidden bool) {
		w := s[start:end]
		if hidden {
			w = strings.Map(func(r rune) rune {
				if silent(r) {
					return -1
				}
				return r
			}, w)
		}
		put := func(w string) {
			if len(w) > MaxWordBytes {
				w = strings.ToValidUTF8(w[:MaxWordBytes], "")
			}
			out = append(out, raw{w, start, end, breaks, lines > 0})
			breaks, lines = false, 0
		}
		if ascii(w) {
			put(strings.ToLower(w))
			return
		}
		// a sign that stands for several, such as a ligature, may hold more than one word
		for _, x := range strings.FieldsFunc(norm.NFKC.String(strings.ToLower(w)), func(r rune) bool { return !inWord(r) }) {
			put(x)
		}
	}
	start, hidden := -1, false
	for i, r := range s {
		switch {
		case r < utf8.RuneSelf && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'), r >= utf8.RuneSelf && r != utf8.RuneError && inWord(r):
			if start < 0 {
				start = i
			}
		case silent(r):
			hidden = hidden || start >= 0
		default:
			if start >= 0 {
				add(start, i, hidden)
				start, hidden = -1, false
			}
			if r == '\n' {
				lines++
				breaks = breaks || lines > 1
			}
		}
	}
	if start >= 0 {
		add(start, len(s), hidden)
	}
	return out
}
