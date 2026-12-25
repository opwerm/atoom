package engine

import (
	"context"
	"fmt"
	"iter"
	"log/slog"
	"math"
	"runtime"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	"atoom.id/search"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
)

// taken is a database that keeps nothing: it takes the statements of a write and looks at the heap when a document begins.
type taken struct {
	Database
	live []uint64 // the bytes that live on the heap, as each document is inserted
}

func (d *taken) Write(_ context.Context, statements iter.Seq2[Statement, error]) (counts []int64, _ error) {
	for s, err := range statements {
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(s.SQL, "insert into doc(") {
			runtime.GC()
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			d.live = append(d.live, m.HeapAlloc)
		}
		counts = append(counts, 1)
	}
	return counts, nil
}

// The bound of a request holds an Apply of several documents, taken together; one document alone is accepted whatever it writes.
func TestOneDocumentAloneIsAccepted(t *testing.T) {
	schema, err := search.NewSchema(&searchv1alpha1.Declaration{Languages: []string{"en"},
		Fields: []*searchv1alpha1.FieldDeclaration{{Name: "label", Type: searchv1alpha1.FieldType_FIELD_TYPE_TEXT, Many: true}}})
	if err != nil {
		t.Fatal(err)
	}
	w, err := OpenWords(schema, "")
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{db: &taken{}, x: SQLite(), schema: schema, words: w, log: slog.Default()}
	put := func(id string) *searchv1alpha1.Change {
		return &searchv1alpha1.Change{Kind: &searchv1alpha1.Change_Put{Put: &searchv1alpha1.Document{Id: id, Tenant: "t",
			Parts: []*searchv1alpha1.Part{{Name: "page", Text: "one two three four five"}}}}}
	}
	removal := &searchv1alpha1.Change{Kind: &searchv1alpha1.Change_RemoveId{RemoveId: "gone"}}
	set := func(id string) *searchv1alpha1.Change {
		return &searchv1alpha1.Change{Kind: &searchv1alpha1.Change_Set{Set: &searchv1alpha1.FieldUpdate{Id: id, Fields: map[string]*searchv1alpha1.FieldValue{
			"label": {Values: []*searchv1alpha1.Value{{Kind: &searchv1alpha1.Value_Text{Text: "ab"}}, {Kind: &searchv1alpha1.Value_Text{Text: "cd"}}}}}}}}
	}
	// A document counts 409 bytes: 256 for its one place; five words of 19 letters, and their five base forms of 34 bytes with the
	// mark of the language, with 10 bytes more for each. A set of two values of 2 letters counts 260.
	const one, fields = 409, 260
	for _, c := range []struct {
		bound   int
		changes []*searchv1alpha1.Change
		refused bool
	}{
		{1, []*searchv1alpha1.Change{put("a")}, false},
		{1, []*searchv1alpha1.Change{removal, put("a"), put("a")}, false}, // the puts of one id are one document
		{1, []*searchv1alpha1.Change{set("a"), set("a")}, false},
		{2 * one, []*searchv1alpha1.Change{put("a"), put("b")}, false},
		{2*one - 1, []*searchv1alpha1.Change{put("a"), put("b")}, true}, // each is within it, both are not
		{2 * fields, []*searchv1alpha1.Change{set("a"), set("b")}, false},
		{2*fields - 1, []*searchv1alpha1.Change{set("a"), set("b")}, true},
		{one + fields, []*searchv1alpha1.Change{put("a"), set("b")}, false},
		{one + fields - 1, []*searchv1alpha1.Change{put("a"), set("b")}, true},
		{1, []*searchv1alpha1.Change{put("a"), put("b")}, true},
	} {
		s.requestBytes = c.bound
		_, err := s.Apply(t.Context(), connect.NewRequest(&searchv1alpha1.ApplyRequest{Scope: "s", NextState: []byte("x"), Changes: c.changes}))
		if path, _ := refusal.FieldPath(err); (err != nil) != c.refused || c.refused && (connect.CodeOf(err) != connect.CodeInvalidArgument || path != "changes") {
			t.Errorf("a bound of %d bytes, %d changes: %v", c.bound, len(c.changes), err)
		}
	}
}

// An Apply holds the places of one document at a time, not of the whole request: each of these documents of some 360 KB becomes tens of
// MiB of words beside its places, and the last is made with no more on the heap than the first.
func TestAnApplyHoldsOneDocumentAtATime(t *testing.T) {
	schema, err := search.NewSchema(&searchv1alpha1.Declaration{Languages: []string{"en"}})
	if err != nil {
		t.Fatal(err)
	}
	w, err := OpenWords(schema, "")
	if err != nil {
		t.Fatal(err)
	}
	db := &taken{}
	s := &Service{db: db, x: SQLite(), schema: schema, words: w, log: slog.Default(), requestBytes: math.MaxInt}
	var text strings.Builder
	for i := range 4000 {
		fmt.Fprintf(&text, "q%dz k%dz ", i, i)
	}
	text.WriteString(strings.Repeat("a ", 255*600))
	var changes []*searchv1alpha1.Change
	for i := range 6 {
		changes = append(changes, &searchv1alpha1.Change{Kind: &searchv1alpha1.Change_Put{Put: &searchv1alpha1.Document{Id: fmt.Sprint(i), Tenant: "t",
			Parts: []*searchv1alpha1.Part{{Name: "page", Text: text.String()}}}}})
	}
	if _, err := s.Apply(t.Context(), connect.NewRequest(&searchv1alpha1.ApplyRequest{Scope: "s", NextState: []byte("x"), Changes: changes})); err != nil {
		t.Fatal(err)
	}
	if len(db.live) != 6 {
		t.Fatal(len(db.live), "documents")
	}
	if first, last := db.live[0], db.live[5]; last > first+64<<20 {
		t.Errorf("the heap holds %d MiB at the first document and %d MiB at the last", first>>20, last>>20)
	}
}
