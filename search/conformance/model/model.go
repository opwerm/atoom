// Package model is the search port in plain memory: what its page says, written as directly as it can be, with no database and no index. The
// kit holds a driver's answers to the ones it gives. It shares the checks of a request with the drivers (package search) and the words library with
// the drivers, and nothing of how words are looked for.
//
// It reads every document for every query, so it is for tests.
package model

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/common/codec"
	"atoom.id/search"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/gen/atoom/search/v1alpha1/searchv1alpha1connect"
	"atoom.id/search/words"
)

type scope struct {
	revision uint64
	state    []byte
	docs     map[string]*document
}

type document struct {
	scope, id, tenant string
	time              int64
	fields            map[string]*searchv1alpha1.FieldValue
	places            []place
	partly            bool // a place lost words that would have been beside it
}

// names is the text of a place of names.
const names = -1

type place struct {
	at *searchv1alpha1.Place
	// text is the number of the part that the place is of, or names.
	text int
	// runs are the words of the place: of a text, one run; of names, one for each name. A phrase stands inside a run.
	runs [][]words.Token
	// beside are the words that are kept beside the place: its own words find them as written, or their base forms.
	beside keys
}

// keys are words as a query finds them: as written, and by their base forms.
type keys struct{ exact, forms map[string]bool }

func newKeys() keys { return keys{map[string]bool{}, map[string]bool{}} }

func (k keys) add(all ...words.Token) {
	for _, w := range all {
		if w.Exact != "" {
			k.exact[w.Exact] = true
		}
		for _, f := range w.Forms {
			k.forms[f] = true
		}
	}
}

func (p place) words() []words.Token { return slices.Concat(p.runs...) }

// Model implements both services of the port.
type Model struct {
	schema *search.Schema
	words  *words.Words
	mu     sync.RWMutex
	scopes map[string]*scope
}

var (
	_ searchv1alpha1connect.SearchWriteServiceHandler = (*Model)(nil)
	_ searchv1alpha1connect.SearchReadServiceHandler  = (*Model)(nil)
)

// New returns an empty model. lists is the directory of the word lists that the declaration names, empty when it names none.
func New(schema *search.Schema, lists string) (*Model, error) {
	w, err := words.New(words.Options{Languages: schema.Languages(), Lists: lists, Digest: schema.WordLists()})
	if err != nil {
		return nil, err
	}
	return &Model{schema: schema, words: w, scopes: map[string]*scope{}}, nil
}

// WriteHandler is the write side, to mount.
func (m *Model) WriteHandler(o ...connect.HandlerOption) (string, http.Handler) {
	return searchv1alpha1connect.NewSearchWriteServiceHandler(m, codec.HandlerOptions(o...)...)
}

// ReadHandler is the read side, to mount.
func (m *Model) ReadHandler(o ...connect.HandlerOption) (string, http.Handler) {
	return searchv1alpha1connect.NewSearchReadServiceHandler(m, codec.HandlerOptions(o...)...)
}

func (m *Model) build() []byte {
	d := sha256.Sum256([]byte("model\n" + m.words.Build() + "\n" + m.schema.Canonical()))
	return d[:]
}

// Capabilities implements the port.
func (m *Model) Capabilities(context.Context, *connect.Request[searchv1alpha1.CapabilitiesRequest]) (*connect.Response[searchv1alpha1.CapabilitiesResponse], error) {
	return connect.NewResponse(&searchv1alpha1.CapabilitiesResponse{Engine: "memory", Build: m.build(), Erase: true, Languages: m.schema.Languages(),
		DocumentBesideBytes: search.BesideBytes, RequestBytes: search.RequestBytes,
		RankedDocuments: search.MaxRanked}), nil
}

// GetCursor implements the port.
func (m *Model) GetCursor(_ context.Context, r *connect.Request[searchv1alpha1.GetCursorRequest]) (*connect.Response[searchv1alpha1.GetCursorResponse], error) {
	if err := search.CheckScope(r.Msg.GetScope()); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	c := &searchv1alpha1.Cursor{}
	if s := m.scopes[r.Msg.GetScope()]; s != nil {
		c.Revision, c.State = s.revision, slices.Clone(s.state)
	}
	return connect.NewResponse(&searchv1alpha1.GetCursorResponse{Cursor: c}), nil
}

// Erase implements the port: nothing is left of what was removed.
func (m *Model) Erase(context.Context, *connect.Request[searchv1alpha1.EraseRequest]) (*connect.Response[searchv1alpha1.EraseResponse], error) {
	return connect.NewResponse(&searchv1alpha1.EraseResponse{}), nil
}

// Apply implements the port.
func (m *Model) Apply(_ context.Context, r *connect.Request[searchv1alpha1.ApplyRequest]) (*connect.Response[searchv1alpha1.ApplyResponse], error) {
	if err := m.schema.CheckApply(r.Msg); err != nil {
		return nil, err
	}
	name := r.Msg.GetScope()
	m.mu.Lock()
	defer m.mu.Unlock()
	next := &scope{docs: map[string]*document{}}
	if s := m.scopes[name]; s != nil {
		next.revision = s.revision
		for id, d := range s.docs {
			next.docs[id] = d
		}
	}
	var puts []*document
	for _, c := range r.Msg.GetChanges() {
		if p := c.GetPut(); p != nil {
			d := &document{scope: name, id: p.GetId(), tenant: p.GetTenant(), time: p.GetTimeMs(), fields: map[string]*searchv1alpha1.FieldValue{}}
			setFields(d.fields, p.GetFields())
			d.places = m.places(p.GetParts())
			if len(d.places) <= search.MaxPlaces { // a document of more is refused below, if it is written at all
				d.partly = m.beside(d.places)
			}
			puts = append(puts, d)
		}
	}
	if r.Msg.GetExpectRevision() != next.revision {
		return nil, search.Moved()
	}
	out := &searchv1alpha1.ApplyResponse{Revision: next.revision + 1}
	for _, c := range r.Msg.GetChanges() {
		switch k := c.GetKind().(type) {
		case *searchv1alpha1.Change_Put:
			next.docs[k.Put.GetId()], puts = puts[0], puts[1:]
		case *searchv1alpha1.Change_RemoveId:
			delete(next.docs, k.RemoveId)
		case *searchv1alpha1.Change_Set:
			old := next.docs[k.Set.GetId()]
			if old == nil {
				if !slices.Contains(out.AbsentIds, k.Set.GetId()) {
					out.AbsentIds = append(out.AbsentIds, k.Set.GetId())
				}
				continue
			}
			d := *old
			d.fields = map[string]*searchv1alpha1.FieldValue{}
			for n, v := range old.fields {
				d.fields[n] = v
			}
			setFields(d.fields, k.Set.GetFields())
			next.docs[d.id] = &d
		}
	}
	put := map[string]bool{}
	for _, c := range r.Msg.GetChanges() {
		if p := c.GetPut(); p != nil {
			put[p.GetId()] = true
		}
		if id := c.GetRemoveId(); id != "" {
			put[id] = false
		}
	}
	// What is written is what is left of each document at the end of the request: a put that a later put or a removal supersedes is not
	// looked at. The documents are written in the order in which the request names them first, after the revision is checked, and the first
	// fault ends the request: a document of too many places, or more words than a request of several documents writes. next is a copy, so
	// that a refusal leaves the scope as it was.
	written := written(r.Msg.GetChanges())
	documents := len(written) // every document that is put, or that fields are set on
	named, total := map[string]bool{}, 0
	for _, c := range r.Msg.GetChanges() {
		id := cmp.Or(c.GetPut().GetId(), c.GetSet().GetId(), c.GetRemoveId())
		if !named[id] && (put[id] || written[id] != nil) {
			if put[id] {
				d := next.docs[id]
				if len(d.places) > search.MaxPlaces {
					return nil, search.Refuse("changes.put.parts")
				}
				total += wordBytes(d.places)
				if d.partly {
					out.PartlySearchableIds = append(out.PartlySearchableIds, id)
				}
			}
			if total += valueBytes(written[id]); documents > 1 && total > search.RequestBytes {
				return nil, search.Refuse("changes")
			}
		}
		named[id] = true
	}
	next.revision, next.state = out.Revision, slices.Clone(r.Msg.GetNextState())
	m.scopes[name] = next
	return connect.NewResponse(out), nil
}

func setFields(to, from map[string]*searchv1alpha1.FieldValue) {
	for n, v := range from {
		if len(v.GetValues())+len(v.GetElements()) == 0 {
			delete(to, n)
		} else {
			to[n] = proto.CloneOf(v)
		}
	}
}

// text gives the words of a part of some name: without other forms when the part is declared exact.
func (m *Model) text(text, hint, part string) (out []words.Token) {
	for _, w := range m.words.Tokens(text, hint) {
		if m.schema.ExactPart(part) {
			w.Forms = nil
		}
		out = append(out, w)
	}
	return out
}

// places makes the places of a document: each part that is a text is one, or several where it is cut; the names are one, which each name
// goes into whole, and another when it is full. They are in the order of the parts that they begin with.
func (m *Model) places(parts []*searchv1alpha1.Part) (out []place) {
	open := -1 // the place of names that takes another one
	for i, p := range parts {
		at := &searchv1alpha1.Place{Name: p.GetName(), Position: p.GetPosition()}
		all := m.text(p.GetText(), p.GetLanguage(), p.GetName())
		if len(all) == 0 {
			continue
		}
		if !m.schema.ExactPart(p.GetName()) {
			for _, c := range cut(all) {
				out = append(out, place{at: at, text: i, runs: [][]words.Token{c}})
			}
			continue
		}
		if open >= 0 && len(cut(append(out[open].words(), all...))) == 1 {
			out[open].runs = append(out[open].runs, all)
			continue
		}
		for _, c := range cut(all) {
			out = append(out, place{at: at, text: names, runs: [][]words.Token{c}})
		}
		open = len(out) - 1
	}
	return out
}

// cut splits words at the contract's three edges.
func cut(all []words.Token) (out [][]words.Token) {
	begin, bytes, seen := 0, 0, map[string]int{}
	for i, w := range all {
		size := func() int {
			n := len(w.Exact) + search.WordBytes
			for _, f := range w.Forms {
				if seen["form "+f] == 0 {
					n += len(f) + search.WordBytes
				}
			}
			return n
		}
		if i-begin == words.MaxWords || seen["word "+w.Exact] == words.MaxRepeat || i > begin && bytes+size() > search.PlaceBytes {
			out = append(out, all[begin:i:i])
			begin, bytes, seen = i, 0, map[string]int{}
		}
		bytes += size()
		seen["word "+w.Exact]++
		for _, f := range w.Forms {
			seen["form "+f]++
		}
	}
	if begin < len(all) {
		out = append(out, slices.Clip(all[begin:]))
	}
	return out
}

// beside keeps words beside each place, and says whether a budget left one out. Beside a place are the words of the other places of
// names, and then, for a text, of its other places; a word counts when it brings the place something that it does not have.
func (m *Model) beside(places []place) (left bool) {
	total := 0
	for i := range places {
		p := &places[i]
		p.beside = newKeys()
		have := newKeys()
		have.add(p.words()...)
		bytes := 0
		take := func(text, budget int) {
			n := 0
			for _, q := range places {
				if q.text != text {
					continue
				}
				for _, w := range q.words() {
					var brings words.Token
					size := 0
					if !have.exact[w.Exact] {
						brings.Exact, size = w.Exact, len(w.Exact)+search.WordBytes
					}
					for _, f := range w.Forms {
						if !have.forms[f] && !slices.Contains(brings.Forms, f) {
							brings.Forms, size = append(brings.Forms, f), size+len(f)+search.WordBytes
						}
					}
					if size == 0 {
						continue
					}
					if n == budget || bytes+size > search.PlaceBytes || total+size > search.BesideBytes {
						left = true
						return
					}
					n, bytes, total = n+1, bytes+size, total+size
					have.add(brings)
					p.beside.add(brings)
				}
			}
		}
		take(names, m.schema.BesideNames())
		if p.text != names {
			take(p.text, m.schema.BesideText())
		}
	}
	return left
}

// written gives the fields whose values a request writes, for each document: those of its last put with the sets after it, or else
// those of the sets before any removal. A removal, or a later put, leaves nothing of what was before it.
func written(changes []*searchv1alpha1.Change) map[string]map[string]*searchv1alpha1.FieldValue {
	out, gone := map[string]map[string]*searchv1alpha1.FieldValue{}, map[string]bool{}
	add := func(id string, fields []string, from map[string]*searchv1alpha1.FieldValue) {
		if out[id] == nil {
			out[id] = map[string]*searchv1alpha1.FieldValue{}
		}
		for _, n := range fields {
			out[id][n] = from[n]
		}
	}
	for _, c := range changes {
		switch k := c.GetKind().(type) {
		case *searchv1alpha1.Change_Put:
			delete(out, k.Put.GetId())
			gone[k.Put.GetId()] = false
			add(k.Put.GetId(), slices.Collect(maps.Keys(k.Put.GetFields())), k.Put.GetFields())
		case *searchv1alpha1.Change_RemoveId:
			delete(out, k.RemoveId)
			gone[k.RemoveId] = true
		case *searchv1alpha1.Change_Set:
			if !gone[k.Set.GetId()] {
				add(k.Set.GetId(), slices.Collect(maps.Keys(k.Set.GetFields())), k.Set.GetFields())
			}
		}
	}
	return out
}

// valueBytes is what the values of fields count against the bound of a request.
func valueBytes(fields map[string]*searchv1alpha1.FieldValue) (n int) {
	var values []*searchv1alpha1.Value
	for _, f := range fields {
		values = append(values, f.GetValues()...)
		for _, e := range f.GetElements() {
			values = slices.AppendSeq(values, maps.Values(e.GetMembers()))
		}
	}
	for _, v := range values {
		n += search.ValueCount + len(v.GetText())
	}
	return n
}

// wordBytes is what places count against the bound of a request: search.PlaceCount for each, their own words as written, the different
// base forms of those, once for a place, and the words beside them.
func wordBytes(places []place) (n int) {
	for _, p := range places {
		n += search.PlaceCount
		own := newKeys()
		for _, w := range p.words() {
			n += len(w.Exact) + search.WordBytes
			own.add(words.Token{Forms: w.Forms})
		}
		for f := range own.forms {
			n += len(f) + search.WordBytes
		}
		for _, set := range []map[string]bool{p.beside.exact, p.beside.forms} {
			for k := range set {
				n += len(k) + search.WordBytes
			}
		}
	}
	return n
}

// read gives what a query asks for. An error is a query that is refused, or words.ErrNoWord.
func (m *Model) read(text string, languages []string) (words.Expr, error) {
	e, err := m.words.Parse(text, languages...)
	n := 0
	for _, t := range append(slices.Concat(e.All...), e.Not...) {
		n += len(t.Exact)
	}
	if n > search.MaxQueryWords {
		return e, errors.New("too many words")
	}
	return e, err
}

// at gives how many words of a text from the i-th on a term takes, or 0.
func at(t words.Term, text []words.Token, i int) int {
	switch t.Kind {
	case words.Phrase:
		for j, w := range t.Exact {
			if i+j >= len(text) {
				return 0
			}
			if got := text[i+j].Exact; got != w && (!t.Begun || j != len(t.Exact)-1 || !strings.HasPrefix(got, w)) {
				return 0
			}
		}
		return len(t.Exact)
	case words.Prefix:
		if !strings.HasPrefix(text[i].Exact, t.Exact[0]) {
			return 0
		}
	default:
		if text[i].Exact != t.Exact[0] && !slices.ContainsFunc(t.Forms, func(f string) bool { return slices.Contains(text[i].Forms, f) }) {
			return 0
		}
	}
	return 1
}

// in says whether a term holds in the own words of one place.
func in(t words.Term, p place) bool {
	for _, run := range p.runs {
		for i := range run {
			if at(t, run, i) > 0 {
				return true
			}
		}
	}
	return false
}

// there says whether every word of a term is among the own words of a place or those beside it: in any order, and anywhere.
func there(t words.Term, p place) bool {
	if len(t.Exact) == 1 && in(t, p) {
		return true
	}
	all := p.words()
	for i, w := range t.Exact {
		begun := (t.Kind == words.Prefix || t.Begun) && i == len(t.Exact)-1
		is := func(x string) bool { return x == w || begun && strings.HasPrefix(x, w) }
		found := slices.ContainsFunc(all, func(x words.Token) bool { return is(x.Exact) })
		for x := range p.beside.exact {
			found = found || is(x)
		}
		if !found {
			// a base form of a single word
			return len(t.Exact) == 1 && slices.ContainsFunc(t.Forms, func(f string) bool { return p.beside.forms[f] })
		}
	}
	return true
}

// near says whether a group of a query holds for one place beside its own words. A word may be in it or beside it. Of a phrase of several
// words that is so too, and it must also stand in one place: the place itself, one of the names, or one of the same text.
func near(d *document, p place, group []words.Term) bool {
	single := func(t words.Term) bool { return len(t.Exact) == 1 && there(t, p) }
	phrase := func(t words.Term) bool { return len(t.Exact) > 1 }
	if slices.ContainsFunc(group, single) {
		return true
	}
	return slices.ContainsFunc(group, func(t words.Term) bool { return phrase(t) && there(t, p) }) &&
		slices.ContainsFunc(group, func(t words.Term) bool {
			return phrase(t) && slices.ContainsFunc(d.places, func(q place) bool { return (q.text == names || q.text == p.text) && in(t, q) })
		})
}

// matches gives the places of a document that answer a query: every group holds for the place, with its own words or those beside it, and
// at least one with its own. A query of one group asks the own words alone.
func matches(d *document, e words.Expr) (first *searchv1alpha1.Place, n int64, ok bool) {
	for _, p := range d.places {
		if slices.ContainsFunc(e.Not, func(t words.Term) bool { return in(t, p) }) {
			return nil, 0, false
		}
		own := func(group []words.Term) bool {
			return slices.ContainsFunc(group, func(t words.Term) bool { return in(t, p) })
		}
		all := !slices.ContainsFunc(e.All, func(group []words.Term) bool { return !own(group) && (len(e.All) == 1 || !near(d, p, group)) })
		if all && slices.ContainsFunc(e.All, own) {
			if n++; n == 1 {
				first = p.at
			}
		}
	}
	return first, n, n > 0
}

func inRange(v *searchv1alpha1.Value, r *searchv1alpha1.Range) bool {
	return (r.GetAtLeast() == nil || v.GetInt() >= r.GetAtLeast().GetInt()) && (r.GetBelow() == nil || v.GetInt() < r.GetBelow().GetInt())
}

func inSet(v *searchv1alpha1.Value, s *searchv1alpha1.ValueSet) bool {
	return slices.ContainsFunc(s.GetValues(), func(x *searchv1alpha1.Value) bool { return proto.Equal(x, v) })
}

func passes(d *document, f *searchv1alpha1.Filter) bool {
	v := d.fields[f.GetField()]
	found := false
	switch k := f.GetCondition().(type) {
	case *searchv1alpha1.Filter_AnyOf:
		found = slices.ContainsFunc(v.GetValues(), func(x *searchv1alpha1.Value) bool { return inSet(x, k.AnyOf) })
	case *searchv1alpha1.Filter_Range:
		found = slices.ContainsFunc(v.GetValues(), func(x *searchv1alpha1.Value) bool { return inRange(x, k.Range) })
	case *searchv1alpha1.Filter_Element:
		found = slices.ContainsFunc(v.GetElements(), func(e *searchv1alpha1.Element) bool {
			for _, c := range k.Element.GetMembers() {
				x := e.GetMembers()[c.GetMember()]
				if x == nil || c.GetAnyOf() != nil && !inSet(x, c.GetAnyOf()) || c.GetRange() != nil && !inRange(x, c.GetRange()) {
					return false
				}
			}
			return true
		})
	}
	return found != f.GetNone()
}

type hit struct {
	d      *document
	first  *searchv1alpha1.Place
	places int64
}

// find gives every document that matches, in the order of the answers.
func (m *Model) find(q *searchv1alpha1.Query) ([]hit, error) {
	e, err := m.read(q.GetText(), q.GetLanguages())
	if err != nil {
		return nil, search.Refuse("query.text")
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []hit
	for name, s := range m.scopes {
		if !slices.Contains(q.GetScopes(), name) {
			continue
		}
		for _, d := range s.docs {
			if q.GetTenants()[0] != search.AnyTenant && !slices.Contains(q.GetTenants(), d.tenant) {
				continue
			}
			if q.GetTimeMs() != nil && !inRange(&searchv1alpha1.Value{Kind: &searchv1alpha1.Value_Int{Int: d.time}}, q.GetTimeMs()) {
				continue
			}
			if slices.ContainsFunc(q.GetFilters(), func(f *searchv1alpha1.Filter) bool { return !passes(d, f) }) {
				continue
			}
			h := hit{d: d}
			if len(e.All) > 0 {
				var ok bool
				if h.first, h.places, ok = matches(d, e); !ok {
					continue
				}
			}
			out = append(out, h)
		}
	}
	slices.SortFunc(out, func(a, b hit) int { return b.d.compare(a.d.time, a.d.scope, a.d.id) })
	return out, nil
}

func (d *document) compare(time int64, scope, id string) int {
	return cmp.Or(cmp.Compare(d.time, time), cmp.Compare(d.scope, scope), cmp.Compare(d.id, id))
}

type pageToken struct {
	Query []byte
	Time  int64
	Scope string
	ID    string
}

// Search implements the port.
func (m *Model) Search(_ context.Context, r *connect.Request[searchv1alpha1.SearchRequest]) (*connect.Response[searchv1alpha1.SearchResponse], error) {
	if err := m.schema.CheckSearch(r.Msg); err != nil {
		return nil, err
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(r.Msg.GetQuery())
	if err != nil {
		return nil, search.Refuse("query")
	}
	e, err := m.read(r.Msg.GetQuery().GetText(), r.Msg.GetQuery().GetLanguages())
	if err != nil {
		return nil, search.Refuse("query.text")
	}
	ranked := r.Msg.GetOrder() == searchv1alpha1.Order_ORDER_BEST_MATCH && len(e.All) > 0
	if ranked {
		b = append(b, "best match"...)
	}
	digest := sha256.Sum256(append(m.build(), b...))
	all, err := m.find(r.Msg.GetQuery())
	if err != nil {
		return nil, err
	}
	var t pageToken
	if len(r.Msg.GetPageToken()) > 0 {
		if json.Unmarshal(r.Msg.GetPageToken(), &t) != nil || !slices.Equal(t.Query, digest[:]) {
			return nil, search.Refuse("page_token")
		}
		if !ranked {
			all = slices.DeleteFunc(all, func(h hit) bool { return h.d.compare(t.Time, t.Scope, t.ID) >= 0 })
		}
	}
	cut := false
	if ranked {
		if len(all) > search.MaxRanked {
			all, cut = all[:search.MaxRanked], true
		}
		best(all, slices.Concat(e.All...))
		all = all[min(int(t.Time), len(all)):]
	}
	size := int(r.Msg.GetPageSize())
	if size == 0 {
		size = 50
	}
	size = min(size, 200)
	out := &searchv1alpha1.SearchResponse{RankingCut: cut}
	for i, h := range all {
		if i == size {
			last := all[i-1].d
			next := pageToken{digest[:], last.time, last.scope, last.id}
			if ranked {
				next = pageToken{Query: digest[:], Time: t.Time + int64(size)}
			}
			if out.NextPageToken, err = json.Marshal(next); err != nil {
				return nil, connect.NewError(connect.CodeInternal, err)
			}
			break
		}
		out.Hits = append(out.Hits, &searchv1alpha1.Hit{Scope: h.d.scope, Id: h.d.id, Tenant: h.d.tenant, TimeMs: h.d.time, First: h.first, Places: h.places, PartlySearchable: h.d.partly})
	}
	return connect.NewResponse(out), nil
}

// best sorts documents that match, newest first, by how well they match (the port's page, "The order"): BM25 with k1 = 1.2 and b = 0.75,
// where a thing of the query counts the places that hold it in their own words, and the length of a document is the words, and the gaps
// between names, of the places that hold any thing. Equal scores keep their order.
func best(all []hit, things []words.Term) {
	held := make([][]int, len(all))
	long := make([]int, len(all))
	have := make([]int, len(things))
	total := 0
	for i, h := range all {
		held[i] = make([]int, len(things))
		for _, p := range h.d.places {
			found := false
			for k, t := range things {
				if in(t, p) {
					held[i][k]++
					found = true
				}
			}
			if found {
				long[i] += len(p.words()) + len(p.runs) - 1
			}
		}
		total += long[i]
		for k := range things {
			if held[i][k] > 0 {
				have[k]++
			}
		}
	}
	n := float64(len(all))
	scores := map[*document]float64{}
	for i, h := range all {
		against := float64(1.2 * float64(0.25+float64(0.75*float64(long[i])/max(float64(total)/n, 1))))
		for k, f := range held[i] {
			if f > 0 {
				weight := math.Log(1 + (n-float64(have[k])+0.5)/(float64(have[k])+0.5))
				scores[h.d] += float64(weight * float64(f) * (1.2 + 1) / (float64(f) + against))
			}
		}
	}
	slices.SortStableFunc(all, func(a, b hit) int { return cmp.Compare(scores[b.d], scores[a.d]) })
}

// Facets implements the port.
func (m *Model) Facets(_ context.Context, r *connect.Request[searchv1alpha1.FacetsRequest]) (*connect.Response[searchv1alpha1.FacetsResponse], error) {
	if err := m.schema.CheckFacets(r.Msg); err != nil {
		return nil, err
	}
	all, err := m.find(r.Msg.GetQuery())
	if err != nil {
		return nil, err
	}
	limit := int(r.Msg.GetLimit())
	if limit == 0 {
		limit = 20
	}
	limit = min(limit, 100)
	out := &searchv1alpha1.FacetsResponse{Documents: int64(len(all))}
	for _, f := range r.Msg.GetFields() {
		type value struct {
			text string
			int  int64
		}
		counts := map[value]int64{}
		for _, h := range all {
			v := h.d.fields[f.GetField()]
			of := map[value]bool{}
			for _, x := range v.GetValues() {
				of[value{x.GetText(), x.GetInt()}] = true
			}
			for _, e := range v.GetElements() {
				if x := e.GetMembers()[f.GetMember()]; x != nil {
					of[value{x.GetText(), x.GetInt()}] = true
				}
			}
			for x := range of {
				counts[x]++
			}
		}
		d := m.schema.Field(f.GetField())
		if f.GetMember() != "" {
			d = search.Member(d, f.GetMember())
		}
		facet := &searchv1alpha1.Facet{Field: f}
		for v, n := range counts {
			x := &searchv1alpha1.Value{Kind: &searchv1alpha1.Value_Text{Text: v.text}}
			if d.GetType() == searchv1alpha1.FieldType_FIELD_TYPE_INT {
				x.Kind = &searchv1alpha1.Value_Int{Int: v.int}
			}
			facet.Values = append(facet.Values, &searchv1alpha1.ValueCount{Value: x, Documents: n})
		}
		slices.SortFunc(facet.Values, func(a, b *searchv1alpha1.ValueCount) int {
			return cmp.Or(cmp.Compare(b.Documents, a.Documents), cmp.Compare(a.Value.GetInt(), b.Value.GetInt()), cmp.Compare(a.Value.GetText(), b.Value.GetText()))
		})
		facet.Values = facet.Values[:min(limit, len(facet.Values))]
		out.Facets = append(out.Facets, facet)
	}
	return connect.NewResponse(out), nil
}

// Mark implements the port.
func (m *Model) Mark(_ context.Context, r *connect.Request[searchv1alpha1.MarkRequest]) (*connect.Response[searchv1alpha1.MarkResponse], error) {
	if err := m.schema.CheckMark(r.Msg); err != nil {
		return nil, err
	}
	e, err := m.read(r.Msg.GetQuery(), r.Msg.GetLanguages())
	if err != nil && !errors.Is(err, words.ErrNoWord) {
		return nil, search.Refuse("query")
	}
	text := m.text(r.Msg.GetText(), r.Msg.GetLanguage(), r.Msg.GetPart())
	found := make([]bool, len(text))
	for i := range text {
		for _, t := range slices.Concat(e.All...) {
			for j := range at(t, text, i) {
				found[i+j] = true
			}
		}
	}
	out := &searchv1alpha1.MarkResponse{}
	end := 0
	for i, w := range text {
		if found[i] && w.Start >= end { // two words of one sign, such as the 1 and the 2 of a half, are marked once
			out.Spans = append(out.Spans, &searchv1alpha1.Span{Start: int64(w.Start), End: int64(w.End)})
			end = w.End
		}
	}
	return connect.NewResponse(out), nil
}
