package postgres_test

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// The server is killed and started again: what was acknowledged is there, also from sessions that do not commit synchronously by
// themselves.
func TestAcknowledgedIsThereAfterACrash(t *testing.T) {
	container := os.Getenv("ATOOM_POSTGRES_CONTAINER")
	if container == "" {
		t.Skip("SKIP: ATOOM_POSTGRES_CONTAINER is not set (tools/scripts/conformance-store.sh runs this test on its container)")
	}
	ctx := context.Background()
	s := newStateOn(t, newPool(t, map[string]string{"synchronous_commit": "off"}), "house")
	files := names("c/", 100)
	for i, f := range files {
		if err := s.reserve(f); err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			s.record(t, "house", f)
		}
	}
	if err := s.AddStore(ctx, "vault"); err != nil {
		t.Fatal(err)
	}
	s.put(t, "house", "c/00000", bad())
	if ok, err := s.Permit(ctx, "house", "c/00000", s.mark(t, "house", "c/00000").Rev, [16]byte{1}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	for _, args := range [][]string{{"kill", "--signal", "KILL", container}, {"start", container}} {
		if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil { //nolint:gosec // the test's own container
			t.Fatalf("docker %v: %v: %s", args, err, out)
		}
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		// A query and not a ping: the pool may still hold connections of the server that was killed.
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { _, err := tx.Exec(ctx, `SELECT 1`); return err })
		cancel()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the server did not come back: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	s.pool.Reset()
	for sql, want := range map[string]int{
		`SELECT count(*) FROM $s.files WHERE state = 'recorded'`:            50,
		`SELECT count(*) FROM $s.files WHERE state = 'reserved'`:            50,
		`SELECT count(*) FROM $s.marks`:                                     100,
		`SELECT count(*) FROM $s.marks WHERE delete_id IS NOT NULL AND bad`: 1,
		`SELECT count(*) FROM $s.stores WHERE filled_at IS NOT NULL`:        2,
	} {
		if got := scalar[int](t, s, sql); got != want {
			t.Errorf("%s: %d, want %d", sql, got, want)
		}
	}
}
