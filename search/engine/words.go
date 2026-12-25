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
	// besideBytes is search.BesideBytes; a test makes it small.
	besideBytes int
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
	return &Words{schema: schema, words: w, besideBytes: search.BesideBytes}, nil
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

// mark finds the words of a query in a text, as the words library marks them.
func mark(e words.Expr, text []words.Token) (out []*searchv1alpha1.Span) {
	for _, s := range words.MarkTokens(e, text) {
		out = append(out, &searchv1alpha1.Span{Start: int64(s.Start), End: int64(s.End)})
	}
	return out
}

// A word becomes a key before it reaches a database: the letters a-z, the digits and everything outside ASCII stay, and any other sign
// becomes a character of the private use area, so that a key has no sign that FTS5, a tsquery or a tsvector reads. Two words have one key
// only when they are equal. A base form has a mark in front, so that it is never equal to an exact word and never begins like one. A key
// of a word beside a place has another mark before all that: so the index of the words tells a place's own words from those beside it, and
// a question about own words reads nothing of the others.
const (
	signs   = 0xE000   // plus the sign
	brk     = '\uE0FC' // a word that no query asks for, between two names of one place
	beside  = '\uE0FD'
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

// splitGroups is the most groups that are asked case by case: the question grows with their square.
const splitGroups = 4

// question is what the index of the words is asked for the groups of a query. One group is asked of a place's own words. Of several, each
// must hold among the own words and those beside them, and at least one among the own: a phrase is asked beside as its words, and what
// stands where is checked for each place that answers (see phrases).
//
// A few groups are asked case by case, by the first group that is among the own words: it, and the groups before it beside the place,
// and those after it anywhere. So "a b" is a(b|b') | b a', where the prime marks a word beside: the lists of the words beside are short
// where the words are words of texts, and the rest is what a place without them would be asked. A question of many groups names each
// twice instead: all of them anywhere, and one of them among the own.
func (s syntax) question(all [][]words.Term) string {
	var b strings.Builder
	switch {
	case len(all) == 1:
		s.group(&b, all[0], own)
	case len(all) <= splitGroups:
		for i := range all {
			if i > 0 {
				b.WriteString(s.or)
			}
			b.WriteByte('(')
			s.group(&b, all[i], own)
			for j, g := range all {
				if j == i {
					continue
				}
				b.WriteString(s.and)
				// A group before this one is not among the own words. A phrase can still have some of its words there.
				if several, _ := phrases(g); j < i && len(several) == 0 {
					s.group(&b, g, besideOnly)
				} else {
					s.group(&b, g, ownOrBeside)
				}
			}
			b.WriteByte(')')
		}
	default:
		for _, g := range all {
			s.group(&b, g, ownOrBeside)
			b.WriteString(s.and)
		}
		b.WriteByte('(')
		for i, g := range all {
			if i > 0 {
				b.WriteString(s.or)
			}
			s.group(&b, g, own)
		}
		b.WriteByte(')')
	}
	return b.String()
}

// among says which words of a place a group is asked of.
type among int

const (
	own among = iota
	besideOnly
	ownOrBeside
)

// text is the question of the terms of one group, among own words.
func (s syntax) text(group []words.Term) string {
	var b strings.Builder
	s.group(&b, group, own)
	return b.String()
}

// anywhere is the question of the terms of one group among own words and those beside them.
func (s syntax) anywhere(group []words.Term) string {
	var b strings.Builder
	s.group(&b, group, ownOrBeside)
	return b.String()
}

func (s syntax) group(b *strings.Builder, either []words.Term, where among) {
	b.WriteByte('(')
	for i, t := range either {
		if i > 0 {
			b.WriteString(s.or)
		}
		if where == own {
			s.term(b, t)
		} else {
			s.beside(b, t, where)
		}
	}
	b.WriteByte(')')
}

func (s syntax) quoted(b *strings.Builder, write func(*strings.Builder, string), w string) {
	b.WriteByte(s.quote)
	write(b, w)
	b.WriteByte(s.quote)
}

func (s syntax) term(b *strings.Builder, t words.Term) {
	b.WriteByte('(')
	for i, w := range t.Exact { // more than one: a phrase
		if i > 0 {
			b.WriteString(s.next)
		}
		s.quoted(b, key, w)
	}
	if t.Kind == words.Prefix || t.Begun { // the last word written is a beginning
		b.WriteString(s.begun)
	}
	for _, f := range t.Forms {
		b.WriteString(s.or)
		s.quoted(b, formKey, f)
	}
	b.WriteByte(')')
}

// beside writes a term as it holds among the words beside a place, or among those and its own: of a phrase, every word of it.
func (s syntax) beside(b *strings.Builder, t words.Term, where among) {
	exact := []func(*strings.Builder, string){besideKey}
	forms := []func(*strings.Builder, string){besideFormKey}
	if where == ownOrBeside {
		exact = []func(*strings.Builder, string){key, besideKey}
		forms = []func(*strings.Builder, string){formKey, besideFormKey}
	}
	b.WriteByte('(')
	for i, w := range t.Exact {
		if i > 0 {
			b.WriteString(s.and)
		}
		begun := (t.Kind == words.Prefix || t.Begun) && i == len(t.Exact)-1
		b.WriteByte('(')
		for j, write := range exact {
			if j > 0 {
				b.WriteString(s.or)
			}
			s.quoted(b, write, w)
			if begun {
				b.WriteString(s.begun)
			}
		}
		b.WriteByte(')')
	}
	for _, f := range t.Forms {
		for _, write := range forms {
			b.WriteString(s.or)
			s.quoted(b, write, f)
		}
	}
	b.WriteByte(')')
}

func besideKey(b *strings.Builder, word string) {
	b.WriteRune(beside)
	key(b, word)
}

func besideFormKey(b *strings.Builder, f string) {
	b.WriteRune(beside)
	formKey(b, f)
}

// phrases splits a group into the terms that are phrases of several words and the others.
func phrases(group []words.Term) (several, others []words.Term) {
	for _, t := range group {
		if len(t.Exact) > 1 {
			several = append(several, t)
		} else {
			others = append(others, t)
		}
	}
	return several, others
}
