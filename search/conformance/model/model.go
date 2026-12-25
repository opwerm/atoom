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
}

type place struct {
	at    *searchv1alpha1.Place
	words []words.Token
}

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
	return connect.NewResponse(&searchv1alpha1.CapabilitiesResponse{Engine: "memory", Build: m.build(), Erase: true, Languages: m.schema.Languages()}), nil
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
	// A place too many is a fault of the request, whatever the revision is.
	var puts []*document
	for _, c := range r.Msg.GetChanges() {
		if p := c.GetPut(); p != nil {
			d := &document{scope: name, id: p.GetId(), tenant: p.GetTenant(), time: p.GetTimeMs(), fields: map[string]*searchv1alpha1.FieldValue{}}
			setFields(d.fields, p.GetFields())
			for _, x := range p.GetParts() {
				d.places = append(d.places, m.places(x)...)
			}
			if len(d.places) > search.MaxPlaces {
				return nil, search.Refuse("changes.put.parts")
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

// places cuts one part.
func (m *Model) places(p *searchv1alpha1.Part) (out []place) {
	at := &searchv1alpha1.Place{Name: p.GetName(), Position: p.GetPosition()}
	all := m.text(p.GetText(), p.GetLanguage(), p.GetName())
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
			out = append(out, place{at: at, words: all[begin:i]})
			begin, bytes, seen = i, 0, map[string]int{}
		}
		bytes += size()
		seen["word "+w.Exact]++
		for _, f := range w.Forms {
			seen["form "+f]++
		}
	}
	if begin < len(all) {
		out = append(out, place{at: at, words: all[begin:]})
	}
	return out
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

// in says whether a term holds in one place.
func in(t words.Term, p place) bool {
	for i := range p.words {
		if at(t, p.words, i) > 0 {
			return true
		}
	}
	return false
}

func matches(d *document, e words.Expr) (first *searchv1alpha1.Place, n int64, ok bool) {
	for _, p := range d.places {
		if slices.ContainsFunc(e.Not, func(t words.Term) bool { return in(t, p) }) {
			return nil, 0, false
		}
		if !slices.ContainsFunc(e.All, func(either []words.Term) bool {
			return !slices.ContainsFunc(either, func(t words.Term) bool { return in(t, p) })
		}) {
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
	digest := sha256.Sum256(append(m.build(), b...))
	all, err := m.find(r.Msg.GetQuery())
	if err != nil {
		return nil, err
	}
	if len(r.Msg.GetPageToken()) > 0 {
		var t pageToken
		if json.Unmarshal(r.Msg.GetPageToken(), &t) != nil || !slices.Equal(t.Query, digest[:]) {
			return nil, search.Refuse("page_token")
		}
		all = slices.DeleteFunc(all, func(h hit) bool { return h.d.compare(t.Time, t.Scope, t.ID) >= 0 })
	}
	size := int(r.Msg.GetPageSize())
	if size == 0 {
		size = 50
	}
	size = min(size, 200)
	out := &searchv1alpha1.SearchResponse{}
	for i, h := range all {
		if i == size {
			last := all[i-1].d
			if out.NextPageToken, err = json.Marshal(pageToken{digest[:], last.time, last.scope, last.id}); err != nil {
				return nil, connect.NewError(connect.CodeInternal, err)
			}
			break
		}
		out.Hits = append(out.Hits, &searchv1alpha1.Hit{Scope: h.d.scope, Id: h.d.id, Tenant: h.d.tenant, TimeMs: h.d.time, First: h.first, Places: h.places})
	}
	return connect.NewResponse(out), nil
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
