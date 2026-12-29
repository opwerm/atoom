package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"atoom.id/largefile/keep"
)

// A page of names from the middle of a full list reads that page and not what is before or behind it, with a plan made for the
// values and with one made for any.
func TestAPageInTheMiddleReadsThePageOnly(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house", "vault")
	s.sql(t, `INSERT INTO $s.files (name, state, size, sha256, piece_bytes, pieces, recorded_at)
		SELECT 'f/' || md5(i::text), 'recorded', 1, decode(repeat('00', 32), 'hex'), 0, '', now() FROM generate_series(1, 50000) i`)
	s.sql(t, `INSERT INTO $s.marks (name, store, recorded_at, put_at, found_at, read_from)
		SELECT f.name, s.name, f.recorded_at, now(), now(), now() FROM $s.files f, $s.stores s`)
	s.sql(t, `ANALYZE $s.files, $s.marks, $s.stores`)
	const limit = 1000
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	exec := func(sql string) []byte {
		t.Helper()
		results, err := conn.Conn().PgConn().Exec(ctx, sql).ReadAll()
		if err != nil {
			t.Fatal(err)
		}
		last := results[len(results)-1]
		if len(last.Rows) == 0 {
			return nil
		}
		return last.Rows[0][0]
	}
	// From the middle: to the end, to a name a page further, and to the end of the list, which a limit alone stops.
	for i, c := range []struct{ statement, types, args string }{
		{"between", "text, text, int, interval", "'vault', 'f/8', 1000, '1 hour'"},
		{"betweenTo", "text, text, text, int, interval", "'vault', 'f/8', 'f/84', 1000, '1 hour'"},
		{"betweenTo", "text, text, text, int, interval", "'vault', 'f/8', 'f/801', 1000, '1 hour'"},
	} {
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			exec("SET plan_cache_mode = " + mode)
			exec(fmt.Sprintf("PREPARE p%d_%s (%s) AS %s", i, mode, c.types, s.Reading()[c.statement]))
			out := exec(fmt.Sprintf("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE p%d_%s (%s)", i, mode, c.args))
			var plans []struct{ Plan node }
			if err := json.Unmarshal(out, &plans); err != nil {
				t.Fatal(err)
			}
			if rows := plans[0].Plan.most(); rows > 2*limit {
				t.Errorf("%s %s, %s: a step of the plan reads %.0f rows for a page of %d:\n%s", c.statement, c.args, mode, rows, limit, out)
			}
		}
	}
}

// node is a step of a plan.
type node struct {
	Rows    float64 `json:"Actual Rows"`
	Loops   float64 `json:"Actual Loops"`
	Removed float64 `json:"Rows Removed by Filter"`
	Joined  float64 `json:"Rows Removed by Join Filter"`
	Plans   []node  `json:"Plans"`
}

// most is the largest number of rows that a step of the plan came through.
func (n node) most() float64 {
	m := (n.Rows + n.Removed + n.Joined) * n.Loops
	for _, p := range n.Plans {
		m = max(m, p.most())
	}
	return m
}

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
