package postgres_test

// The tests run against a real PostgreSQL, in a container that tools/scripts/conformance-store.sh starts; it sets ATOOM_POSTGRES_DSN.
// Without the variable they skip and say so; ATOOM_REQUIRE_POSTGRES=1 turns the skip into a failure (CI sets it on Linux). A skip is
// not a pass. Each test has a schema of its own.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"atoom.id/blob/copies"
	"atoom.id/largefile"
	"atoom.id/largefile/keep"
	"atoom.id/largefile/postgres"
)

var schemaSeq atomic.Int64

func dsn(t *testing.T) string {
	t.Helper()
	s := os.Getenv("ATOOM_POSTGRES_DSN")
	if s == "" {
		if os.Getenv("ATOOM_REQUIRE_POSTGRES") != "" {
			t.Fatal("ATOOM_POSTGRES_DSN is not set and the run is required to use PostgreSQL (tools/scripts/conformance-store.sh)")
		}
		t.Skip("SKIP: ATOOM_POSTGRES_DSN is not set (PostgreSQL runs in tools/scripts/conformance-store.sh)")
	}
	return s
}

// newPool is a pool of the test server; params are settings of every session.
func newPool(t *testing.T, params map[string]string) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(dsn(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 12
	for k, v := range params {
		cfg.ConnConfig.RuntimeParams[k] = v
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// state is a DB in a schema of its own, dropped at the end.
type state struct {
	*postgres.DB
	pool   *pgxpool.Pool
	schema string
}

func schemaName(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	schema := fmt.Sprintf("atoom_lf_%d_%d", os.Getpid(), schemaSeq.Add(1))
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS "`+schema+`" CASCADE`) })
	return schema
}

// newState migrates a schema of its own and adds the stores.
func newState(t *testing.T, stores ...string) *state {
	t.Helper()
	return newStateOn(t, newPool(t, nil), stores...)
}

func newStateOn(t *testing.T, pool *pgxpool.Pool, stores ...string) *state {
	t.Helper()
	ctx := context.Background()
	schema := schemaName(t, pool)
	if err := postgres.Migrate(ctx, pool, schema); err != nil {
		t.Fatal(err)
	}
	s := stateOf(t, pool, schema)
	for _, name := range stores {
		if err := s.AddStore(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func stateOf(t *testing.T, pool *pgxpool.Pool, schema string) *state {
	t.Helper()
	db, err := postgres.New(postgres.Options{Pool: pool, Schema: schema})
	if err != nil {
		t.Fatal(err)
	}
	return &state{DB: db, pool: pool, schema: schema}
}

// q names the tables of the schema in a statement of a test: $s.files.
func (s *state) q(sql string) string { return strings.ReplaceAll(sql, "$s.", `"`+s.schema+`".`) }

func (s *state) sql(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := s.pool.Exec(context.Background(), s.q(sql), args...); err != nil {
		t.Fatal(err)
	}
}

func scalar[T any](t *testing.T, s *state, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := s.pool.QueryRow(context.Background(), s.q(sql), args...).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// file is a file whose name is name and whose bytes are content, in pieces of 4 bytes.
func file(name, content string) keep.File {
	h := largefile.NewHasher(4)
	_, _ = h.Write([]byte(content))
	return keep.File{Path: name, Sums: h.Sum()}
}

func names(prefix string, n int) []keep.File {
	out := make([]keep.File, n)
	for i := range out {
		name := fmt.Sprintf("%s%05d", prefix, i)
		out[i] = file(name, name)
	}
	return out
}

// inTx runs fn in a transaction of the host, committed when fn has no error.
func (s *state) inTx(fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(context.Background(), s.pool, fn)
}

func (s *state) record(t *testing.T, store string, files ...keep.File) {
	t.Helper()
	if err := s.inTx(func(tx pgx.Tx) error { return s.Record(context.Background(), tx, store, files...) }); err != nil {
		t.Fatal(err)
	}
}

func (s *state) reserve(f keep.File) error {
	return s.inTx(func(tx pgx.Tx) error { return s.Reserve(context.Background(), tx, f) })
}

func (s *state) mark(t *testing.T, store, name string) keep.Kept {
	t.Helper()
	k, err := s.Mark(context.Background(), store, name)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// put writes a finding with the rev that the mark has now.
func (s *state) put(t *testing.T, store, name string, m copies.Mark) {
	t.Helper()
	ok, err := s.PutMark(context.Background(), store, name, m, s.mark(t, store, name).Rev)
	if err != nil || !ok {
		t.Fatalf("PutMark: %v, %v", ok, err)
	}
}

// bad and missing are findings about a copy that was put an hour ago.
func bad() copies.Mark { return copies.Mark{Put: time.Now().Add(-time.Hour), Bad: true} }

func missing() copies.Mark {
	return copies.Mark{Put: time.Now().Add(-time.Hour), Bad: true, Missing: true}
}

func good(found time.Time) copies.Mark {
	return copies.Mark{Put: found.Add(-time.Hour), Found: found}
}

func kept(list []keep.Kept) []string {
	out := []string{}
	for _, k := range list {
		out = append(out, k.Name)
	}
	return out
}

func is(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}
