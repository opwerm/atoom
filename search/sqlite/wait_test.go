package sqlite_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"connectrpc.com/connect"

	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
)

// TestAWriteWaitsForAnEraseNoLongerThanItsDeadline holds a query open, so that Erase cannot end, and writes beside it.
func TestAWriteWaitsForAnEraseNoLongerThanItsDeadline(t *testing.T) {
	d, path := newDriver(t)
	apply(t, d, "s", "here", document("a", "t", "v", "alpha"))
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	reader, err := db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := reader.QueryRowContext(t.Context(), `select count(*) from doc`).Scan(&n); err != nil {
		t.Fatal(err)
	}

	erasing, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	erased := make(chan error, 1)
	go func() {
		_, err := d.Erase(erasing, connect.NewRequest(&searchv1alpha1.EraseRequest{}))
		erased <- err
	}()
	time.Sleep(time.Second) // Erase has its turn, and waits for the query

	short, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	began := time.Now()
	_, err = d.Apply(short, connect.NewRequest(&searchv1alpha1.ApplyRequest{
		Scope: "s", ExpectRevision: 1, NextState: []byte("late"), Changes: []*searchv1alpha1.Change{document("b", "t", "v", "beta")},
	}))
	if took := time.Since(began); connect.CodeOf(err) != connect.CodeDeadlineExceeded || took > 2*time.Second {
		t.Errorf("a write beside an Erase: %v after %v", err, took)
	}

	if err := reader.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-erased; err != nil {
		t.Errorf("Erase: %v", err)
	}
	c, err := d.GetCursor(t.Context(), connect.NewRequest(&searchv1alpha1.GetCursorRequest{Scope: "s"}))
	if err != nil || c.Msg.GetCursor().GetRevision() != 1 || string(c.Msg.GetCursor().GetState()) != "here" {
		t.Errorf("the write that was too late left the cursor %v, %v", c, err)
	}
}
