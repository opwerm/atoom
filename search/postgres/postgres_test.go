package postgres_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"

	"atoom.id/search"
	"atoom.id/search/conformance"
	"atoom.id/search/postgres"
	"atoom.id/search/words"
)

// dsn is the server of the tests: ATOOM_POSTGRES_DSN, a throwaway one whose role may do everything (conformance.sh starts one).
func dsn(t testing.TB) string {
	t.Helper()
	s := os.Getenv("ATOOM_POSTGRES_DSN")
	if s == "" {
		if os.Getenv("ATOOM_REQUIRE_POSTGRES") != "" {
			t.Fatal("ATOOM_POSTGRES_DSN names no server and the run is required to use one")
		}
		t.Skip("ATOOM_POSTGRES_DSN names no server")
	}
	return s
}

func kitSchema(t testing.TB) *search.Schema {
	t.Helper()
	s, err := search.ParseDeclaration(conformance.Declaration())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func openSchema(t testing.TB, name string, s *search.Schema) (*postgres.Driver, error) {
	t.Helper()
	w, err := words.New(words.Options{Languages: s.Languages()})
	if err != nil {
		t.Fatal(err)
	}
	return postgres.Open(t.Context(), postgres.Options{Settings: postgres.Settings{DSN: dsn(t)}, PGSchema: name, Schema: s, Words: w})
}

// dial connects as the role of the tests.
func dial(t testing.TB) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(t.Context(), dsn(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(t.Context()) })
	return c
}

func newDriver(t testing.TB) (*postgres.Driver, string) {
	t.Helper()
	var b [6]byte
	_, _ = rand.Read(b[:])
	name := "test_" + hex.EncodeToString(b[:])
	d, err := openSchema(t, name, kitSchema(t))
	if err != nil {
		t.Fatal(err)
	}
	c, err := pgx.Connect(t.Context(), dsn(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		d.Close()
		ctx := context.Background()
		if _, err := c.Exec(ctx, "drop schema "+name+" cascade"); err != nil {
			t.Error(err)
		}
		_ = c.Close(ctx)
	})
	return d, name
}

func TestConformance(t *testing.T) {
	d, _ := newDriver(t)
	wp, w := d.WriteHandler()
	rp, r := d.ReadHandler()
	c, stop := conformance.InProcess(wp, w, rp, r)
	defer stop()
	for _, r := range conformance.Run(t.Context(), c, conformance.Options{}) {
		t.Run(r.Name, func(t *testing.T) {
			t.Log(r.Note)
			if r.Err != nil || r.Skipped != "" {
				t.Error(r.Skipped, r.Err)
			}
		})
	}
}
