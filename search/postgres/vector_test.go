package postgres_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	"atoom.id/common/refusal"
	"atoom.id/search"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/postgres"
)

// vectorDSN names a server whose database has the extension vector: ATOOM_PGVECTOR_DSN, or else the server of the other tests when it
// offers the extension. ATOOM_REQUIRE_PGVECTOR makes its absence a failure.
func vectorDSN(t testing.TB) string {
	t.Helper()
	s := os.Getenv("ATOOM_PGVECTOR_DSN")
	if s == "" {
		s = os.Getenv("ATOOM_POSTGRES_DSN")
	}
	skip := func(why string) {
		if os.Getenv("ATOOM_REQUIRE_PGVECTOR") != "" {
			t.Fatal(why + " and the run is required to use pgvector")
		}
		t.Skip(why)
	}
	if s == "" {
		skip("no server is named")
	}
	c, err := pgx.Connect(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(context.Background()) }()
	var there bool
	if err := c.QueryRow(t.Context(), `select exists (select from pg_available_extensions where name = 'vector')`).Scan(&there); err != nil {
		t.Fatal(err)
	}
	if !there {
		skip("the server has no extension vector")
	}
	if _, err := c.Exec(t.Context(), `create extension if not exists vector`); err != nil {
		t.Fatal(err)
	}
	return s
}

func randomName(prefix string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

func vectorDriver(t testing.TB, dsn, schema string, approximate bool) *postgres.Driver {
	t.Helper()
	d, err := postgres.Open(t.Context(), postgres.Options{Settings: postgres.Settings{DSN: dsn}, PGSchema: schema, Schema: kitSchema(t), ApproximateVectors: approximate})
	if err != nil {
		t.Fatal(err)
	}
	if approximate {
		d.AlwaysAskTheIndex()
	}
	t.Cleanup(func() {
		d.Close()
		c, err := pgx.Connect(context.Background(), dsn)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = c.Close(context.Background()) }()
		if _, err := c.Exec(context.Background(), `drop schema if exists `+schema+` cascade`); err != nil {
			t.Error(err)
		}
	})
	return d
}

// vectors is a driver at work in a test.
type vectors struct {
	t        testing.TB
	d        *postgres.Driver
	revision uint64
}

func textSpace(name string) *searchv1alpha1.VectorSpace {
	return &searchv1alpha1.VectorSpace{Name: name, Kind: searchv1alpha1.VectorKind_VECTOR_KIND_TEXT}
}

func kind(k string) map[string]*searchv1alpha1.FieldValue {
	return map[string]*searchv1alpha1.FieldValue{"kind": {Values: []*searchv1alpha1.Value{{Kind: &searchv1alpha1.Value_Text{Text: k}}}}}
}

func putDoc(id, tenant string, time int64, k string) *searchv1alpha1.Change {
	return &searchv1alpha1.Change{Kind: &searchv1alpha1.Change_Put{Put: &searchv1alpha1.Document{
		Id: id, Tenant: tenant, TimeMs: time, Fields: kind(k), Parts: []*searchv1alpha1.Part{{Name: "page", Position: 1, Text: "apple"}},
	}}}
}

func (v *vectors) apply(cs ...*searchv1alpha1.Change) {
	v.t.Helper()
	if _, err := v.d.Apply(v.t.Context(), connect.NewRequest(&searchv1alpha1.ApplyRequest{Scope: "s", ExpectRevision: v.revision, Changes: cs})); err != nil {
		v.t.Fatal(err)
	}
	v.revision++
}

func (v *vectors) pending(space *searchv1alpha1.VectorSpace, after string, limit int32) (ids []string, stamps map[string][]byte) {
	v.t.Helper()
	r, err := v.d.Pending(v.t.Context(), connect.NewRequest(&searchv1alpha1.PendingRequest{Scope: "s", Space: space, AfterId: after, Limit: limit}))
	if err != nil {
		v.t.Fatal(err)
	}
	stamps = map[string][]byte{}
	for _, d := range r.Msg.GetDocuments() {
		ids = append(ids, d.GetId())
		stamps[d.GetId()] = d.GetStamp()
	}
	return ids, stamps
}

// at is the vector of an angle: its similarity to at(0) falls as the angle grows.
func at(angle float64) []float32 {
	return []float32{float32(math.Cos(angle)), float32(math.Sin(angle)), 0}
}

// parts are vectors of the pages 1, 2, ... of a document.
func parts(all ...[]float32) (out []*searchv1alpha1.PartVector) {
	for i, x := range all {
		out = append(out, &searchv1alpha1.PartVector{Name: "page", Position: int64(i + 1), Values: x})
	}
	return out
}

func (v *vectors) put(space *searchv1alpha1.VectorSpace, of map[string][]*searchv1alpha1.PartVector) []string {
	v.t.Helper()
	_, stamps := v.pending(textSpace("no such space"), "", 1000)
	r := &searchv1alpha1.PutVectorsRequest{Scope: "s", Space: space}
	for id, p := range of {
		r.Documents = append(r.Documents, &searchv1alpha1.DocumentVectors{Id: id, Stamp: stamps[id], Vectors: p})
	}
	a, err := v.d.PutVectors(v.t.Context(), connect.NewRequest(r))
	if err != nil {
		v.t.Fatal(err)
	}
	return a.Msg.GetMovedIds()
}

func ask(tenant string, filters ...*searchv1alpha1.Filter) *searchv1alpha1.Query {
	return &searchv1alpha1.Query{Scopes: []string{"s"}, Tenants: []string{tenant}, Filters: filters}
}

func isKind(k string) *searchv1alpha1.Filter {
	return &searchv1alpha1.Filter{Field: "kind", Condition: &searchv1alpha1.Filter_AnyOf{AnyOf: &searchv1alpha1.ValueSet{Values: kind(k)["kind"].Values}}}
}

func (v *vectors) nearest(r *searchv1alpha1.NearestRequest) (string, *searchv1alpha1.NearestResponse) {
	v.t.Helper()
	a, err := v.d.Nearest(v.t.Context(), connect.NewRequest(r))
	if err != nil {
		v.t.Fatal(err)
	}
	var out []string
	for _, h := range a.Msg.GetHits() {
		out = append(out, fmt.Sprintf("%s:%d", h.GetId(), h.GetPlace().GetPosition()))
	}
	return strings.Join(out, " "), a.Msg
}

func (v *vectors) finds(what, want string, r *searchv1alpha1.NearestRequest) {
	v.t.Helper()
	if got, _ := v.nearest(r); got != want {
		v.t.Errorf("%s: %q, want %q", what, got, want)
	}
}

func refusedAs(t testing.TB, what string, err error, code connect.Code, reason, path string) {
	t.Helper()
	gotReason, _ := refusal.Reason(err)
	gotPath, _ := refusal.FieldPath(err)
	if connect.CodeOf(err) != code || gotReason != reason || gotPath != path {
		t.Errorf("%s: %v (%s %q), want %s/%s %q", what, err, gotReason, gotPath, code, reason, path)
	}
}

// A database without the extension keeps the word search and refuses every vector call.
func TestWithoutTheExtensionThereAreNoVectors(t *testing.T) {
	server := dsn(t)
	c := dial(t)
	name := randomName("plain_")
	// template0 has no extension, whatever was made in the database of the other tests.
	if _, err := c.Exec(t.Context(), `create database `+name+` template template0 encoding 'UTF8'`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		x, err := pgx.Connect(context.Background(), server)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = x.Close(context.Background()) }()
		if _, err := x.Exec(context.Background(), `drop database `+name+` with (force)`); err != nil {
			t.Error(err)
		}
	})
	open := func(approximate bool) (*postgres.Driver, error) {
		return postgres.Open(t.Context(), postgres.Options{Settings: postgres.Settings{DSN: server, Database: name}, Schema: kitSchema(t), ApproximateVectors: approximate})
	}
	if d, err := open(true); err == nil {
		d.Close()
		t.Error("an approximate index was accepted without the extension")
	}
	d, err := open(false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	v := &vectors{t: t, d: d}
	v.apply(putDoc("a", "t", 1, "x"))
	found, err := d.Search(t.Context(), connect.NewRequest(&searchv1alpha1.SearchRequest{Query: &searchv1alpha1.Query{Scopes: []string{"s"}, Tenants: []string{"t"}, Text: "apple"}}))
	if err != nil || len(found.Msg.GetHits()) != 1 {
		t.Errorf("the word search: %v %v", found, err)
	}
	if c, err := d.Capabilities(t.Context(), connect.NewRequest(&searchv1alpha1.CapabilitiesRequest{})); err != nil || c.Msg.GetVectors() {
		t.Errorf("capabilities without the extension: %v %v", c, err)
	}
	for what, call := range map[string]func() error{
		"Pending": func() error {
			_, err := d.Pending(t.Context(), connect.NewRequest(&searchv1alpha1.PendingRequest{}))
			return err
		},
		"PutVectors": func() error {
			_, err := d.PutVectors(t.Context(), connect.NewRequest(&searchv1alpha1.PutVectorsRequest{}))
			return err
		},
		"DropSpace": func() error {
			_, err := d.DropSpace(t.Context(), connect.NewRequest(&searchv1alpha1.DropSpaceRequest{}))
			return err
		},
		"Nearest": func() error {
			_, err := d.Nearest(t.Context(), connect.NewRequest(&searchv1alpha1.NearestRequest{}))
			return err
		},
	} {
		refusedAs(t, what, call(), connect.CodeUnimplemented, search.ReasonRule, "")
	}
	if err := func() error {
		_, err := d.Erase(t.Context(), connect.NewRequest(&searchv1alpha1.EraseRequest{}))
		return err
	}(); err != nil {
		t.Error("Erase without the extension:", err)
	}
}

func TestVectors(t *testing.T) {
	server := vectorDSN(t)
	for _, approximate := range []bool{false, true} {
		t.Run(fmt.Sprint("approximate=", approximate), func(t *testing.T) { testVectors(t, server, approximate) })
	}
}

func testVectors(t *testing.T, server string, approximate bool) {
	v := &vectors{t: t, d: vectorDriver(t, server, randomName("test_"), approximate)}
	if c, err := v.d.Capabilities(t.Context(), connect.NewRequest(&searchv1alpha1.CapabilitiesRequest{})); err != nil || !c.Msg.GetVectors() {
		t.Fatalf("capabilities: %v %v", c, err)
	}
	space := textSpace("model-one")
	near := func(limit int32, q *searchv1alpha1.Query) *searchv1alpha1.NearestRequest {
		return &searchv1alpha1.NearestRequest{Query: q, Space: space, Vector: at(0), Limit: limit}
	}
	v.finds("an empty search", "", near(0, ask("t")))

	v.apply(putDoc("a", "t", 1, "x"), putDoc("b", "t", 2, "x"), putDoc("c", "t", 3, "y"), putDoc("d", "t", 4, "x"),
		// Another tenant's, all nearer than any of t's.
		putDoc("u1", "u", 5, "x"), putDoc("u2", "u", 6, "x"), putDoc("u3", "u", 7, "x"), putDoc("u4", "u", 8, "x"))
	if ids, _ := v.pending(space, "", 3); !slices.Equal(ids, []string{"a", "b", "c"}) {
		t.Errorf("pending: %v", ids)
	}
	if ids, _ := v.pending(space, "c", 2); !slices.Equal(ids, []string{"d", "u1"}) {
		t.Errorf("pending after c: %v", ids)
	}
	if moved := v.put(space, map[string][]*searchv1alpha1.PartVector{
		"a": parts(at(0.5)), "b": parts(at(1.5), at(0.3), at(2)), "c": parts(at(0.4)), "d": parts(at(0.5)),
		"u1": parts(at(0.01)), "u2": parts(at(0.02)), "u3": parts(at(0.03)), "u4": parts(at(0.04)),
	}); len(moved) > 0 {
		t.Fatalf("moved: %v", moved)
	}
	if ids, _ := v.pending(space, "", 0); len(ids) != 0 {
		t.Errorf("pending after the write: %v", ids)
	}
	// b counts once, with its second part; a and d are equal, so the newer comes first.
	v.finds("the order", "b:2 c:1 d:1 a:1", near(0, ask("t")))
	// The hidden documents are nearer, and take no place under the limit.
	v.finds("a limit beside nearer hidden documents", "b:2 c:1 d:1", near(3, ask("t")))
	v.finds("a filter before the limit", "b:2 d:1", near(2, ask("t", isKind("x"))))
	v.finds("a filter that admits one", "c:1", near(3, ask("t", isKind("y"))))
	v.finds("nobody's tenant", "", near(3, ask("w")))
	v.finds("another scope", "", near(3, &searchv1alpha1.Query{Scopes: []string{"other"}, Tenants: []string{"*"}}))
	v.finds("every tenant", "u1:1 u2:1", near(2, ask("*")))
	exact := near(3, ask("t"))
	exact.Exact = true
	if got, a := v.nearest(exact); got != "b:2 c:1 d:1" || a.GetApproximate() {
		t.Errorf("exact: %q %v", got, a.GetApproximate())
	}
	_, a := v.nearest(near(1, ask("*")))
	if a.GetApproximate() != approximate {
		t.Errorf("approximate = %v, want %v", a.GetApproximate(), approximate)
	}
	if h := a.GetHits()[0]; h.GetTenant() != "u" || h.GetTimeMs() != 5 || h.GetPlace().GetName() != "page" || math.Abs(h.GetSimilarity()-math.Cos(0.01)) > 1e-6 {
		t.Errorf("the hit: %v", h)
	}
	// Fewer than asked: the answer is the exact one, and says so.
	if _, a := v.nearest(near(100, ask("t"))); len(a.GetHits()) != 4 || a.GetApproximate() {
		t.Errorf("all there are: %v", a)
	}

	// Another space and another kind are compared with nothing of this one.
	two := textSpace("model-two")
	picture := &searchv1alpha1.VectorSpace{Name: "model-one", Kind: searchv1alpha1.VectorKind_VECTOR_KIND_PICTURE}
	for _, s := range []*searchv1alpha1.VectorSpace{two, picture} {
		if ids, _ := v.pending(s, "", 0); len(ids) != 8 {
			t.Errorf("pending in %v: %v", s, ids)
		}
		r := near(3, ask("t"))
		r.Space = s
		v.finds("an empty space", "", r)
		v.put(s, map[string][]*searchv1alpha1.PartVector{"a": parts([]float32{1, 0})})
		r.Vector = []float32{1, 0}
		v.finds("its own vectors alone", "a:1", r)
	}
	v.finds("the first space, unchanged", "b:2 c:1 d:1 a:1", near(0, ask("t")))

	// A field that is set keeps the vectors; a put and a removal take them, and a stamp of before writes nothing.
	_, old := v.pending(textSpace("no such space"), "", 1000)
	v.apply(&searchv1alpha1.Change{Kind: &searchv1alpha1.Change_Set{Set: &searchv1alpha1.FieldUpdate{Id: "c", Fields: kind("x")}}})
	v.finds("after a set", "b:2 c:1 d:1", near(3, ask("t", isKind("x"))))
	v.apply(putDoc("b", "t", 2, "x"), &searchv1alpha1.Change{Kind: &searchv1alpha1.Change_RemoveId{RemoveId: "c"}})
	v.finds("after a put and a removal", "d:1 a:1", near(0, ask("t")))
	if ids, _ := v.pending(space, "", 0); !slices.Equal(ids, []string{"b"}) {
		t.Errorf("pending after a put: %v", ids)
	}
	late, err := v.d.PutVectors(t.Context(), connect.NewRequest(&searchv1alpha1.PutVectorsRequest{Scope: "s", Space: space, Documents: []*searchv1alpha1.DocumentVectors{
		{Id: "b", Stamp: old["b"], Vectors: parts(at(0))}, {Id: "c", Stamp: old["c"], Vectors: parts(at(0))}, {Id: "d", Stamp: old["d"], Vectors: parts(at(0.1))},
	}}))
	if err != nil || !slices.Equal(late.Msg.GetMovedIds(), []string{"b", "c"}) {
		t.Fatalf("a stamp of before: %v %v", late, err)
	}
	v.finds("only d was written", "d:1 a:1", near(0, ask("t")))
	// No vectors takes a document's vectors of the space away.
	v.put(space, map[string][]*searchv1alpha1.PartVector{"d": nil})
	v.finds("after no vectors", "a:1", near(0, ask("t")))

	// What is refused writes nothing.
	_, stamps := v.pending(textSpace("no such space"), "", 1000)
	_, err = v.d.PutVectors(t.Context(), connect.NewRequest(&searchv1alpha1.PutVectorsRequest{Scope: "s", Space: space, Documents: []*searchv1alpha1.DocumentVectors{
		{Id: "a", Stamp: stamps["a"], Vectors: parts([]float32{1, 0})},
	}}))
	refusedAs(t, "another length", err, connect.CodeInvalidArgument, search.ReasonArgument, "documents.vectors.values")
	for what, bad := range map[string][]float32{"zeros": {0, 0, 0}, "not a number": {float32(math.NaN()), 0, 0}, "none": nil} {
		_, err = v.d.PutVectors(t.Context(), connect.NewRequest(&searchv1alpha1.PutVectorsRequest{Scope: "s", Space: space, Documents: []*searchv1alpha1.DocumentVectors{
			{Id: "a", Stamp: stamps["a"], Vectors: parts(bad)},
		}}))
		refusedAs(t, what, err, connect.CodeInvalidArgument, search.ReasonArgument, "documents.vectors.values")
	}
	v.finds("after the refusals", "a:1", near(0, ask("t")))
	for path, change := range map[string]func(*searchv1alpha1.NearestRequest){
		"query.scopes":  func(r *searchv1alpha1.NearestRequest) { r.Query.Scopes = nil },
		"query.tenants": func(r *searchv1alpha1.NearestRequest) { r.Query.Tenants = nil },
		"query.text":    func(r *searchv1alpha1.NearestRequest) { r.Query.Text = "apple" },
		"space.kind":    func(r *searchv1alpha1.NearestRequest) { r.Space = &searchv1alpha1.VectorSpace{Name: "x"} },
		"vector":        func(r *searchv1alpha1.NearestRequest) { r.Vector = []float32{1} },
	} {
		r := near(1, ask("t"))
		change(r)
		_, err := v.d.Nearest(t.Context(), connect.NewRequest(r))
		refusedAs(t, path, err, connect.CodeInvalidArgument, search.ReasonArgument, path)
	}

	// The bound on spaces.
	for i := range search.MaxSpaces - 3 {
		v.put(textSpace(fmt.Sprint("more", i)), map[string][]*searchv1alpha1.PartVector{"a": parts(at(0))})
	}
	_, err = v.d.PutVectors(t.Context(), connect.NewRequest(&searchv1alpha1.PutVectorsRequest{Scope: "s", Space: textSpace("one too many"), Documents: []*searchv1alpha1.DocumentVectors{
		{Id: "a", Stamp: stamps["a"], Vectors: parts(at(0))},
	}}))
	refusedAs(t, "one space too many", err, connect.CodeInvalidArgument, search.ReasonArgument, "space")

	// A space that is dropped is gone, and its name is free for another length.
	if _, err := v.d.Erase(t.Context(), connect.NewRequest(&searchv1alpha1.EraseRequest{})); err != nil {
		t.Fatal("Erase:", err)
	}
	for range 2 {
		if _, err := v.d.DropSpace(t.Context(), connect.NewRequest(&searchv1alpha1.DropSpaceRequest{Space: space})); err != nil {
			t.Fatal(err)
		}
	}
	v.finds("a dropped space", "", near(1, ask("t")))
	v.put(space, map[string][]*searchv1alpha1.PartVector{"a": parts([]float32{1, 1})})
	r := near(1, ask("t"))
	r.Vector = []float32{1, 1}
	v.finds("the name again", "a:1", r)
}

// A driver that is opened with the approximate index over vectors that are there makes it, and its answers hold the walls: a filter that
// admits few of very many still gives as many as asked.
func TestTheApproximateIndexOverDataThatIsThere(t *testing.T) {
	server := vectorDSN(t)
	schema := randomName("test_")
	plain := &vectors{t: t, d: vectorDriver(t, server, schema, false)}
	space := textSpace("model")
	var cs []*searchv1alpha1.Change
	of := map[string][]*searchv1alpha1.PartVector{}
	for i := range 900 {
		id, k := fmt.Sprintf("d%04d", i), "common"
		if i%100 == 99 { // the farthest ones
			k = "rare"
		}
		cs = append(cs, putDoc(id, "t", int64(i), k))
		of[id] = parts(at(float64(i) / 1000))
	}
	plain.apply(cs...)
	plain.put(space, of)

	d, err := postgres.Open(t.Context(), postgres.Options{Settings: postgres.Settings{DSN: server}, PGSchema: schema, Schema: kitSchema(t), ApproximateVectors: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	v := &vectors{t: t, d: d}
	// So few documents are compared exactly, index or not.
	first := &searchv1alpha1.NearestRequest{Query: ask("t"), Space: space, Vector: at(0), Limit: 3}
	if got, a := v.nearest(first); got != "d0000:1 d0001:1 d0002:1" || a.GetApproximate() {
		t.Errorf("few documents: %q, approximate %v", got, a.GetApproximate())
	}
	d.AlwaysAskTheIndex()
	x, err := pgx.Connect(t.Context(), server)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = x.Close(context.Background()) }()
	var indexes int
	if err := x.QueryRow(t.Context(), `select count(*) from pg_indexes where schemaname = $1 and indexdef like '%hnsw%'`, schema).Scan(&indexes); err != nil || indexes != 1 {
		t.Fatalf("%d approximate indexes, %v", indexes, err)
	}
	r := &searchv1alpha1.NearestRequest{Query: ask("t"), Space: space, Vector: at(0), Limit: 3}
	if got, a := v.nearest(r); got != "d0000:1 d0001:1 d0002:1" || !a.GetApproximate() {
		t.Errorf("the nearest: %q, approximate %v", got, a.GetApproximate())
	}
	r.Query = ask("t", isKind("rare"))
	r.Limit = 5
	v.finds("five of a few", "d0099:1 d0199:1 d0299:1 d0399:1 d0499:1", r)
	r.Query = ask("nobody")
	v.finds("none of any", "", r)
}
