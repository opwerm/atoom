package postgres_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"atoom.id/largefile/keep"
	"atoom.id/largefile/postgres"
)

// Many starts at once: each ends with the tables there and no error.
func TestMigrateAtOnce(t *testing.T) {
	pool := newPool(t, nil)
	for range 3 {
		schema := schemaName(t, pool)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if err := postgres.Migrate(context.Background(), pool, schema); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if err := postgres.Check(context.Background(), pool, schema); err != nil {
			t.Fatal(err)
		}
		s := stateOf(t, pool, schema)
		if n := scalar[int](t, s, `SELECT count(*) FROM $s.versions`); n != 1 {
			t.Fatalf("%d rows of versions, want 1", n)
		}
	}
}

func TestOtherTablesAreRefused(t *testing.T) {
	ctx := context.Background()
	pool := newPool(t, nil)
	refused := func(t *testing.T, schema string, want error) {
		t.Helper()
		is(t, postgres.Check(ctx, pool, schema), want)
		if errors.Is(want, postgres.ErrOlder) {
			return
		}
		is(t, postgres.Migrate(ctx, pool, schema), want)
	}
	made := func(t *testing.T, sql ...string) *state {
		t.Helper()
		s := &state{pool: pool, schema: schemaName(t, pool)}
		s.sql(t, `CREATE SCHEMA "`+s.schema+`"`)
		for _, x := range sql {
			s.sql(t, x)
		}
		return s
	}
	t.Run("no schema", func(t *testing.T) { refused(t, schemaName(t, pool), postgres.ErrOlder) })
	t.Run("an empty schema", func(t *testing.T) { refused(t, made(t).schema, postgres.ErrOlder) })
	t.Run("another's table beside none of ours", func(t *testing.T) {
		refused(t, made(t, `CREATE TABLE $s.other (a int)`).schema, postgres.ErrOlder)
	})
	t.Run("a table of ours without versions", func(t *testing.T) {
		refused(t, made(t, `CREATE TABLE $s.marks (a int)`).schema, postgres.ErrForeign)
	})
	t.Run("another's versions", func(t *testing.T) {
		refused(t, made(t, `CREATE TABLE $s.versions (name text)`).schema, postgres.ErrForeign)
	})
	t.Run("an empty versions", func(t *testing.T) {
		refused(t, made(t, `CREATE TABLE $s.versions (version integer)`).schema, postgres.ErrForeign)
	})
	t.Run("a table gone", func(t *testing.T) {
		s := newState(t)
		s.sql(t, `DROP TABLE $s.gate`)
		refused(t, s.schema, postgres.ErrForeign)
	})
	t.Run("a later version", func(t *testing.T) {
		s := newState(t)
		s.sql(t, `INSERT INTO $s.versions (version) VALUES (2)`)
		refused(t, s.schema, postgres.ErrNewer)
	})
}

func TestTheSettingsOfTheServer(t *testing.T) {
	for _, c := range []struct {
		fsync    string
		recovery bool
		encoding string
		want     error
	}{
		{"on", false, "UTF8", nil},
		{"off", false, "UTF8", postgres.ErrFsync},
		{"on", true, "UTF8", postgres.ErrStandby},
		{"on", false, "SQL_ASCII", postgres.ErrEncoding},
	} {
		if err := postgres.CheckServer(c.fsync, c.recovery, c.encoding); !errors.Is(err, c.want) {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

func TestAnotherEncodingIsRefused(t *testing.T) {
	ctx := context.Background()
	s := &state{pool: newPool(t, nil)}
	db := schemaName(t, s.pool) + "_ascii"
	s.sql(t, `CREATE DATABASE "`+db+`" ENCODING 'SQL_ASCII' LOCALE 'C' TEMPLATE template0`)
	t.Cleanup(func() { _, _ = s.pool.Exec(context.Background(), `DROP DATABASE "`+db+`" WITH (FORCE)`) })
	cfg := s.pool.Config()
	cfg.ConnConfig.Database = db
	other, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	is(t, postgres.Migrate(ctx, other, "atoom_lf"), postgres.ErrEncoding)
}

// The script makes what Migrate makes, and Migrate then finds nothing to do.
func TestScript(t *testing.T) {
	ctx := context.Background()
	s := &state{pool: newPool(t, nil)}
	s.schema = schemaName(t, s.pool)
	script, err := postgres.Script(s.schema, 0)
	if err != nil {
		t.Fatal(err)
	}
	s.sql(t, script)
	if err := postgres.Check(ctx, s.pool, s.schema); err != nil {
		t.Fatal(err)
	}
	if err := postgres.Migrate(ctx, s.pool, s.schema); err != nil {
		t.Fatal(err)
	}
	if got, err := postgres.Script(s.schema, 1); err != nil || got != "" {
		t.Fatalf("from the newest version: %q, %v", got, err)
	}
	if _, err := postgres.Script(s.schema, 2); err == nil {
		t.Fatal("a version that this build does not know was taken")
	}
	if _, err := postgres.Script(`x"; DROP`, 0); err == nil {
		t.Fatal("a wrong schema name was taken")
	}
}

// shape is what the tables of a schema are: columns, constraints and indexes, without the schema's name.
func shape(t *testing.T, s *state) []string {
	t.Helper()
	rows, err := s.pool.Query(context.Background(), `
		SELECT c.relname || ' ' || a.attnum || ' ' || a.attname || ' ' || format_type(a.atttypid, a.atttypmod) || ' ' || a.attnotnull || ' ' ||
				coalesce(pg_get_expr(d.adbin, d.adrelid), '') || ' ' || coalesce(co.collname, '')
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_attribute a ON a.attrelid = c.oid
			LEFT JOIN pg_attrdef d ON d.adrelid = c.oid AND d.adnum = a.attnum LEFT JOIN pg_collation co ON co.oid = a.attcollation
			WHERE n.nspname = $1 AND c.relkind = 'r' AND a.attnum > 0 AND NOT a.attisdropped
		UNION ALL SELECT c.relname || ' ' || pg_get_constraintdef(k.oid)
			FROM pg_constraint k JOIN pg_class c ON c.oid = k.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1
		UNION ALL SELECT replace(indexdef, $1 || '.', '') FROM pg_indexes WHERE schemaname = $1
		ORDER BY 1`, s.schema)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	for i := range out {
		out[i] = strings.ReplaceAll(out[i], s.schema+".", "")
	}
	return out
}

// content is every row of every table, but when versions were applied.
func content(t *testing.T, s *state) []string {
	t.Helper()
	var out []string
	for _, table := range []string{"gate", "stores", "files", "marks", "versions"} {
		sel := "x::text"
		if table == "versions" {
			sel = "x.version::text"
		}
		rows, err := s.pool.Query(context.Background(), s.q(`SELECT '`+table+` ' || `+sel+` FROM $s.`+table+` x ORDER BY 1`))
		if err != nil {
			t.Fatal(err)
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, got...)
	}
	return out
}

// Each released version has a testdata/v<n>.sql: its tables and rows in every state. Migrated to the newest they keep every row,
// have the tables of a fresh schema, and are read by this build.
func TestMigrateEachReleasedVersion(t *testing.T) {
	ctx := context.Background()
	fresh := newState(t)
	dumps, err := filepath.Glob("testdata/v*.sql")
	if err != nil || len(dumps) == 0 {
		t.Fatal(dumps, err)
	}
	for _, name := range dumps {
		t.Run(name, func(t *testing.T) {
			dump, err := os.ReadFile(filepath.Clean(name))
			if err != nil {
				t.Fatal(err)
			}
			s := stateOf(t, fresh.pool, schemaName(t, fresh.pool))
			s.sql(t, "CREATE SCHEMA "+s.schema+"; BEGIN; SET LOCAL search_path TO "+s.schema+";"+string(dump)+"; COMMIT")
			before := content(t, s)
			if err := postgres.Migrate(ctx, s.pool, s.schema); err != nil {
				t.Fatal(err)
			}
			if got := content(t, s); !slices.Equal(got, before) {
				t.Errorf("the rows changed:\n%s\nwere:\n%s", strings.Join(got, "\n"), strings.Join(before, "\n"))
			}
			if got, want := shape(t, s), shape(t, fresh); !slices.Equal(got, want) {
				t.Errorf("the tables differ from fresh ones:\n%s\nfresh:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			reserved, err := s.Reserved(ctx, keep.Cursor{}, 10)
			if err != nil || len(reserved) != 2 || reserved[0].Name != "reserved/old" {
				t.Errorf("the reserved names: %v, %v", reserved, err)
			}
			open, err := s.Unfinished(ctx, "house", keep.Cursor{}, 10)
			if want := []string{"recorded/bad", "recorded/missing", "recorded/look"}; err != nil || !slices.Equal(kept(open), want) {
				t.Errorf("unfinished: %v, %v", kept(open), err)
			}
			due, err := s.Due(ctx, "house", time.Now(), keep.Cursor{}, 10)
			want := []string{"recorded/unread", "recorded/found", "recorded/look"}
			if err != nil || !slices.Equal(kept(due), want) {
				t.Errorf("due: %v, %v", kept(due), err)
			}
			if err := s.AddStore(ctx, "vault"); err != nil {
				t.Errorf("the store that was filling: %v", err)
			}
			if n := scalar[int](t, s, `SELECT count(*) FROM $s.marks WHERE store = 'vault'`); n != 5 {
				t.Errorf("%d marks in the filled store, want 5", n)
			}
		})
	}
}
