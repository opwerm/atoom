package postgres_test

// One test for each method of keep.Files, with its guards.

import (
	"context"
	"slices"
	"testing"
	"time"

	"atoom.id/blob/copies"
	"atoom.id/largefile/keep"
	"atoom.id/largefile/postgres"
)

// pages reads a list in pages of two, by the cursors, and requires no name twice.
func pages(t *testing.T, list func(after keep.Cursor, limit int) ([]keep.Kept, error)) []string {
	t.Helper()
	out := []string{}
	var after keep.Cursor
	for range 20 {
		page, err := list(after, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			return out
		}
		out = append(out, kept(page)...)
		after = page[len(page)-1].Cursor
	}
	t.Fatalf("the list does not end: %v", out)
	return nil
}

// five records b, a, c in this order and then d and e in one batch, which have one time.
func five(t *testing.T) *state {
	t.Helper()
	s := newState(t, "house", "vault")
	for _, n := range []string{"b", "a", "c"} {
		s.record(t, "house", file(n, n))
	}
	s.record(t, "house", file("e", "e"), file("d", "d"))
	s.sql(t, `UPDATE $s.files SET recorded_at = (SELECT recorded_at FROM $s.files WHERE name = 'd') WHERE name = 'e'`)
	s.sql(t, `UPDATE $s.marks SET recorded_at = (SELECT recorded_at FROM $s.files f WHERE f.name = marks.name)`)
	return s
}

func TestUnfinished(t *testing.T) {
	ctx := context.Background()
	s := five(t)
	list := func(store string) []string {
		return pages(t, func(after keep.Cursor, limit int) ([]keep.Kept, error) { return s.Unfinished(ctx, store, after, limit) })
	}
	if got, want := list("vault"), []string{"b", "a", "c", "d", "e"}; !slices.Equal(got, want) {
		t.Fatalf("not there yet: %v, want %v", got, want)
	}
	if got := list("house"); len(got) != 0 {
		t.Fatalf("good copies: %v", got)
	}
	s.put(t, "house", "c", bad())
	s.put(t, "house", "b", missing())
	if err := s.Look(ctx, "house", "e"); err != nil {
		t.Fatal(err)
	}
	if got, want := list("house"), []string{"b", "c", "e"}; !slices.Equal(got, want) {
		t.Fatalf("unfinished: %v, want %v", got, want)
	}
	page, err := s.Unfinished(ctx, "house", keep.Cursor{}, 10)
	if err != nil || len(page) != 3 {
		t.Fatal(page, err)
	}
	b := page[0]
	if !b.Mark.Missing || !b.Mark.Bad || b.Mark.Name != "b" || b.Wait != 0 || b.Rev != 1 || b.Size != 1 || b.SHA256 != file("b", "b").SHA256 ||
		!b.Completed.Equal(b.Recorded) || !page[2].Look {
		t.Fatalf("%+v", page)
	}
	// A delete without an answer: what is left of the hour.
	if ok, err := s.Permit(ctx, "house", "c", s.mark(t, "house", "c").Rev, [16]byte{1}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	s.sql(t, `UPDATE $s.marks SET delete_at = now() - interval '20 minutes' WHERE delete_at IS NOT NULL`)
	if w := s.mark(t, "house", "c").Wait; w < 39*time.Minute || w > 40*time.Minute {
		t.Fatalf("wait %v, want 40 minutes", w)
	}
	s.sql(t, `UPDATE $s.marks SET delete_at = now() - interval '2 hours' WHERE delete_at IS NOT NULL`)
	if w := s.mark(t, "house", "c").Wait; w != 0 {
		t.Fatalf("wait %v after the time", w)
	}
	if _, err := s.Unfinished(ctx, "house", keep.Cursor{}, 0); err == nil {
		t.Fatal("a limit of 0 was taken")
	}
}

func TestDue(t *testing.T) {
	ctx := context.Background()
	s := five(t)
	now := time.Now().Truncate(time.Microsecond)
	due := func(before time.Time) []string {
		return pages(t, func(after keep.Cursor, limit int) ([]keep.Kept, error) {
			return s.Due(ctx, "house", before, after, limit)
		})
	}
	// Never read: due whatever the time, and in the order of the names, over pages.
	if got, want := due(now.Add(-1000*time.Hour)), []string{"a", "b", "c", "d", "e"}; !slices.Equal(got, want) {
		t.Fatalf("never read: %v", got)
	}
	s.put(t, "house", "a", good(now.Add(-time.Hour)))
	s.put(t, "house", "b", good(now.Add(-3*time.Hour)))
	s.put(t, "house", "c", good(now.Add(-2*time.Hour)))
	s.put(t, "house", "d", good(now.Add(-2*time.Hour))) // one time with c
	s.put(t, "house", "e", bad())
	if got, want := due(now), []string{"b", "c", "d", "a"}; !slices.Equal(got, want) {
		t.Fatalf("the longest waiting first: %v, want %v", got, want)
	}
	if got, want := due(now.Add(-2*time.Hour)), []string{"b", "c", "d"}; !slices.Equal(got, want) {
		t.Fatalf("before two hours ago: %v, want %v", got, want)
	}
	page, err := s.Due(ctx, "house", now, keep.Cursor{}, 1)
	if err != nil || len(page) != 1 || !page[0].Cursor.Time.Equal(now.Add(-3*time.Hour)) || !page[0].Mark.Found.Equal(now.Add(-3*time.Hour)) {
		t.Fatalf("%+v %v", page, err)
	}
}

func TestBetween(t *testing.T) {
	ctx := context.Background()
	s := five(t)
	if err := s.reserve(file("B", "x")); err != nil { // byte order: before a
		t.Fatal(err)
	}
	if err := s.reserve(file("bb", "x")); err != nil {
		t.Fatal(err)
	}
	s.sql(t, `DELETE FROM $s.marks WHERE name = 'c' AND store = 'vault'`)
	between := func(after, last string) []string {
		out := []string{}
		for {
			page, err := s.Between(ctx, "vault", after, last, 2)
			if err != nil {
				t.Fatal(err)
			}
			if len(page) == 0 {
				return out
			}
			out = append(out, kept(page)...)
			after = page[len(page)-1].Cursor.Name
		}
	}
	for _, c := range []struct {
		after, last string
		want        []string
	}{
		{"", "", []string{"B", "a", "b", "bb", "c", "d", "e"}},
		{"a", "c", []string{"b", "bb", "c"}},
		{"e", "", []string{}},
		{"", "a", []string{"B", "a"}},
	} {
		if got := between(c.after, c.last); !slices.Equal(got, c.want) {
			t.Errorf("after %q to %q: %v, want %v", c.after, c.last, got, c.want)
		}
	}
	page, err := s.Between(ctx, "house", "", "c", 10)
	if err != nil {
		t.Fatal(err)
	}
	if page[0].Name != "B" || !page[0].Recorded.IsZero() || page[0].Mark != (copies.Mark{}) || page[1].Mark.Put.IsZero() {
		t.Fatalf("%+v", page)
	}
}

func TestFile(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house", "vault")
	f := file("a", "0123456789")
	_, _, err := s.File(ctx, "a")
	is(t, err, keep.ErrNotRecorded)
	if err := s.reserve(f); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.File(ctx, "a")
	is(t, err, keep.ErrNotRecorded) // reserved is not recorded
	s.record(t, "vault", f)
	s.put(t, "house", "a", bad())
	got, stores, err := s.File(ctx, "a")
	if err != nil || got.Path != "a" || got.Size != 10 || len(got.Pieces) != 3 || got.Pieces[2] != f.Pieces[2] || !slices.Equal(stores, []string{"vault"}) {
		t.Fatalf("%+v %v %v", got, stores, err)
	}
	s.put(t, "vault", "a", missing())
	if _, stores, err := s.File(ctx, "a"); err != nil || len(stores) != 0 {
		t.Fatal(stores, err)
	}
	_, _, err = s.File(ctx, "a\x00")
	is(t, err, keep.ErrNotRecorded)
}

func TestMark(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house")
	for _, c := range []struct{ store, name string }{{"house", "a"}, {"house", "r"}, {"cellar", "a"}, {"house", "\xff"}} {
		_, err := s.Mark(ctx, c.store, c.name)
		is(t, err, keep.ErrNotRecorded)
	}
	if err := s.reserve(file("r", "r")); err != nil {
		t.Fatal(err)
	}
	s.record(t, "house", file("a", "a"))
	_, err := s.Mark(ctx, "house", "r")
	is(t, err, keep.ErrNotRecorded)
	k := s.mark(t, "house", "a")
	if k.Name != "a" || k.Mark.Name != "a" || k.Mark.Put.IsZero() || k.Recorded.IsZero() || k.Cursor != (keep.Cursor{}) {
		t.Fatalf("%+v", k)
	}
}

func TestPutMark(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house")
	s.record(t, "house", file("a", "a"))
	read := s.mark(t, "house", "a")
	found := time.Now().Truncate(time.Microsecond).UTC()
	// A reading that began before the copy was replaced ends late: it changes nothing.
	s.put(t, "house", "a", good(found))
	if ok, err := s.PutMark(ctx, "house", "a", bad(), read.Rev); ok || err != nil {
		t.Fatalf("an old finding: %v, %v", ok, err)
	}
	k := s.mark(t, "house", "a")
	if k.Mark.Bad || !k.Mark.Found.Equal(found) || !k.Mark.Put.Equal(found.Add(-time.Hour)) || k.Rev != read.Rev+1 {
		t.Fatalf("%+v", k)
	}
	if ok, err := s.PutMark(ctx, "house", "no", bad(), 0); ok || err != nil {
		t.Fatalf("a mark that is not there: %v, %v", ok, err)
	}
	// A finding takes back a look, and keeps the note of a delete until it is older than Late.
	s.put(t, "house", "a", bad())
	id := [16]byte{7}
	if ok, err := s.Permit(ctx, "house", "a", s.mark(t, "house", "a").Rev, id); !ok || err != nil {
		t.Fatal(ok, err)
	}
	s.put(t, "house", "a", good(found))
	if s.mark(t, "house", "a").Wait == 0 {
		t.Fatal("the finding forgot a delete that may still land")
	}
	s.sql(t, `UPDATE $s.marks SET delete_at = now() - interval '2 hours'`)
	s.put(t, "house", "a", good(found))
	if n := scalar[int](t, s, `SELECT count(*) FROM $s.marks WHERE delete_id IS NOT NULL OR delete_at IS NOT NULL`); n != 0 {
		t.Fatal("an old note was kept")
	}
}

func TestLook(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house", "vault")
	s.record(t, "house", file("a", "a"))
	s.record(t, "house", file("m", "m"))
	s.put(t, "house", "m", missing())
	// No copy: not there yet, gone, or no such file.
	for _, c := range []struct{ store, name string }{{"vault", "a"}, {"house", "m"}, {"house", "no"}} {
		if err := s.Look(ctx, c.store, c.name); err != nil {
			t.Fatal(err)
		}
	}
	if n := scalar[int](t, s, `SELECT count(*) FROM $s.marks WHERE look`); n != 0 {
		t.Fatalf("%d marks of no copy are to be looked at", n)
	}
	read := s.mark(t, "house", "a")
	for range 2 {
		if err := s.Look(ctx, "house", "a"); err != nil {
			t.Fatal(err)
		}
	}
	k := s.mark(t, "house", "a")
	if !k.Look || k.Rev != read.Rev+1 || k.Mark != read.Mark {
		t.Fatalf("%+v", k)
	}
	// A reading that began before the request does not take it back.
	if ok, err := s.PutMark(ctx, "house", "a", good(time.Now()), read.Rev); ok || err != nil {
		t.Fatal(ok, err)
	}
	s.put(t, "house", "a", good(time.Now()))
	if s.mark(t, "house", "a").Look {
		t.Fatal("the reading did not take the request back")
	}
}

func TestListing(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house")
	is2 := func(position string, unknown int64) {
		t.Helper()
		p, u, err := s.Listing(ctx, "house")
		if err != nil || p != position || u != unknown {
			t.Fatal(p, u, err)
		}
	}
	is2("", 0)
	set := func(old, position string, unknown int64, want bool) {
		t.Helper()
		ok, err := s.SetListing(ctx, "house", old, position, unknown)
		if err != nil || ok != want {
			t.Fatalf("from %q: %v, %v", old, ok, err)
		}
	}
	set("", "p1", 2, true)
	set("", "p9", 9, false) // another loop came first
	is2("p1", 2)
	set("p1", "", 3, true)
	is2("", 3)
	_, _, err := s.Listing(ctx, "cellar")
	is(t, err, postgres.ErrNoStore)
	if ok, err := s.SetListing(ctx, "cellar", "", "p", 0); ok || err != nil {
		t.Fatal(ok, err)
	}
}

func TestKnown(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house")
	s.record(t, "house", file("b", "b"))
	if err := s.reserve(file("a", "a")); err != nil {
		t.Fatal(err)
	}
	got, err := s.Known(ctx, []string{"c", "b", "a", "B", "\xff", ""})
	if err != nil || !slices.Equal(got, []string{"a", "b"}) {
		t.Fatal(got, err)
	}
	if got, err := s.Known(ctx, nil); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
}

func TestPermit(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house", "vault")
	s.record(t, "house", file("a", "a"))
	permit := func(rev int64, id byte, want bool, why string) {
		t.Helper()
		ok, err := s.Permit(ctx, "house", "a", rev, [16]byte{id})
		if err != nil || ok != want {
			t.Fatalf("%s: %v, %v", why, ok, err)
		}
	}
	rev := func() int64 { return s.mark(t, "house", "a").Rev }
	permit(rev(), 1, false, "a good copy")
	s.put(t, "house", "a", missing())
	permit(rev(), 1, false, "a copy that is gone")
	s.put(t, "house", "a", bad())
	permit(rev()-1, 1, false, "an old rev")
	before := rev()
	permit(before, 1, true, "a bad copy")
	if rev() != before+1 {
		t.Fatal("the permit did not raise rev")
	}
	permit(before, 2, false, "the rev that the first permit used")
	permit(rev(), 2, false, "while another delete waits")
	s.sql(t, `UPDATE $s.marks SET delete_at = now() - interval '59 minutes' WHERE delete_at IS NOT NULL`)
	permit(rev(), 2, false, "one minute before Late")
	s.sql(t, `UPDATE $s.marks SET delete_at = now() - interval '61 minutes' WHERE delete_at IS NOT NULL`)
	permit(rev(), 2, true, "after Late")
	if id := scalar[string](t, s, `SELECT delete_id::text FROM $s.marks WHERE delete_id IS NOT NULL`); id != "02000000-0000-0000-0000-000000000000" {
		t.Fatal(id)
	}
}

func TestAnswered(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house")
	s.record(t, "house", file("a", "a"))
	s.put(t, "house", "a", bad())
	id := [16]byte{1}
	permit := func() {
		t.Helper()
		if ok, err := s.Permit(ctx, "house", "a", s.mark(t, "house", "a").Rev, id); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	answered := func(id [16]byte, deleted bool) keep.Kept {
		t.Helper()
		if err := s.Answered(ctx, "house", "a", id, deleted); err != nil {
			t.Fatal(err)
		}
		return s.mark(t, "house", "a")
	}
	permit()
	before := s.mark(t, "house", "a")
	if k := answered([16]byte{2}, true); k.Rev != before.Rev || k.Mark.Missing || k.Wait == 0 {
		t.Fatalf("a foreign id changed the mark: %+v", k)
	}
	if k := answered(id, false); k.Rev != before.Rev+1 || !k.Mark.Bad || k.Mark.Missing || k.Wait != 0 {
		t.Fatalf("the delete was refused: %+v", k)
	}
	if k := answered(id, true); k.Mark.Missing || k.Rev != before.Rev+1 {
		t.Fatalf("a forgotten id changed the mark: %+v", k)
	}
	permit()
	// A reading found the copy good before the delete took effect.
	s.put(t, "house", "a", good(time.Now()))
	if k := answered(id, true); !k.Mark.Bad || !k.Mark.Missing || k.Wait != 0 {
		t.Fatalf("deleted: %+v", k)
	}
}
