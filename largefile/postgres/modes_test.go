package postgres_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"atoom.id/blob/copies"
	"atoom.id/largefile/keep"
	"atoom.id/largefile/postgres"
)

// The pool is the host's, and so is the way pgx sends a statement: a host behind a connection pooler uses the ones that prepare
// nothing. Every call works in each of them.
func TestEveryCallInEveryModeOfPgx(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []pgx.QueryExecMode{
		pgx.QueryExecModeCacheStatement, pgx.QueryExecModeCacheDescribe, pgx.QueryExecModeDescribeExec, pgx.QueryExecModeExec,
		pgx.QueryExecModeSimpleProtocol,
	} {
		t.Run(mode.String(), func(t *testing.T) {
			cfg, err := pgxpool.ParseConfig(dsn(t))
			if err != nil {
				t.Fatal(err)
			}
			cfg.ConnConfig.DefaultQueryExecMode = mode
			pool, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(pool.Close)
			schema := schemaName(t, newPool(t, nil))
			step := func(what string, err error) {
				t.Helper()
				if err != nil {
					t.Fatalf("%s: %v", what, err)
				}
			}
			step("Migrate", postgres.Migrate(ctx, pool, schema))
			step("Check", postgres.Check(ctx, pool, schema))
			s := stateOf(t, pool, schema)
			step("AddStore", s.AddStore(ctx, "house"))
			f := file("f", "0123456789")
			step("Reserve", s.reserve(f))
			reserved, err := s.Reserved(ctx, keep.Cursor{}, 5)
			step("Reserved", err)
			step("Record", s.inTx(func(tx pgx.Tx) error { return s.Record(ctx, tx, "house", f) }))
			step("Adopt", s.inTx(func(tx pgx.Tx) error {
				return s.Adopt(ctx, tx, "house", 100*time.Hour, []keep.File{file("g", "g")})
			}))
			var there *keep.RecordedError
			if err := s.reserve(f); !errors.As(err, &there) {
				t.Fatal("Reserve again:", err)
			}
			_, err = s.Unfinished(ctx, "house", keep.Cursor{}, 5)
			step("Unfinished", err)
			_, err = s.Due(ctx, "house", time.Now(), keep.Cursor{}, 5)
			step("Due", err)
			page, err := s.Between(ctx, "house", "", "z", 5)
			step("Between", err)
			all, err := s.Between(ctx, "house", "", "", 5)
			step("Between without an end", err)
			got, good, err := s.File(ctx, "f")
			step("File", err)
			k, err := s.Mark(ctx, "house", "f")
			step("Mark", err)
			ok, err := s.PutMark(ctx, "house", "f", copies.Mark{Name: "f", Put: time.Now(), Bad: true}, k.Rev)
			step("PutMark", err)
			step("Look", s.Look(ctx, "house", "f"))
			k, err = s.Mark(ctx, "house", "f")
			step("Mark", err)
			permitted, err := s.Permit(ctx, "house", "f", k.Rev, [16]byte{1, 2, 3})
			step("Permit", err)
			step("Answered", s.Answered(ctx, "house", "f", [16]byte{1, 2, 3}, true))
			k, err = s.Mark(ctx, "house", "f")
			step("Mark", err)
			set, err := s.SetListing(ctx, "house", "", "here", 3)
			step("SetListing", err)
			position, unknown, err := s.Listing(ctx, "house")
			step("Listing", err)
			known, err := s.Known(ctx, []string{"f", "nobody"})
			step("Known", err)
			_, err = s.OldestMissingIn(ctx, "house")
			step("OldestMissingIn", err)
			step("Reserve h", s.reserve(file("h", "h")))
			freed, err := s.GiveUp(ctx, "h")
			step("GiveUp", err)

			switch {
			case len(reserved) != 1 || len(page) != 2 || len(all) != 2 || !slices.Equal(good, []string{"house"}):
				t.Error("what was read", len(reserved), len(page), len(all), good)
			case got.SHA256 != f.SHA256 || !slices.Equal(got.Pieces, f.Pieces):
				t.Error("the file")
			case !ok || !permitted || !k.Mark.Missing || k.Wait != 0:
				t.Errorf("the mark: written %v, permitted %v, then %+v, wait %v", ok, permitted, k.Mark, k.Wait)
			case !set || position != "here" || unknown != 3 || !slices.Equal(known, []string{"f"}) || !freed:
				t.Error("the listing, the names or the reserved one", set, position, unknown, known, freed)
			}
		})
	}
}
