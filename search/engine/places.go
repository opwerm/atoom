package engine

import (
	"context"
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
	// beside are what the place is found by together with its own words, as far as those do not hold it already.
	beside besideKeys
}

// besideKeys are keys of words of other places, as written and base forms, and the number of the words that brought one. The strings are
// those of the words themselves: a document of many places holds each of them once, whatever the number of places it is beside.
type besideKeys struct {
	written, forms []string
	words          int
}

// look is after how many parts or places the context is asked whether to go on.
const look = 256

// places makes the places of a document (docs/search-port.md, "Documents, parts and places"), in the order of the parts they begin with,
// each with the words beside it, and says whether a budget left words out. It refuses a document of too many places as soon as it sees one.
func (w *Words) places(ctx context.Context, parts []*searchv1alpha1.Part) (out []place, partly bool, err error) {
	var filling words.Filling
	names := -1 // the place in out that takes another name
	for i, p := range parts {
		if len(out) > search.MaxPlaces {
			break
		}
		if i%look == 0 && ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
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
	if len(out) > search.MaxPlaces {
		return nil, false, search.Refuse("changes.put.parts")
	}
	partly, err = w.besides(ctx, out)
	return out, partly, err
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
func (w *Words) besides(ctx context.Context, places []place) (partly bool, err error) {
	if len(places) < 2 {
		return false, nil
	}
	ofNamesPlaces := 0
	for _, p := range places {
		if p.text == ofNames {
			ofNamesPlaces++
		}
	}
	names := different(places, ofNames)
	// The places of one text stand one after another: its words are gathered when the first of them is reached, from them alone.
	var text []words.Token
	end := 0             // the place after those of the text
	total := 0           // bytes beside all places of the document
	var found besideKeys // of the place at hand, taken over and over
	exact, forms := map[string]bool{}, map[string]bool{}
	for i := range places {
		if i%look == 0 && ctx.Err() != nil {
			return false, ctx.Err()
		}
		p := &places[i]
		if p.text != ofNames && i >= end {
			text = nil
			end = i + 1
			for end < len(places) && places[end].text == p.text {
				end++
			}
			if end > i+1 {
				text = different(places[i:end], p.text)
			}
		}
		others := text
		if p.text == ofNames {
			others = nil
		}
		if len(others) == 0 && (len(names) == 0 || p.text == ofNames && ofNamesPlaces == 1) {
			continue
		}
		clear(exact)
		clear(forms)
		found.written, found.forms, found.words = found.written[:0], found.forms[:0], 0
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
				written, size, before := !exact[t.Exact], 0, len(found.forms)
				if written {
					size = len(t.Exact) + search.WordBytes
				}
				for _, f := range t.Forms {
					if !forms[f] && !slices.Contains(found.forms[before:], f) {
						found.forms, size = append(found.forms, f), size+len(f)+search.WordBytes
					}
				}
				if size == 0 {
					continue
				}
				if n == budget || bytes+size > search.PlaceBytes || total+size > w.besideBytes {
					found.forms = found.forms[:before]
					partly = true
					return
				}
				n, bytes, total = n+1, bytes+size, total+size
				found.words++
				if written {
					found.written = append(found.written, t.Exact)
					exact[t.Exact] = true
				}
				for _, f := range found.forms[before:] {
					forms[f] = true
				}
			}
		}
		add(names, w.schema.BesideNames())
		add(others, w.schema.BesideText())
		p.beside = besideKeys{slices.Clone(found.written), slices.Clone(found.forms), found.words}
	}
	return partly, nil
}
