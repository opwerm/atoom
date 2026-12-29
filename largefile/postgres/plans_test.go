package postgres_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"atoom.id/largefile/keep"
)

// A round with nothing to do reads an index and finds nothing, and no reading statement reads a whole table. The plans are those
// made for any value of the parameters, which is what a prepared statement may come to use.
func TestARoundWithNothingToDo(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house", "vault")
	for i := range 4 {
		s.record(t, "house", names(string(rune('a'+i))+"/", 5000)...)
	}
	s.sql(t, `UPDATE $s.marks SET put_at = now(), found_at = now(), read_from = now()`)
	s.sql(t, `INSERT INTO $s.files (name, state, size, sha256, piece_bytes, pieces, reserved_at)
		SELECT 'r/' || i, 'reserved', 1, decode(repeat('00', 32), 'hex'), 0, '', now() FROM generate_series(1, 2000) i`)
	s.sql(t, `ANALYZE $s.files, $s.marks, $s.stores`)

	for _, store := range []string{"house", "vault"} {
		open, err := s.Unfinished(ctx, store, keep.Cursor{}, 100)
		if err != nil || len(open) != 0 {
			t.Fatal(len(open), err)
		}
		due, err := s.Due(ctx, store, time.Now().Add(-time.Hour), keep.Cursor{}, 100)
		if err != nil || len(due) != 0 {
			t.Fatal(len(due), err)
		}
	}

	indexes := map[string][]string{
		"unfinished":    {"marks_open", "files_pkey"},
		"due":           {"marks_due", "files_pkey"},
		"between":       {"files_pkey", "marks_pkey"},
		"betweenTo":     {"files_pkey", "marks_pkey"},
		"reserved":      {"files_reserved"},
		"file":          {"files_pkey", "marks_pkey"},
		"mark":          {"files_pkey", "marks_pkey"},
		"known":         {"files_pkey"},
		"oldestMissing": {"marks_open"},
	}
	statements := s.Reading()
	if len(statements) != len(indexes) {
		t.Fatal("a reading statement has no expectation")
	}
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	for name, sql := range statements {
		// Below pgx, which would ask for a value of each parameter.
		results, err := conn.Conn().PgConn().Exec(ctx, "EXPLAIN (GENERIC_PLAN, COSTS OFF) "+sql).ReadAll()
		if err != nil {
			t.Fatal(name, err)
		}
		var lines []string
		for _, row := range results[0].Rows {
			lines = append(lines, string(row[0]))
		}
		plan := strings.Join(lines, "\n")
		for _, index := range indexes[name] {
			if !strings.Contains(plan, index) {
				t.Errorf("%s does not use %s:\n%s", name, index, plan)
			}
		}
		if strings.Contains(plan, "Seq Scan on files") || strings.Contains(plan, "Seq Scan on marks") {
			t.Errorf("%s reads a whole table:\n%s", name, plan)
		}
		// The end of a range of names and the place after a cursor are bounds of the index, not a filter of what it gives.
		if name == "betweenTo" && !strings.Contains(plan, "Index Cond: ((name > $2) AND (name <= $3))") {
			t.Errorf("%s: the range does not bound the index:\n%s", name, plan)
		}
	}
}
