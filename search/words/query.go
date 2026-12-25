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
}

// Expr is a parsed query.
type Expr struct {
	All [][]Term // of each group, one term must hold
	Not []Term   // none may hold
}

// Parse reads: word, "a phrase", begin*, -word and a OR b. All words must hold; OR binds the two words beside it. The word may be in
// each of the languages, or in every declared one if none is named. An empty text gives an empty Expr.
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
					ts = append(ts, Term{Any, []string{f}, w.forms(x.word, set, true)})
				}
			}
		}
		// a word of several parts, such as e-mail: all of them must hold, but where one term is asked for, it is the parts in a row
		if len(ts) > 1 && (not || or) {
			t := Term{Kind: Phrase}
			for _, x := range ts {
				t.Exact = append(t.Exact, x.Exact[0])
			}
			ts = []Term{t}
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

// Span is a piece of a text in bytes: from Start to the byte before End.
type Span struct{ Start, End int }

// Mark finds the words of a query in a text, in order and never over one another. It does not ask whether the text matches as a whole.
func (w *Words) Mark(e Expr, text, hint string) []Span {
	ts := w.Tokens(text, hint)
	hit := make([]bool, len(ts))
	for _, g := range e.All {
		for _, t := range g {
			for i := range ts {
				if n := t.at(ts, i); n > 0 {
					for j := range n {
						hit[i+j] = true
					}
				}
			}
		}
	}
	var out []Span
	for i, t := range ts {
		if hit[i] && (len(out) == 0 || out[len(out)-1].End <= t.Start) {
			out = append(out, Span{t.Start, t.End})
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
			if ts[i+j].Exact != x {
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
