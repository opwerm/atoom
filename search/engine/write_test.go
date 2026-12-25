package engine

import (
	"context"
	"fmt"
	"iter"
	"log/slog"
	"runtime"
	"strings"
	"testing"

	"connectrpc.com/connect"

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
	s := &Service{db: db, x: SQLite(), schema: schema, words: w, log: slog.Default()}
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
