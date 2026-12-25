package words

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// Kind is how a term of a query is looked for.
type Kind int

// The kinds of a term.
const (
	Any    Kind = iota // the word in any form: as written, or one of its keys
	Phrase             // exactly these words, in this order
	Prefix             // a word that begins so, as written
)

// Term is one thing to look for.
type Term struct {
	Kind  Kind
	Exact []string // Any and Prefix: one folded word; Phrase: the folded words in order
	Forms []string // Any: keys, one of which must be among the Forms of a place, unless the word itself is there
	Begun bool     // Phrase of two words or more: the last one is a beginning, as in begin*
}

// Expr is a parsed query.
type Expr struct {
	All [][]Term // of each group, one term must hold
	Not []Term   // none may hold
}

// Parse reads: word, "a phrase", begin*, -word and a OR b. All words must hold; OR binds the two words beside it. A word of several parts,
// such as e-mail, asks for all of them, and after a minus and on either side of OR, where one term is asked for, for the parts in a row. The
// word may be in each of the languages, or in every declared one if none is named. An empty text gives an empty Expr.
func (w *Words) Parse(query string, langs ...string) (Expr, error) {
	set := uint32(1)<<len(w.langs) - 1
	if len(langs) > 0 {
		set = 0
		for _, t := range langs {
			i := slices.IndexFunc(w.langs, func(l language) bool { return l.tag == t })
			if i < 0 {
				return Expr{}, fmt.Errorf("%w: a query may name declared languages only", ErrLanguage)
			}
			set |= 1 << i
		}
	}
	var e Expr
	or := false
	parts := 0 // the groups at the end of e.All that the last word added, which a following OR makes one of
	for q := strings.TrimSpace(query); q != ""; q = strings.TrimSpace(q) {
		not := false
		if len(q) > 1 && q[0] == '-' && !strings.HasPrefix(strings.TrimLeft(q, "-"), " ") {
			not, q = true, q[1:]
		}
		var ts []Term
		if q[0] == '"' {
			var in string
			in, q, _ = strings.Cut(q[1:], `"`)
			t := Term{Kind: Phrase}
			for _, x := range split(in) {
				if f := Fold(x.word); f != "" {
					t.Exact = append(t.Exact, f)
				}
			}
			if t.Exact != nil {
				ts = append(ts, t)
			}
		} else {
			end := strings.IndexAny(q, " \t\r\n\"")
			if end < 0 {
				end = len(q)
			}
			word := q[:end]
			q = q[end:]
			if word == "OR" && len(e.All) > 0 && !not {
				or = true
				continue
			}
			ws := split(word)
			for i, x := range ws {
				f := Fold(x.word)
				switch {
				case f == "":
				case i == len(ws)-1 && strings.HasSuffix(word, "*"):
					if utf8.RuneCountInString(f) < minPrefix {
						return Expr{}, ErrPrefix
					}
					ts = append(ts, Term{Kind: Prefix, Exact: []string{f}})
				default:
					ts = append(ts, Term{Kind: Any, Exact: []string{f}, Forms: w.forms(x.word, set, true)})
				}
			}
		}
		// a word of several parts, such as e-mail: all of them must hold, but where one term is asked for, it is the parts in a row
		if len(ts) > 1 && (not || or) {
			ts = []Term{inARow(ts)}
		}
		if !not && len(ts) > 0 {
			// the same before an OR: the word on its left is known to be one term only now
			if or && parts > 1 {
				at := len(e.All) - parts
				var left []Term
				for _, g := range e.All[at:] {
					left = append(left, g...)
				}
				e.All = append(e.All[:at], []Term{inARow(left)})
			}
			parts = len(ts)
			if or {
				parts = 0
			}
		}
		for _, t := range ts {
			switch {
			case not:
				e.Not = append(e.Not, t)
			case or:
				e.All[len(e.All)-1] = append(e.All[len(e.All)-1], t)
			default:
				e.All = append(e.All, []Term{t})
			}
		}
		or = or && len(ts) == 0
	}
	if len(e.All) == 0 && strings.TrimSpace(query) != "" {
		return Expr{}, ErrNoWord
	}
	return e, nil
}

// inARow makes one phrase of the terms of a word of several parts, each a word or, the last, a beginning.
func inARow(ts []Term) Term {
	t := Term{Kind: Phrase, Begun: ts[len(ts)-1].Kind == Prefix}
	for _, x := range ts {
		t.Exact = append(t.Exact, x.Exact[0])
	}
	return t
}

// Span is a piece of a text in bytes: from Start to the byte before End.
type Span struct{ Start, End int }

// Mark finds the words of a query in a text, in order and never over one another. It does not ask whether the text matches as a whole.
func (w *Words) Mark(e Expr, text, hint string) []Span {
	return MarkTokens(e, w.Tokens(text, hint))
}

// MarkTokens is Mark for a text that is cut into words already, such as one whose Forms a caller has taken away. It asks each word of the
// text once, and not once for every word and base form of the query: a megabyte against 64 words in 23 languages is thousands of millions
// of comparisons that way.
func MarkTokens(e Expr, ts []Token) []Span {
	exact, forms, phrases := map[string]bool{}, map[string]bool{}, map[string][]Term{}
	var begun []string
	for _, g := range e.All {
		for _, t := range g {
			switch t.Kind {
			case Phrase:
				phrases[t.Exact[0]] = append(phrases[t.Exact[0]], t) // by its first word, which is whole
			case Prefix:
				begun = append(begun, t.Exact[0])
			default:
				exact[t.Exact[0]] = true
				for _, f := range t.Forms {
					forms[f] = true
				}
			}
		}
	}
	var out []Span
	inPhrase, end := 0, 0 // the words up to the inPhrase-th are of a phrase; the last span ends at end
	for i, w := range ts {
		for _, p := range phrases[w.Exact] {
			if i+len(p.Exact) > inPhrase && p.at(ts, i) > 0 {
				inPhrase = i + len(p.Exact)
			}
		}
		if i >= inPhrase && !exact[w.Exact] && !slices.ContainsFunc(w.Forms, func(f string) bool { return forms[f] }) &&
			!slices.ContainsFunc(begun, func(p string) bool { return strings.HasPrefix(w.Exact, p) }) {
			continue
		}
		if w.Start >= end { // two words of one sign, such as the 1 and the 2 of a half, are marked once
			out, end = append(out, Span{w.Start, w.End}), w.End
		}
	}
	return out
}

// at gives how many tokens from i on the term takes, or 0.
func (t Term) at(ts []Token, i int) int {
	switch t.Kind {
	case Phrase:
		if len(ts)-i < len(t.Exact) {
			return 0
		}
		for j, x := range t.Exact {
			if w := ts[i+j].Exact; w != x && (!t.Begun || j < len(t.Exact)-1 || !strings.HasPrefix(w, x)) {
				return 0
			}
		}
		return len(t.Exact)
	case Prefix:
		if strings.HasPrefix(ts[i].Exact, t.Exact[0]) {
			return 1
		}
	default:
		if ts[i].Exact == t.Exact[0] || slices.ContainsFunc(t.Forms, func(f string) bool { return slices.Contains(ts[i].Forms, f) }) {
			return 1
		}
	}
	return 0
}
