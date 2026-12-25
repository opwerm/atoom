package engine

import (
	"slices"
	"strings"

	"atoom.id/search"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/words"
)

// ofNames is the text of a place that holds names: it is beside every text of the document.
const ofNames = -1

// place is what words are matched in: a part, one of the pieces it was cut into, or the names of a document.
type place struct {
	name     string
	position int64
	words    []words.Token
	// part is the number, among the parts of the document, of the first that is in the place; text is the same for a place of a text, and
	// ofNames for one of names.
	part, text int
	// breaks are the words before which another name begins: no phrase runs over them.
	breaks []int
	// beside are the words that the place is found by together with its own, as far as its own do not hold them already.
	beside []words.Token
}

// places makes the places of a document (docs/search-port.md, "Documents, parts and places"), in the order of the parts they begin with,
// each with the words beside it, and says whether a budget left words out.
func (w *Words) places(parts []*searchv1alpha1.Part) (out []place, partly bool) {
	var filling words.Filling
	names := -1 // the place in out that takes another name
	for i, p := range parts {
		ts := w.tokens(p.GetText(), p.GetLanguage(), p.GetName())
		if len(ts) == 0 {
			continue
		}
		exact := w.schema.ExactPart(p.GetName())
		// A name goes into a place whole, so that a phrase inside it is always found.
		if exact && names >= 0 && filling.Add(ts) {
			n := &out[names]
			n.breaks = append(n.breaks, len(n.words))
			n.words = append(n.words, ts...)
			continue
		}
		cuts := words.Cut(ts) // of a name, more than one only when it is longer than a place
		for _, c := range cuts {
			x := place{name: p.GetName(), position: p.GetPosition(), words: c, part: i, text: i}
			if exact {
				x.text, x.words = ofNames, slices.Clip(c)
			}
			out = append(out, x)
		}
		if exact {
			filling.Reset()
			names = -1
			if filling.Add(cuts[len(cuts)-1]) {
				names = len(out) - 1
			}
		}
	}
	return out, w.besides(out)
}

// different gives the words of the places of one text, or of the names, each different one once, in the order in which they first stand.
func different(places []place, text int) (out []words.Token) {
	seen := map[string]bool{}
	for _, p := range places {
		if p.text != text {
			continue
		}
		for _, t := range p.words {
			if k := t.Exact + " " + strings.Join(t.Forms, " "); !seen[k] {
				seen[k] = true
				out = append(out, t)
			}
		}
	}
	return out
}

// besides gives each place the words beside it: those of the other places of names, and then, for a piece of a text, those of its other
// pieces. A word counts when it brings the place a key that it does not have: as written, or a base form. It says whether words were left
// out.
func (w *Words) besides(places []place) (partly bool) {
	if len(places) < 2 {
		return false
	}
	pieces := map[int]int{}
	for _, p := range places {
		pieces[p.text]++
	}
	names := different(places, ofNames)
	texts := map[int][]words.Token{}
	total := 0 // bytes beside all places of the document
	for i := range places {
		p := &places[i]
		var others []words.Token
		if p.text != ofNames && pieces[p.text] > 1 {
			if texts[p.text] == nil {
				texts[p.text] = different(places, p.text)
			}
			others = texts[p.text]
		}
		if len(others) == 0 && (len(names) == 0 || p.text == ofNames && pieces[ofNames] == 1) {
			continue
		}
		exact, forms := map[string]bool{}, map[string]bool{}
		for _, t := range p.words {
			exact[t.Exact] = true
			for _, f := range t.Forms {
				forms[f] = true
			}
		}
		bytes := 0
		add := func(from []words.Token, budget int) {
			n := 0
			for _, t := range from {
				var x words.Token
				size := 0
				if !exact[t.Exact] {
					x.Exact, size = t.Exact, len(t.Exact)+search.WordBytes
				}
				for _, f := range t.Forms {
					if !forms[f] && !slices.Contains(x.Forms, f) {
						x.Forms, size = append(x.Forms, f), size+len(f)+search.WordBytes
					}
				}
				if size == 0 {
					continue
				}
				if n == budget || bytes+size > search.PlaceBytes || total+size > search.BesideBytes {
					partly = true
					return
				}
				n, bytes, total = n+1, bytes+size, total+size
				exact[t.Exact] = true
				for _, f := range x.Forms {
					forms[f] = true
				}
				p.beside = append(p.beside, x)
			}
		}
		add(names, w.schema.BesideNames())
		add(others, w.schema.BesideText())
	}
	return partly
}
