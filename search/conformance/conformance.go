// Package conformance is the conformance kit of the search port: the cases a driver of atoom.search.v1alpha1 is held to, through a client of
// each of its two services (docs/suite.md). The driver under test is started under the kit's declaration (Declaration). The kit keeps the
// port in plain memory beside the driver (package model): what it writes to one it writes to the other, and every answer is held to the
// model's, besides what the cases say themselves.
//
// Each run works in scopes of its own, with a random name, and takes its documents out at the end; the cursors of those scopes stay.
package conformance

import (
	"context"
	"crypto/rand"
	_ "embed" // the declaration
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/common/call"
	"atoom.id/common/refusal"
	"atoom.id/search"
	"atoom.id/search/conformance/model"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/gen/atoom/search/v1alpha1/searchv1alpha1connect"
	"atoom.id/socket"
)

//go:embed declaration.json
var declaration []byte

// Declaration is the JSON form of the declaration that the driver under test is started with.
func Declaration() []byte { return slices.Clone(declaration) }

// Clients are the two sides of the driver under test.
type Clients struct {
	Write searchv1alpha1connect.SearchWriteServiceClient
	Read  searchv1alpha1connect.SearchReadServiceClient
}

// Dial returns the clients of a driver that listens on UNIX sockets; the two paths may be the same.
func Dial(write, read string) Clients {
	return Clients{
		Write: searchv1alpha1connect.NewSearchWriteServiceClient(socket.Client(write), "http://search", call.ClientOptions()...),
		Read:  searchv1alpha1connect.NewSearchReadServiceClient(socket.Client(read), "http://search", call.ClientOptions()...),
	}
}

// InProcess serves a driver's two handlers in this process and returns their clients and the function that stops them.
func InProcess(writePath string, write http.Handler, readPath string, read http.Handler) (Clients, func()) {
	w, stopW := socket.InProcess(writePath, write)
	r, stopR := socket.InProcess(readPath, read)
	return Clients{
		Write: searchv1alpha1connect.NewSearchWriteServiceClient(w, "http://search", call.ClientOptions()...),
		Read:  searchv1alpha1connect.NewSearchReadServiceClient(r, "http://search", call.ClientOptions()...),
	}, func() { stopW(); stopR() }
}

// Options are the settings of a run.
type Options struct {
	// Seed is the seed of the random cases; 0 draws one. The result of the random case names it.
	Seed int64
	// Queries is how many random queries are asked; 0 is 600.
	Queries int
}

// Result is the outcome of one case. Skipped says why it did not run; a skip is not a pass.
type Result struct {
	Name    string
	Note    string // what a passed case has to say, such as its seed
	Skipped string
	Err     error
}

type testCase struct {
	name string
	run  func(*run)
}

// Cases are the names of the cases, in their order.
func Cases() (names []string) {
	for _, c := range cases {
		names = append(names, c.name)
	}
	return names
}

// Run holds a driver to every case.
func Run(ctx context.Context, c Clients, o Options) []Result {
	var out []Result
	for _, tc := range cases {
		out = append(out, runCase(ctx, c, o, tc))
	}
	return out
}

func runCase(ctx context.Context, c Clients, o Options, tc testCase) (res Result) {
	res.Name = tc.name
	r := &run{ctx: ctx, c: c, o: o, revision: map[string]uint64{}, ids: map[string]map[string]bool{}}
	var err error
	if r.m, err = newModel(); err != nil {
		res.Err = err
		return res
	}
	var b [6]byte
	_, _ = rand.Read(b[:])
	r.prefix = "kit-" + hex.EncodeToString(b[:]) + "/"
	defer func() {
		switch p := recover(); p {
		case nil, errStop:
		default:
			panic(p)
		}
		r.clean()
		res.Note, res.Skipped, res.Err = r.note, r.skipped, errors.Join(r.errs...)
	}()
	tc.run(r)
	return res
}

func newModel() (*model.Model, error) {
	schema, err := search.ParseDeclaration(declaration)
	if err != nil {
		return nil, err
	}
	return model.New(schema, "")
}

// errStop ends a case that cannot go on.
var errStop = errors.New("stop")

// run is one case at work.
type run struct {
	ctx      context.Context
	c        Clients
	o        Options
	m        *model.Model
	prefix   string
	mu       sync.Mutex
	errs     []error
	note     string
	skipped  string
	revision map[string]uint64          // by the short name of a scope
	ids      map[string]map[string]bool // what was put, for the end
}

func (r *run) errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.errs) < 12 {
		r.errs = append(r.errs, fmt.Errorf(format, args...))
	}
}

func (r *run) fatalf(format string, args ...any) {
	r.errorf(format, args...)
	panic(errStop)
}

func (r *run) must(what string, err error) {
	if err != nil {
		r.fatalf("%s: %w", what, err)
	}
}

// scope is the full name of a scope of this case.
func (r *run) scope(short string) string { return r.prefix + short }

// clean takes the documents of the case out of the driver.
func (r *run) clean() {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), 2*time.Minute)
	defer cancel()
	for short, ids := range r.ids {
		cur, err := r.c.Write.GetCursor(ctx, connect.NewRequest(&searchv1alpha1.GetCursorRequest{Scope: r.scope(short)}))
		if err != nil {
			return
		}
		var cs []*searchv1alpha1.Change
		for id := range ids {
			cs = append(cs, remove(id))
		}
		rev := cur.Msg.GetCursor().GetRevision()
		for part := range slices.Chunk(cs, search.MaxChanges) {
			if _, err := r.c.Write.Apply(ctx, connect.NewRequest(&searchv1alpha1.ApplyRequest{Scope: r.scope(short), ExpectRevision: rev, Changes: part})); err != nil {
				return
			}
			rev++
		}
	}
}

// apply writes changes to the driver and to the model, and holds the one answer to the other.
func (r *run) apply(short string, cs ...*searchv1alpha1.Change) *searchv1alpha1.ApplyResponse {
	req := &searchv1alpha1.ApplyRequest{Scope: r.scope(short), ExpectRevision: r.revision[short], NextState: []byte(fmt.Sprint("state ", r.revision[short]+1)), Changes: cs}
	if r.ids[short] == nil {
		r.ids[short] = map[string]bool{}
	}
	for _, c := range cs {
		if p := c.GetPut(); p != nil {
			r.ids[short][p.GetId()] = true
		}
	}
	want, err := r.m.Apply(r.ctx, connect.NewRequest(req))
	r.must("the model's Apply", err)
	got, err := r.c.Write.Apply(r.ctx, connect.NewRequest(req))
	r.must("Apply", err)
	if !proto.Equal(got.Msg, want.Msg) {
		r.errorf("Apply answers %v, want %v", got.Msg, want.Msg)
	}
	r.revision[short]++
	return got.Msg
}

// refused holds a refusal to its code, its reason and its field.
func (r *run) refused(what string, err error, code connect.Code, reason, path string) {
	if err == nil {
		r.errorf("%s: not refused, want %s/%s %s", what, code, reason, path)
		return
	}
	gotReason, _ := refusal.Reason(err)
	gotPath, _ := refusal.FieldPath(err)
	if connect.CodeOf(err) != code || gotReason != reason || gotPath != path {
		r.errorf("%s: %s/%s %q, want %s/%s %q", what, connect.CodeOf(err), gotReason, gotPath, code, reason, path)
	}
}

// query is a query over scopes of this case.
func (r *run) query(text string, tenants []string, scopes ...string) *searchv1alpha1.Query {
	q := &searchv1alpha1.Query{Text: text, Tenants: tenants}
	for _, s := range scopes {
		q.Scopes = append(q.Scopes, r.scope(s))
	}
	return q
}

// pages reads every page of a query from a server, newest first or in the order given.
func (r *run) pages(read func(context.Context, *connect.Request[searchv1alpha1.SearchRequest]) (*connect.Response[searchv1alpha1.SearchResponse], error), q *searchv1alpha1.Query, size int32, order ...searchv1alpha1.Order) ([]*searchv1alpha1.Hit, error) {
	var out []*searchv1alpha1.Hit
	var token []byte
	for range 100_000 {
		req := &searchv1alpha1.SearchRequest{Query: q, PageSize: size, PageToken: token}
		for _, o := range order {
			req.Order = o
		}
		p, err := read(r.ctx, connect.NewRequest(req))
		if err != nil {
			return nil, err
		}
		if n := len(p.Msg.GetHits()); size > 0 && n > int(size) {
			r.errorf("a page of %d hits, asked for %d", n, size)
		} else if n == 0 && len(token) > 0 {
			r.errorf("a token led to a page with nothing on it")
		}
		out = append(out, p.Msg.GetHits()...)
		if token = p.Msg.GetNextPageToken(); len(token) == 0 {
			return out, nil
		}
	}
	return nil, errors.New("the pages do not end")
}

func brief(hits []*searchv1alpha1.Hit) string {
	var b strings.Builder
	for i, h := range hits {
		if i == 12 {
			fmt.Fprintf(&b, "... %d in all", len(hits))
			break
		}
		fmt.Fprintf(&b, "[%s %s %d", h.GetId(), h.GetTenant(), h.GetTimeMs())
		if h.GetFirst() != nil {
			fmt.Fprintf(&b, " %s:%d x%d", h.GetFirst().GetName(), h.GetFirst().GetPosition(), h.GetPlaces())
		}
		b.WriteString("]")
	}
	return b.String()
}

// same asks the driver and the model one query, by pages of size, and holds the hits to one another.
func (r *run) same(q *searchv1alpha1.Query, size int32, order ...searchv1alpha1.Order) []*searchv1alpha1.Hit {
	want, werr := r.pages(r.m.Search, q, 0, order...)
	got, gerr := r.pages(r.c.Read.Search, q, size, order...)
	if werr != nil || gerr != nil {
		r.sameRefusal("Search", q, gerr, werr)
		return nil
	}
	if !slices.EqualFunc(got, want, func(a, b *searchv1alpha1.Hit) bool { return proto.Equal(a, b) }) {
		r.errorf("Search %v %v, pages of %d:\n   got %s\n  want %s", q, order, size, brief(got), brief(want))
	}
	return got
}

func (r *run) sameRefusal(what string, q proto.Message, got, want error) {
	if want == nil {
		r.errorf("%s %v: refused, and it should not be: %w", what, q, got)
		return
	}
	reason, _ := refusal.Reason(want)
	path, _ := refusal.FieldPath(want)
	r.refused(fmt.Sprintf("%s %v", what, q), got, connect.CodeOf(want), reason, path)
}

// sameFacets asks both for the counts of a query.
func (r *run) sameFacets(req *searchv1alpha1.FacetsRequest) *searchv1alpha1.FacetsResponse {
	want, werr := r.m.Facets(r.ctx, connect.NewRequest(req))
	got, gerr := r.c.Read.Facets(r.ctx, connect.NewRequest(req))
	if werr != nil || gerr != nil {
		r.sameRefusal("Facets", req, gerr, werr)
		return &searchv1alpha1.FacetsResponse{}
	}
	if !proto.Equal(got.Msg, want.Msg) {
		r.errorf("Facets %v:\n   got %v\n  want %v", req, got.Msg, want.Msg)
	}
	return got.Msg
}

// sameMark asks both where the words of a query are.
func (r *run) sameMark(req *searchv1alpha1.MarkRequest) []*searchv1alpha1.Span {
	want, werr := r.m.Mark(r.ctx, connect.NewRequest(req))
	got, gerr := r.c.Read.Mark(r.ctx, connect.NewRequest(req))
	if werr != nil || gerr != nil {
		r.sameRefusal("Mark", &searchv1alpha1.MarkRequest{Query: req.GetQuery()}, gerr, werr)
		return nil
	}
	if !proto.Equal(got.Msg, want.Msg) {
		r.errorf("Mark %q in %.200q:\n   got %v\n  want %v", req.GetQuery(), req.GetText(), got.Msg, want.Msg)
	}
	return got.Msg.GetSpans()
}

// finds holds a query over every tenant of the scope "s" to the ids it must find, in their order, and to the model.
func (r *run) finds(text, want string, filters ...*searchv1alpha1.Filter) {
	q := r.query(text, []string{"*"}, "s")
	q.Filters = filters
	r.findsQuery(q, want)
}

func (r *run) findsQuery(q *searchv1alpha1.Query, want string) {
	var ids []string
	for _, h := range r.same(q, 0) {
		ids = append(ids, h.GetId())
	}
	if got := strings.Join(ids, " "); got != want {
		r.errorf("%q %v finds %q, want %q", q.GetText(), q.GetFilters(), got, want)
	}
	if f := r.sameFacets(&searchv1alpha1.FacetsRequest{Query: q}); f.GetDocuments() != int64(len(ids)) {
		r.errorf("%q: Facets counts %d documents, Search finds %d", q.GetText(), f.GetDocuments(), len(ids))
	}
}

func (r *run) seed() int64 {
	if r.o.Seed != 0 {
		return r.o.Seed
	}
	n, err := rand.Int(rand.Reader, big.NewInt(1<<40))
	if err != nil {
		return time.Now().UnixNano()
	}
	return n.Int64() + 1
}

// --- short ways to write the messages

func put(d *searchv1alpha1.Document) *searchv1alpha1.Change {
	return &searchv1alpha1.Change{Kind: &searchv1alpha1.Change_Put{Put: d}}
}

func set(id string, fields map[string]*searchv1alpha1.FieldValue) *searchv1alpha1.Change {
	return &searchv1alpha1.Change{Kind: &searchv1alpha1.Change_Set{Set: &searchv1alpha1.FieldUpdate{Id: id, Fields: fields}}}
}

func remove(id string) *searchv1alpha1.Change {
	return &searchv1alpha1.Change{Kind: &searchv1alpha1.Change_RemoveId{RemoveId: id}}
}

// doc is a document of the tenant "t" with parts of the name "page", numbered from 1.
func doc(id string, time int64, fields map[string]*searchv1alpha1.FieldValue, pages ...string) *searchv1alpha1.Document {
	d := &searchv1alpha1.Document{Id: id, Tenant: "t", TimeMs: time, Fields: fields}
	for i, p := range pages {
		d.Parts = append(d.Parts, &searchv1alpha1.Part{Name: "page", Position: int64(i + 1), Text: p})
	}
	return d
}

type fields = map[string]*searchv1alpha1.FieldValue

func text(s string) *searchv1alpha1.Value {
	return &searchv1alpha1.Value{Kind: &searchv1alpha1.Value_Text{Text: s}}
}

func integer(n int64) *searchv1alpha1.Value {
	return &searchv1alpha1.Value{Kind: &searchv1alpha1.Value_Int{Int: n}}
}

func texts(s ...string) *searchv1alpha1.FieldValue {
	v := &searchv1alpha1.FieldValue{}
	for _, x := range s {
		v.Values = append(v.Values, text(x))
	}
	return v
}

func ints(n ...int64) *searchv1alpha1.FieldValue {
	v := &searchv1alpha1.FieldValue{}
	for _, x := range n {
		v.Values = append(v.Values, integer(x))
	}
	return v
}

type members = map[string]*searchv1alpha1.Value

func elements(m ...members) *searchv1alpha1.FieldValue {
	v := &searchv1alpha1.FieldValue{}
	for _, x := range m {
		v.Elements = append(v.Elements, &searchv1alpha1.Element{Members: x})
	}
	return v
}

func anyOf(field string, v ...*searchv1alpha1.Value) *searchv1alpha1.Filter {
	return &searchv1alpha1.Filter{Field: field, Condition: &searchv1alpha1.Filter_AnyOf{AnyOf: &searchv1alpha1.ValueSet{Values: v}}}
}

func between(field string, atLeast, below *searchv1alpha1.Value) *searchv1alpha1.Filter {
	return &searchv1alpha1.Filter{Field: field, Condition: &searchv1alpha1.Filter_Range{Range: &searchv1alpha1.Range{AtLeast: atLeast, Below: below}}}
}

func element(field string, m ...*searchv1alpha1.MemberFilter) *searchv1alpha1.Filter {
	return &searchv1alpha1.Filter{Field: field, Condition: &searchv1alpha1.Filter_Element{Element: &searchv1alpha1.ElementMatch{Members: m}}}
}

func memberIs(name string, v ...*searchv1alpha1.Value) *searchv1alpha1.MemberFilter {
	return &searchv1alpha1.MemberFilter{Member: name, Condition: &searchv1alpha1.MemberFilter_AnyOf{AnyOf: &searchv1alpha1.ValueSet{Values: v}}}
}

func memberIn(name string, atLeast, below *searchv1alpha1.Value) *searchv1alpha1.MemberFilter {
	return &searchv1alpha1.MemberFilter{Member: name, Condition: &searchv1alpha1.MemberFilter_Range{Range: &searchv1alpha1.Range{AtLeast: atLeast, Below: below}}}
}

func none(f *searchv1alpha1.Filter) *searchv1alpha1.Filter {
	f = proto.CloneOf(f)
	f.None = !f.None
	return f
}
