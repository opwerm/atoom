// Package words is the language work of the search port (search.Words): it splits a text into words, folds them, and gives the base forms of
// each by the stemming rules of Snowball. No database takes part in it.
//
// It is the first form of the library, with three languages, no word lists and no way to tell the language of a paragraph: a text without
// a hint is taken to be in every language it was opened with. The port's page says what the full library adds.
package words

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"atoom.id/search"
	"atoom.id/search/words/internal/snowball"
	"atoom.id/search/words/internal/snowball/dutch"
	"atoom.id/search/words/internal/snowball/english"
	"atoom.id/search/words/internal/snowball/russian"
)

// version names the rules below. A change of what a text gives raises it.
const version = "atoom-words-rules-1 snowball-3.2.0"

const (
	maxWord  = 400    // bytes; a longer word is known by its beginning
	maxStem  = 100    // bytes; a longer word is no word of a language
	maxCache = 50_000 // words whose forms are kept
)

type language struct {
	tag      string
	cyrillic bool
	stem     func(*snowball.Env) bool
}

var known = []language{
	{tag: "en", stem: english.Stem},
	{tag: "nl", stem: dutch.Stem},
	{tag: "ru", stem: russian.Stem, cyrillic: true},
}

// Options says which languages the library works in.
type Options struct {
	Languages []string // BCP 47 tags, at least one (Declaration.languages)
	Lists     string   // the directory of a release of word lists; empty: the rules alone
	Digest    string   // the digest of those lists (Declaration.word_lists)
}

// Words is the library, opened. It implements search.Words.
type Words struct {
	langs []language
	mu    sync.RWMutex
	cache map[string][]string
}

var _ search.Words = (*Words)(nil)

// ErrLists refuses word lists: this form of the library reads none.
var ErrLists = errors.New("words: this version of the library has no word lists: leave the directory and word_lists empty")

// New opens the library. It refuses a language it does not know.
func New(o Options) (*Words, error) {
	if o.Lists != "" || o.Digest != "" {
		return nil, ErrLists
	}
	if len(o.Languages) == 0 {
		return nil, errors.New("words: no language")
	}
	w := &Words{cache: map[string][]string{}}
	for _, tag := range o.Languages {
		i := slices.IndexFunc(known, func(l language) bool { return l.tag == tag })
		if i < 0 {
			return nil, fmt.Errorf("words: the language %q is not known", tag)
		}
		w.langs = append(w.langs, known[i])
	}
	return w, nil
}

// Version implements search.Words.
func (w *Words) Version() string { return version }

// Lists implements search.Words.
func (w *Words) Lists() string { return "" }

// Languages implements search.Words.
func (w *Words) Languages() []string {
	out := make([]string, 0, len(w.langs))
	for _, l := range w.langs {
		out = append(out, l.tag)
	}
	return out
}

// Forget implements search.Words.
func (w *Words) Forget() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cache = map[string][]string{}
}

// Text implements search.Words. A hint that names no language of the library changes nothing.
func (w *Words) Text(text, hint string) []search.Word {
	langs := w.langs
	if i := slices.IndexFunc(langs, func(l language) bool { return l.tag == hint }); i >= 0 {
		langs = langs[i : i+1]
	}
	return w.words(text, langs)
}

// Query implements search.Words.
func (w *Words) Query(text string, languages []string) []search.Word {
	var langs []language
	for _, l := range w.langs {
		if slices.Contains(languages, l.tag) {
			langs = append(langs, l)
		}
	}
	return w.words(text, langs)
}

func (w *Words) words(text string, langs []language) []search.Word {
	var out []search.Word
	split(text, func(raw string, start, end int) {
		written := Fold(raw)
		if written == "" {
			return
		}
		out = append(out, search.Word{Start: start, End: end, Written: written, Forms: w.forms(raw, written, langs)})
	})
	return out
}

// split calls each for every run of letters, digits and marks, in lower case and compatibility form, with its accents: the stemmers need
// them. A segment of the text that cannot be cut (a letter with its marks, a ligature) keeps its place as a whole.
func split(text string, each func(raw string, start, end int)) {
	var word strings.Builder
	start, end := 0, 0
	flush := func() {
		if word.Len() > 0 {
			raw := word.String()
			if len(raw) > maxWord {
				raw = cut(raw, maxWord)
			}
			each(raw, start, end)
			word.Reset()
		}
	}
	for at := 0; at < len(text); {
		n := 1
		if text[at] >= utf8.RuneSelf || at+1 < len(text) && text[at+1] >= utf8.RuneSelf {
			if n = norm.NFKC.NextBoundaryInString(text[at:], true); n <= 0 {
				n = 1
			}
		}
		segment := text[at : at+n]
		if n > 1 || segment[0] >= utf8.RuneSelf {
			segment = norm.NFKC.String(strings.ToLower(segment))
		} else if c := segment[0]; 'A' <= c && c <= 'Z' {
			segment = string(rune(c + 'a' - 'A'))
		}
		for _, r := range segment {
			if r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r)) {
				if word.Len() == 0 {
					start = at
				}
				word.WriteRune(r)
				end = at + n
			} else {
				flush()
			}
		}
		at += n
	}
	flush()
}

// cut gives the beginning of a word, never a part of a rune.
func cut(s string, most int) string {
	if len(s) <= most {
		return s
	}
	for most > 0 && !utf8.RuneStart(s[most]) {
		most--
	}
	return s[:most]
}

// letters that Unicode does not take apart into a letter and an accent
var plain = strings.NewReplacer("ß", "ss", "ø", "o", "æ", "ae", "œ", "oe", "ł", "l", "đ", "d", "ð", "d", "þ", "th", "ı", "i", "ς", "σ")

// Fold takes the case and the accents off a word. й keeps its mark: it is a letter of its own.
func Fold(s string) string {
	if !strings.ContainsFunc(s, func(r rune) bool { return r >= utf8.RuneSelf }) {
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
	return cut(plain.Replace(norm.NFC.String(b.String())), maxWord)
}

// forms gives the stems of a word, each with its language in front.
func (w *Words) forms(raw, written string, langs []language) []string {
	if len(written) > maxStem || len(langs) == 0 {
		return nil
	}
	key := raw
	for _, l := range langs {
		key += " " + l.tag
	}
	w.mu.RLock()
	f, ok := w.cache[key]
	w.mu.RUnlock()
	if ok {
		return f
	}
	cyrillic := strings.ContainsFunc(written, func(r rune) bool { return unicode.Is(unicode.Cyrillic, r) })
	var out []string
	for _, l := range langs {
		if l.cyrillic != cyrillic {
			continue
		}
		// With its accents and without: people leave them out.
		for _, v := range []string{raw, written} {
			env := snowball.NewEnv(v)
			l.stem(env)
			if s := Fold(env.Current()); s != "" && !slices.Contains(out, l.tag+":"+s) {
				out = append(out, l.tag+":"+s)
			}
		}
	}
	w.mu.Lock()
	if len(w.cache) >= maxCache {
		w.cache = map[string][]string{}
	}
	w.cache[key] = out
	w.mu.Unlock()
	return out
}
