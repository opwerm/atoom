package postgres_test

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"atoom.id/largefile/keep"
	"atoom.id/largefile/postgres"
)

// The fill and a host's transaction that writes two of its batch in another order may deadlock: AddStore tries again.
func TestAddStoreAfterADeadlock(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house")
	s.record(t, "house", file("a", "a"), file("m", "m"))
	s.sql(t, `INSERT INTO $s.stores (name) VALUES ('vault')`) // AddStore committed its first step
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.Adopt(ctx, tx, "house", 0, []keep.File{file("m", "m")}); err != nil {
		t.Fatal(err)
	}
	added := make(chan error, 1)
	go func() { added <- s.AddStore(ctx, "vault") }()
	// The fill has a mark of a and waits for that of m.
	for start := time.Now(); scalar[int](t, s, `SELECT count(*) FROM pg_stat_activity
		WHERE wait_event_type = 'Lock' AND query LIKE '%' || $1 || '%'`, s.schema) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("AddStore does not wait")
		}
	}
	// The host asks for a: a cycle, which the server ends at the one that waited first.
	if err := s.Adopt(ctx, tx, "house", 0, []keep.File{file("a", "a")}); err != nil {
		t.Fatal("the host:", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-added; err != nil {
		t.Fatal(err)
	}
	oneEach(t, s)
}

// oneEach requires a mark of every recorded file in every store, and no other.
func oneEach(t *testing.T, s *state) {
	t.Helper()
	without := scalar[int](t, s, `SELECT count(*) FROM $s.files f CROSS JOIN $s.stores s
		WHERE f.state = 'recorded' AND NOT EXISTS (SELECT 1 FROM $s.marks m WHERE m.name = f.name AND m.store = s.name)`)
	marks := scalar[int](t, s, `SELECT count(*) FROM $s.marks`)
	want := scalar[int](t, s, `SELECT count(*) FROM $s.files f CROSS JOIN $s.stores s WHERE f.state = 'recorded'`)
	if without != 0 || marks != want {
		t.Fatalf("%d files without a mark in a store; %d marks, want %d", without, marks, want)
	}
}

// AddStore is killed while it fills, and goes on where it came to, while files are recorded.
func TestAStoreIsAddedWhileFilesCome(t *testing.T) {
	ctx := context.Background()
	if schema := os.Getenv("ATOOM_KILLED_SCHEMA"); schema != "" {
		s := stateOf(t, newPool(t, nil), schema)
		batches := 0
		s.FillIn(10, func() {
			if batches++; batches == 3 {
				kill()
			}
		})
		t.Fatal(s.AddStore(ctx, "vault"))
	}
	s := newState(t, "house")
	s.record(t, "house", names("old/", 200)...)
	if err := s.reserve(file("reserved", "r")); err != nil {
		t.Fatal(err)
	}
	killed(t, s.schema)
	if n := scalar[int](t, s, `SELECT count(*) FROM $s.marks WHERE store = 'vault'`); n != 30 {
		t.Fatalf("%d marks after the kill, want the 30 of three batches", n)
	}
	if to := scalar[string](t, s, `SELECT filled_to FROM $s.stores WHERE name = 'vault' AND filled_at IS NULL`); to != "old/00029" {
		t.Fatalf("filled to %q", to)
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for i := 0; i < 20 || !stop.Load(); i++ {
				// Names before, among and after those that are being filled.
				name := fmt.Sprintf("%s/%d-%d", []string{"a", "old", "z"}[i%3], w, i)
				if err := s.inTx(func(tx pgx.Tx) error { return s.Record(ctx, tx, "house", file(name, name)) }); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	// Two starts at once.
	var fills sync.WaitGroup
	for range 2 {
		fills.Go(func() {
			other := stateOf(t, s.pool, s.schema)
			other.FillIn(10, func() {})
			ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
			defer cancel()
			if err := other.AddStore(ctx, "vault"); err != nil {
				t.Error(err)
			}
		})
	}
	fills.Wait()
	stop.Store(true)
	wg.Wait()
	oneEach(t, s)
	if !scalar[bool](t, s, `SELECT filled_at IS NOT NULL FROM $s.stores WHERE name = 'vault'`) {
		t.Fatal("not filled")
	}
}

// A transaction that recorded before the store was there has made no mark for it: AddStore waits for its end, and fills it.
func TestAStoreWaitsForARecordingTransaction(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house")
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.Record(ctx, tx, "house", file("a", "a")); err != nil {
		t.Fatal(err)
	}
	added := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		added <- s.AddStore(ctx, "vault")
	}()
	select {
	case err := <-added:
		t.Errorf("AddStore did not wait: %v", err)
		added <- err
	case <-time.After(500 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-added; err != nil {
		t.Fatal(err)
	}
	oneEach(t, s)
}

func TestOldestMissingIn(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house", "vault")
	oldest := func(want string, stores ...string) {
		t.Helper()
		got, err := s.OldestMissingIn(ctx, stores...)
		if err != nil {
			t.Fatal(err)
		}
		var at time.Time
		if want != "" {
			at = s.mark(t, "house", want).Recorded
		}
		if !got.Equal(at) {
			t.Fatalf("in %v: %v, want that of %q, %v", stores, got, want, at)
		}
	}
	oldest("", "house", "vault")
	for _, n := range []string{"a", "b", "c"} {
		s.record(t, "house", file(n, n))
	}
	oldest("", "house")
	oldest("a", "vault")
	oldest("a", "house", "vault", "vault")
	s.put(t, "vault", "a", good(time.Now()))
	oldest("b", "vault")
	s.put(t, "house", "a", good(time.Now()))
	if err := s.Look(ctx, "house", "a"); err != nil {
		t.Fatal(err)
	}
	oldest("", "house") // a copy to look at is still good
	s.put(t, "house", "c", bad())
	oldest("c", "house")
	oldest("b", "house", "vault")
	_, err := s.OldestMissingIn(ctx, "house", "cellar")
	is(t, err, postgres.ErrNoStore)
	if _, err := s.OldestMissingIn(ctx); err == nil {
		t.Fatal("no store was taken")
	}
}
