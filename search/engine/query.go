package engine

import (
	"slices"
	"strings"
	"unicode"

	"atoom.id/search"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
)

// term is one thing a query asks for: a phrase as written, or words that must all be in the place, the last of them perhaps only begun.
type term struct {
	phrase, begun bool
	words         []search.Word
}

// request is a query that was read: of each list in all one term must hold, all of them in one place; a term of hidden may be nowhere in
// the document.
type request struct {
	all    [][]term
	hidden []term
}

// read reads the words of a query as the port's page says. blank is a text with nothing but white space; ok is false for more words than a
// query may have.
func read(w search.Words, languages []string, text string) (r request, blank, ok bool) {
	count, or, joins := 0, false, false
	for rest := text; ; {
		rest = strings.TrimLeftFunc(rest, unicode.IsSpace)
		if rest == "" {
			break
		}
		minus := rest[0] == '-' && len(rest) > 1 && strings.IndexFunc(rest[1:], unicode.IsSpace) != 0
		if minus {
			rest = rest[1:]
		}
		var t term
		var body string
		if rest[0] == '"' {
			t.phrase = true
			body, rest, _ = strings.Cut(rest[1:], `"`)
		} else {
			end := strings.IndexFunc(rest, unicode.IsSpace)
			if end < 0 {
				end = len(rest)
			}
			body, rest = rest[:end], rest[end:]
			if body == "OR" && !minus {
				or = or || joins
				continue
			}
		}
		if t.words = w.Query(body, languages); len(t.words) == 0 {
			continue
		}
		if count += len(t.words); count > search.MaxQueryWords {
			return r, false, false
		}
		last := t.words[len(t.words)-1]
		t.begun = !t.phrase && last.End < len(body) && body[last.End] == '*' && letters(last.Written) >= search.MinPrefix
		switch {
		case minus:
			r.hidden = append(r.hidden, t)
		case or:
			r.all[len(r.all)-1] = append(r.all[len(r.all)-1], t)
		default:
			r.all = append(r.all, []term{t})
		}
		or, joins = false, !minus
	}
	return r, strings.TrimSpace(text) == "", true
}

func letters(s string) (n int) {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			n++
		}
	}
	return n
}

// place is a part, or one of the pieces it was cut into.
type place struct {
	name     string
	position int64
	words    []search.Word
}

// cut makes the places of a part (docs/search-port.md, "Documents, parts and places").
func cut(w search.Words, p *searchv1alpha1.Part) (out []place) {
	words := w.Text(p.GetText(), p.GetLanguage())
	var written map[string]int
	var forms map[string]bool
	size, begin := 0, 0
	for i, x := range words {
		add := len(x.Written)
		for _, f := range x.Forms {
			if !forms[f] {
				add += len(f)
			}
		}
		if i == begin || i-begin >= search.PlaceWords || written[x.Written] >= search.PlaceRepeats || size+add > search.PlaceBytes {
			if i > begin {
				out = append(out, place{p.GetName(), p.GetPosition(), words[begin:i]})
			}
			begin, size, written, forms = i, 0, map[string]int{}, map[string]bool{}
			add = len(x.Written)
			for _, f := range x.Forms {
				add += len(f)
			}
		}
		size += add
		written[x.Written]++
		for _, f := range x.Forms {
			forms[f] = true
		}
	}
	if begin < len(words) {
		out = append(out, place{p.GetName(), p.GetPosition(), words[begin:]})
	}
	return out
}

// mark gives the spans of a text that a query finds, in their order and never over one another.
func mark(r request, words []search.Word) []*searchv1alpha1.Span {
	found := make([]bool, len(words))  // the word is found
	joined := make([]bool, len(words)) // and belongs to one phrase with the word before it
	written, forms := map[string]bool{}, map[string]bool{}
	var begun []string
	for _, either := range r.all {
		for _, t := range either {
			if t.phrase {
				for i := 0; i+len(t.words) <= len(words); i++ {
					if slices.EqualFunc(t.words, words[i:i+len(t.words)], func(a, b search.Word) bool { return a.Written == b.Written }) {
						for j := range t.words {
							found[i+j], joined[i+j] = true, joined[i+j] || j > 0
						}
					}
				}
				continue
			}
			for i, w := range t.words {
				if t.begun && i == len(t.words)-1 {
					begun = append(begun, w.Written)
					continue
				}
				written[w.Written] = true
				for _, f := range w.Forms {
					forms[f] = true
				}
			}
		}
	}
	var out []*searchv1alpha1.Span
	for i, w := range words {
		if !found[i] && !written[w.Written] && !slices.ContainsFunc(w.Forms, func(f string) bool { return forms[f] }) &&
			!slices.ContainsFunc(begun, func(p string) bool { return strings.HasPrefix(w.Written, p) }) {
			continue
		}
		if joined[i] {
			out[len(out)-1].End = int64(w.End)
			continue
		}
		out = append(out, &searchv1alpha1.Span{Start: int64(w.Start), End: int64(w.End)})
	}
	return out
}

// A word becomes a key before it reaches a database: the letters a-z, the digits and everything outside ASCII stay, and any other sign
// becomes a character of the private use area, so that a key has no sign that FTS5, a tsquery or a tsvector reads. Two words have one key
// only when they are equal. A base form has a mark in front, so that it is never equal to a written word and never begins like one.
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

func (s syntax) text(all [][]term) string {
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

func (s syntax) term(b *strings.Builder, t term) {
	b.WriteByte('(')
	for i, w := range t.words {
		if i > 0 {
			if t.phrase {
				b.WriteString(s.next)
			} else {
				b.WriteString(s.and)
			}
		}
		begun := t.begun && i == len(t.words)-1
		if t.phrase || begun || len(w.Forms) == 0 {
			b.WriteByte(s.quote)
			key(b, w.Written)
			b.WriteByte(s.quote)
			if begun {
				b.WriteString(s.begun)
			}
			continue
		}
		b.WriteByte('(')
		b.WriteByte(s.quote)
		key(b, w.Written)
		b.WriteByte(s.quote)
		for _, f := range w.Forms {
			b.WriteString(s.or)
			b.WriteByte(s.quote)
			formKey(b, f)
			b.WriteByte(s.quote)
		}
		b.WriteByte(')')
	}
	b.WriteByte(')')
}
