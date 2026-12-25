package words

import (
	"slices"
	"unicode"

	"atoom.id/search/words/internal/snowball"
	"atoom.id/search/words/internal/snowball/czech"
	"atoom.id/search/words/internal/snowball/danish"
	"atoom.id/search/words/internal/snowball/dutch"
	"atoom.id/search/words/internal/snowball/english"
	"atoom.id/search/words/internal/snowball/finnish"
	"atoom.id/search/words/internal/snowball/french"
	"atoom.id/search/words/internal/snowball/german"
	"atoom.id/search/words/internal/snowball/greek"
	"atoom.id/search/words/internal/snowball/hungarian"
	"atoom.id/search/words/internal/snowball/italian"
	"atoom.id/search/words/internal/snowball/norwegian"
	"atoom.id/search/words/internal/snowball/polish"
	"atoom.id/search/words/internal/snowball/portuguese"
	"atoom.id/search/words/internal/snowball/romanian"
	"atoom.id/search/words/internal/snowball/russian"
	"atoom.id/search/words/internal/snowball/serbian"
	"atoom.id/search/words/internal/snowball/spanish"
	"atoom.id/search/words/internal/snowball/swedish"
)

// rules of a language: how it cuts endings, if Snowball knows it, and in which letters it is written.
type rules struct {
	stem    func(*snowball.Env) bool
	scripts []*unicode.RangeTable
}

var (
	latin    = []*unicode.RangeTable{unicode.Latin}
	cyrillic = []*unicode.RangeTable{unicode.Cyrillic}
	both     = []*unicode.RangeTable{unicode.Latin, unicode.Cyrillic}
)

var languages = map[string]rules{
	"bg": {nil, cyrillic}, // no rules
	"bs": {serbian.Stem, latin},
	"cs": {czech.Stem, latin},
	"da": {danish.Stem, latin},
	"de": {german.Stem, latin},
	"el": {greek.Stem, []*unicode.RangeTable{unicode.Greek}},
	"en": {english.Stem, latin},
	"es": {spanish.Stem, latin},
	"fi": {finnish.Stem, latin},
	"fr": {french.Stem, latin},
	"hr": {serbian.Stem, latin},
	"hu": {hungarian.Stem, latin},
	"it": {italian.Stem, latin},
	"mk": {nil, cyrillic}, // no rules
	"nb": {norwegian.Stem, latin},
	"nl": {dutch.Stem, latin},
	"pl": {polish.Stem, latin},
	"pt": {portuguese.Stem, latin},
	"ro": {romanian.Stem, latin},
	"ru": {russian.Stem, cyrillic},
	"sl": {nil, latin}, // no rules
	"sr": {serbian.Stem, both},
	"sv": {swedish.Stem, latin},
}

// Known gives the tags of the languages this package knows, sorted.
func Known() []string {
	var o []string
	for t := range languages {
		o = append(o, t)
	}
	slices.Sort(o)
	return o
}

// writes reports whether a word can be of the language: every letter is of one of its scripts, and there is no digit.
func (r rules) writes(w string) bool {
	for _, t := range r.scripts {
		ok := false
		for _, c := range w {
			if unicode.Is(unicode.Mn, c) {
				continue
			}
			if ok = unicode.Is(t, c); !ok {
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// stems cuts the endings of a word, as written and as folded, because many people write without accents.
func (r rules) stems(word, folded string) []string {
	if r.stem == nil || len(folded) > 100 {
		return nil
	}
	var o []string
	for _, w := range []string{word, folded} {
		e := snowball.NewEnv(w)
		r.stem(e)
		if s := Fold(e.Current()); s != "" && !slices.Contains(o, s) {
			o = append(o, s)
		}
		if word == folded {
			break
		}
	}
	return o
}
