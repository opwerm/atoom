package engine

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"atoom.id/search"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/words"
)

// ErrWords is the error of OpenWords: a language that the words library does not know, or word lists that are not the declared ones.
var ErrWords = errors.New("search: the words library does not open")

// Words is a declaration and the words library opened as it says.
type Words struct {
	schema *search.Schema
	words  *words.Words
}

// OpenWords opens the words library for a declaration. lists is the directory of the word lists whose digest the declaration names, and
// empty when it names none.
func OpenWords(schema *search.Schema, lists string) (*Words, error) {
	if schema == nil {
		return nil, errors.New("search: a declaration is needed")
	}
	w, err := words.New(words.Options{Languages: schema.Languages(), Lists: lists, Digest: schema.WordLists()})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrWords, err)
	}
	return &Words{schema: schema, words: w}, nil
}

// parse reads the words of a query. An error is a query that is refused, or words.ErrNoWord.
func (w *Words) parse(text string, languages []string) (words.Expr, error) {
	e, err := w.words.Parse(text, languages...)
	if err != nil {
		return e, err
	}
	n := 0
	for _, g := range append(slices.Clone(e.All), e.Not) {
		for _, t := range g {
			n += len(t.Exact)
		}
	}
	if n > search.MaxQueryWords {
		return e, errTooMany
	}
	return e, nil
}

var errTooMany = errors.New("search: too many words")

// tokens gives the words of a text that is a part of some name.
func (w *Words) tokens(text, hint, part string) []words.Token {
	all := w.words.Tokens(text, hint)
	if w.schema.ExactPart(part) {
		for i := range all {
			all[i].Forms = nil
		}
	}
	return all
}

// place is a part, or one of the pieces it was cut into.
type place struct {
	name     string
	position int64
	words    []words.Token
}

// cut makes the places of a part (docs/search-port.md, "Documents, parts and places"): the cut of the words library.
func (w *Words) cut(p *searchv1alpha1.Part) (out []place) {
	for _, ts := range words.Cut(w.tokens(p.GetText(), p.GetLanguage(), p.GetName())) {
		out = append(out, place{p.GetName(), p.GetPosition(), ts})
	}
	return out
}

// mark finds the words of a query in a text, as the words library marks them.
func mark(e words.Expr, text []words.Token) (out []*searchv1alpha1.Span) {
	for _, s := range words.MarkTokens(e, text) {
		out = append(out, &searchv1alpha1.Span{Start: int64(s.Start), End: int64(s.End)})
	}
	return out
}

// A word becomes a key before it reaches a database: the letters a-z, the digits and everything outside ASCII stay, and any other sign
// becomes a character of the private use area, so that a key has no sign that FTS5, a tsquery or a tsvector reads. Two words have one key
// only when they are equal. A base form has a mark in front, so that it is never equal to an exact word and never begins like one.
const (
	signs   = 0xE000 // plus the sign
	escaped = 0xE0FE // before a private character that the word itself has
	form    = '\uE0FF'
)

func key(b *strings.Builder, word string) {
	for _, r := range word {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r < 0x80:
			b.WriteRune(signs + r)
		case r >= signs && r <= form:
			b.WriteRune(escaped)
			b.WriteRune(r + 0x100)
		default:
			b.WriteRune(r)
		}
	}
}

func formKey(b *strings.Builder, f string) {
	b.WriteRune(form)
	key(b, f)
}

// syntax is how a database writes a query of words. Every word reaches it as a key, in quotes.
type syntax struct {
	and, or, next, begun string
	quote                byte
}

func (s syntax) text(all [][]words.Term) string {
	var b strings.Builder
	for i, either := range all {
		if i > 0 {
			b.WriteString(s.and)
		}
		b.WriteByte('(')
		for j, t := range either {
			if j > 0 {
				b.WriteString(s.or)
			}
			s.term(&b, t)
		}
		b.WriteByte(')')
	}
	return b.String()
}

func (s syntax) term(b *strings.Builder, t words.Term) {
	quoted := func(write func(*strings.Builder, string), w string) {
		b.WriteByte(s.quote)
		write(b, w)
		b.WriteByte(s.quote)
	}
	b.WriteByte('(')
	for i, w := range t.Exact { // more than one: a phrase
		if i > 0 {
			b.WriteString(s.next)
		}
		quoted(key, w)
	}
	if t.Kind == words.Prefix || t.Begun { // the last word written is a beginning
		b.WriteString(s.begun)
	}
	for _, f := range t.Forms {
		b.WriteString(s.or)
		quoted(formKey, f)
	}
	b.WriteByte(')')
}
