package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"atoom.id/blob/copies"
	"atoom.id/largefile"
	"atoom.id/largefile/keep"
	"atoom.id/largefile/postgres"
)

// kill ends this process as SIGKILL does.
func kill() {
	p, err := os.FindProcess(os.Getpid())
	if err == nil {
		err = p.Kill()
	}
	if err != nil {
		panic(err)
	}
	time.Sleep(time.Minute)
}

// killed runs this test again in a process of its own, with the schema in its environment, and requires that it was killed.
func killed(t *testing.T, schema string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1") //nolint:gosec // this test binary
	cmd.Env = append(os.Environ(), "ATOOM_KILLED_SCHEMA="+schema)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != -1 {
		t.Fatalf("the process was not killed: %v: %s", err, out)
	}
}

func TestAFileAndItsMessageAreOneTransaction(t *testing.T) {
	ctx := context.Background()
	f := file("mail/1", "attachment")
	// send records the file with its message.
	send := func(s *state, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, s.q(`INSERT INTO $s.messages VALUES (1)`)); err != nil {
			return err
		}
		return s.Record(ctx, tx, "house", f)
	}
	if schema := os.Getenv("ATOOM_KILLED_SCHEMA"); schema != "" {
		s := stateOf(t, newPool(t, nil), schema)
		if err := s.reserve(f); err != nil {
			t.Fatal(err)
		}
		// The upload happens here. The process ends before the message's transaction is committed.
		_ = s.inTx(func(tx pgx.Tx) error {
			if err := send(s, tx); err != nil {
				t.Fatal(err)
			}
			kill()
			return nil
		})
		return
	}
	s := newState(t, "house")
	s.sql(t, `CREATE TABLE $s.messages (id int)`)
	there := func() (messages, recorded, marks int) {
		return scalar[int](t, s, `SELECT count(*) FROM $s.messages`), scalar[int](t, s, `SELECT count(*) FROM $s.files WHERE state = 'recorded'`),
			scalar[int](t, s, `SELECT count(*) FROM $s.marks`)
	}
	no := errors.New("the host rolls back")
	is(t, s.inTx(func(tx pgx.Tx) error {
		if err := send(s, tx); err != nil {
			return err
		}
		return no
	}), no)
	if m, r, k := there(); m+r+k != 0 {
		t.Fatalf("after a rollback: %d messages, %d files, %d marks", m, r, k)
	}
	killed(t, s.schema)
	if m, r, k := there(); m+r+k != 0 {
		t.Fatalf("after the kill: %d messages, %d files, %d marks", m, r, k)
	}
	if list, err := s.Reserved(ctx, keep.Cursor{}, 10); err != nil || len(list) != 1 {
		t.Fatalf("the name stays reserved: %v, %v", list, err)
	}
	// The next try records it.
	if err := s.reserve(f); err != nil {
		t.Fatal(err)
	}
	if err := s.inTx(func(tx pgx.Tx) error { return send(s, tx) }); err != nil {
		t.Fatal(err)
	}
	if m, r, k := there(); m != 1 || r != 1 || k != 1 {
		t.Fatalf("after the commit: %d messages, %d files, %d marks", m, r, k)
	}
}

func TestOtherIsolationIsRefused(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house")
	for _, level := range []pgx.TxIsoLevel{pgx.RepeatableRead, pgx.Serializable} {
		err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: level}, func(tx pgx.Tx) error {
			is(t, s.Reserve(ctx, tx, file("a", "a")), postgres.ErrIsolation)
			is(t, s.Record(ctx, tx, "house", file("b", "b")), postgres.ErrIsolation)
			is(t, s.Adopt(ctx, tx, "house", time.Hour, []keep.File{file("c", "c")}), postgres.ErrIsolation)
			_, err := tx.Exec(ctx, `SELECT 1`) // the transaction is as it was
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := scalar[int](t, s, `SELECT count(*) FROM $s.files`); n != 0 {
		t.Fatalf("%d files were written", n)
	}
}

// Every statement names the schema, so the host's search_path does not matter; no setting of the host's transaction changes, but
// synchronous_commit when it is off or local.
func TestTheHostsSettingsStay(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house")
	for _, c := range []struct{ set, want string }{{"off", "on"}, {"local", "on"}, {"remote_write", "remote_write"}, {"remote_apply", "remote_apply"}} {
		for name, call := range map[string]func(pgx.Tx) error{
			"reserve": func(tx pgx.Tx) error { return s.Reserve(ctx, tx, file("r/"+c.set, "a")) },
			"record":  func(tx pgx.Tx) error { return s.Record(ctx, tx, "house", file("s/"+c.set, "a")) },
			"adopt": func(tx pgx.Tx) error {
				return s.Adopt(ctx, tx, "house", time.Hour, []keep.File{file("a/"+c.set, "a")})
			},
		} {
			err := s.inTx(func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `SET LOCAL search_path TO pg_catalog; SET LOCAL lock_timeout = '7s'; SET LOCAL synchronous_commit = `+c.set); err != nil {
					return err
				}
				if err := call(tx); err != nil {
					return err
				}
				var got string
				err := tx.QueryRow(ctx, `SELECT concat_ws(' ', current_setting('synchronous_commit'), current_setting('search_path'), current_setting('lock_timeout'))`).Scan(&got)
				if want := c.want + " pg_catalog 7s"; err == nil && got != want {
					t.Errorf("%s with %s: %q, want %q", name, c.set, got, want)
				}
				return err
			})
			if err != nil {
				t.Fatalf("%s with %s: %v", name, c.set, err)
			}
		}
	}
}

// Every write of the library's own is durable when it is acknowledged, also on a pool whose sessions are not.
func TestEveryWriteCommitsSynchronously(t *testing.T) {
	ctx := context.Background()
	s := newStateOn(t, newPool(t, map[string]string{"synchronous_commit": "off"}))
	s.sql(t, `CREATE TABLE $s.seen (op text, setting text)`)
	s.sql(t, `CREATE FUNCTION $s.see() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		INSERT INTO `+s.schema+`.seen VALUES (TG_TABLE_NAME || ' ' || TG_OP, current_setting('synchronous_commit'));
		IF TG_OP = 'DELETE' THEN RETURN OLD; END IF; RETURN NEW; END $$`)
	for _, table := range []string{"stores", "files", "marks"} {
		s.sql(t, `CREATE TRIGGER see BEFORE INSERT OR UPDATE OR DELETE ON $s.`+table+` FOR EACH ROW EXECUTE FUNCTION $s.see()`)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// The writes of the host's transaction.
	must(s.reserve(file("reserved", "a")))
	// The library's own, each after the trigger's rows were emptied, so that each is seen by itself.
	own := func(what string, call func() error) {
		t.Helper()
		s.sql(t, `DELETE FROM $s.seen`)
		must(call())
		rows := scalar[int](t, s, `SELECT count(*) FROM $s.seen`)
		off := scalar[int](t, s, `SELECT count(*) FROM $s.seen WHERE setting <> 'on'`)
		if rows == 0 || off != 0 {
			t.Errorf("%s: %d rows written, %d of them without synchronous_commit", what, rows, off)
		}
	}
	own("GiveUp", func() error { _, err := s.GiveUp(ctx, "reserved"); return err })
	own("AddStore", func() error { return s.AddStore(ctx, "house") })
	own("Record", func() error {
		return s.inTx(func(tx pgx.Tx) error { return s.Record(ctx, tx, "house", file("a", "a")) })
	})
	own("AddStore of a second store", func() error { return s.AddStore(ctx, "vault") })
	own("PutMark", func() error {
		_, err := s.PutMark(ctx, "house", "a", good(time.Now()), s.mark(t, "house", "a").Rev)
		return err
	})
	own("Look", func() error { return s.Look(ctx, "house", "a") })
	own("SetListing", func() error { _, err := s.SetListing(ctx, "house", "", "p", 1); return err })
	own("PutMark bad", func() error { _, err := s.PutMark(ctx, "house", "a", bad(), s.mark(t, "house", "a").Rev); return err })
	id := [16]byte{1}
	own("Permit", func() error { _, err := s.Permit(ctx, "house", "a", s.mark(t, "house", "a").Rev, id); return err })
	own("Answered", func() error { return s.Answered(ctx, "house", "a", id, true) })
}

func TestReserveSaysWhatIsDamaged(t *testing.T) {
	s := newState(t, "house", "vault", "attic")
	f := file("a", "content")
	if err := s.reserve(f); err != nil {
		t.Fatal(err)
	}
	if err := s.reserve(f); err != nil {
		t.Fatalf("reserved with the same bytes: %v", err)
	}
	is(t, s.reserve(file("a", "other")), keep.ErrOther)
	s.record(t, "house", f)
	damaged := func(want ...string) {
		t.Helper()
		var there *keep.RecordedError
		if err := s.reserve(f); !errors.As(err, &there) || !slices.Equal(there.Damaged, want) {
			t.Fatalf("got %v, want damaged %v", there, want)
		}
	}
	damaged() // not there yet in vault and attic is not damaged
	s.put(t, "house", "a", bad())
	damaged("house")
	s.put(t, "attic", "a", missing())
	damaged("attic", "house")
	s.put(t, "house", "a", good(time.Now()))
	damaged("attic")
	is(t, s.reserve(file("a", "other")), keep.ErrOther)
	// The same size and another hash, and the same hash said with another size.
	is(t, s.reserve(file("a", "contenu")), keep.ErrOther)
	g := f
	g.Size, g.Pieces = g.Size+1, nil
	is(t, s.reserve(g), keep.ErrOther)
	// None of these aborts the host's transaction.
	err := s.inTx(func(tx pgx.Tx) error {
		is(t, s.Reserve(context.Background(), tx, file("a", "other")), keep.ErrOther)
		return s.Reserve(context.Background(), tx, file("b", "b"))
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestAReservedNameHasNoTimeLimit(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house")
	f := file("old", "content")
	for _, x := range []keep.File{f, file("new", "new")} {
		if err := s.reserve(x); err != nil {
			t.Fatal(err)
		}
	}
	s.sql(t, `UPDATE $s.files SET reserved_at = now() - interval '1 year' WHERE name = 'old'`)
	first := func() postgres.Reservation {
		t.Helper()
		list, err := s.Reserved(ctx, keep.Cursor{}, 1)
		if err != nil || len(list) != 1 {
			t.Fatal(list, err)
		}
		return list[0]
	}
	r := first()
	if r.Name != "old" || r.Size != f.Size || r.SHA256 != f.SHA256 || time.Since(r.Since) < 360*24*time.Hour {
		t.Fatalf("listed first: %+v", r)
	}
	if next, err := s.Reserved(ctx, r.Cursor(), 10); err != nil || len(next) != 1 || next[0].Name != "new" {
		t.Fatalf("the next page: %v, %v", next, err)
	}
	// Every call of the library.
	s.record(t, "house", file("other", "other"))
	rev := s.mark(t, "house", "other").Rev
	id := [16]byte{1}
	for _, call := range []func() error{
		func() error { return s.AddStore(ctx, "house") },
		func() error { return s.AddStore(ctx, "vault") },
		func() error { _, err := s.Unfinished(ctx, "vault", keep.Cursor{}, 10); return err },
		func() error { _, err := s.Due(ctx, "house", time.Now(), keep.Cursor{}, 10); return err },
		func() error { _, err := s.Between(ctx, "house", "", "", 10); return err },
		func() error { _, _, err := s.File(ctx, "other"); return err },
		func() error { _, err := s.PutMark(ctx, "house", "other", bad(), rev); return err },
		func() error { _, err := s.Permit(ctx, "house", "other", rev+1, id); return err },
		func() error { return s.Answered(ctx, "house", "other", id, false) },
		func() error { return s.Look(ctx, "house", "other") },
		func() error { _, _, err := s.Listing(ctx, "house"); return err },
		func() error { _, err := s.SetListing(ctx, "house", "", "p", 0); return err },
		func() error { _, err := s.Known(ctx, []string{"old"}); return err },
		func() error { _, err := s.OldestMissingIn(ctx, "house", "vault"); return err },
		func() error { return postgres.Migrate(ctx, s.pool, s.schema) },
	} {
		if err := call(); err != nil {
			t.Fatal(err)
		}
	}
	if got := first(); got.Name != "old" || !got.Since.Equal(r.Since) {
		t.Fatalf("after every call: %+v", got)
	}
	is(t, s.reserve(file("old", "another")), keep.ErrOther)
	if err := s.reserve(f); err != nil {
		t.Fatalf("taken over by the same bytes: %v", err)
	}
	if got := first(); got.Name != "new" {
		t.Fatalf("the takeover did not renew the date: %+v is first", got)
	}
	is(t, s.reserve(file("old", "another")), keep.ErrOther)
	for _, want := range []bool{true, false} {
		if freed, err := s.GiveUp(ctx, "old"); err != nil || freed != want {
			t.Fatalf("GiveUp: %v, %v, want %v", freed, err, want)
		}
	}
	if err := s.reserve(file("old", "another")); err != nil {
		t.Fatalf("after GiveUp: %v", err)
	}
	if freed, err := s.GiveUp(ctx, "other"); err != nil || freed {
		t.Fatalf("GiveUp of a recorded file: %v, %v", freed, err)
	}
	if _, _, err := s.File(ctx, "other"); err != nil {
		t.Fatalf("the recorded file is gone: %v", err)
	}
}

func TestRecordingABatch(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house", "vault")
	a, b := file("a", "aaaaaaaaaa"), file("b", "b")
	if err := s.reserve(a); err != nil {
		t.Fatal(err)
	}
	s.record(t, "house", b, a, b) // the same file twice in one batch
	s.record(t, "house", a, b)    // and the batch again
	if n := scalar[int](t, s, `SELECT count(*) FROM $s.marks`); n != 4 {
		t.Fatalf("%d marks, want 4", n)
	}
	if k := s.mark(t, "house", "a"); k.Mark.Put.IsZero() || !k.Mark.Found.IsZero() || k.Rev != 0 {
		t.Fatalf("the mark of the store that took it: %+v", k)
	}
	if k := s.mark(t, "vault", "a"); !k.Mark.Put.IsZero() || k.Mark.Name != "" || k.Recorded.IsZero() {
		t.Fatalf("the mark of the other store: %+v", k)
	}
	got, stores, err := s.File(ctx, "a")
	if err != nil || got.Size != a.Size || got.SHA256 != a.SHA256 || got.PieceBytes != 4 || !slices.Equal(got.Pieces, a.Pieces) || !slices.Equal(stores, []string{"house"}) {
		t.Fatalf("File: %+v %v %v", got, stores, err)
	}
	// The other store says that it has it too: its mark is put, and the first stays.
	s.record(t, "vault", a)
	if k := s.mark(t, "vault", "a"); k.Mark.Put.IsZero() || k.Rev != 1 {
		t.Fatalf("put in the second store: %+v", k)
	}
	if k := s.mark(t, "house", "a"); k.Rev != 0 {
		t.Fatalf("the first mark changed: %+v", k)
	}
	// Other bytes: in the batch itself, or than what is recorded or reserved. The host rolls back, and nothing of the batch stays.
	for _, batch := range [][]keep.File{
		{file("c", "1"), file("c", "2")},
		{file("d", "d"), file("a", "other")},
		{file("e", "e"), file("r", "other")},
	} {
		if err := s.reserve(file("r", "reserved")); err != nil {
			t.Fatal(err)
		}
		is(t, s.inTx(func(tx pgx.Tx) error { return s.Record(ctx, tx, "house", batch...) }), keep.ErrOther)
	}
	is(t, s.inTx(func(tx pgx.Tx) error { return s.Record(ctx, tx, "cellar", file("f", "f")) }), postgres.ErrNoStore)
	if n := scalar[int](t, s, `SELECT count(*) FROM $s.files WHERE state = 'recorded'`); n != 2 {
		t.Fatalf("%d recorded files, want 2", n)
	}
}

// The piece hashes that Record brings are kept, whatever the reserved name had; when it brings none, those of the name stay.
func TestRecordKeepsThePieceHashes(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house")
	with := func(name string, pieceBytes int64) keep.File {
		h := largefile.NewHasher(pieceBytes)
		_, _ = h.Write([]byte("0123456789"))
		return keep.File{Path: name, Sums: h.Sum()}
	}
	without := func(name string) keep.File {
		f := with(name, 4)
		f.PieceBytes, f.Pieces = 0, nil
		return f
	}
	for _, c := range []struct {
		name             string
		reserved, record keep.File // reserved.Path "": not reserved
		want             keep.File
	}{
		{"none, then some", without("a"), with("a", 4), with("a", 4)},
		{"some, then others", with("b", 4), with("b", 8), with("b", 8)},
		{"some, then none", with("c", 4), without("c"), with("c", 4)},
		{"not reserved", keep.File{}, with("d", 4), with("d", 4)},
	} {
		if c.reserved.Path != "" {
			if err := s.reserve(c.reserved); err != nil {
				t.Fatal(err)
			}
		}
		s.record(t, "house", c.record)
		got, _, err := s.File(ctx, c.want.Path)
		if err != nil || got.PieceBytes != c.want.PieceBytes || !slices.Equal(got.Pieces, c.want.Pieces) {
			t.Errorf("%s: %d octets a piece, %d pieces, %v", c.name, got.PieceBytes, len(got.Pieces), err)
		}
	}
	// The same for a name that is reserved a second time.
	for _, c := range []struct {
		name                string
		first, second, want keep.File
	}{
		{"none, then some", without("f"), with("f", 4), with("f", 4)},
		{"some, then others", with("g", 4), with("g", 8), with("g", 8)},
		{"some, then none", with("h", 4), without("h"), with("h", 4)},
	} {
		for _, f := range []keep.File{c.first, c.second} {
			if err := s.reserve(f); err != nil {
				t.Fatal(err)
			}
		}
		pieceBytes := scalar[int64](t, s, `SELECT piece_bytes FROM $s.files WHERE name = $1`, c.want.Path)
		octets := scalar[int](t, s, `SELECT octet_length(pieces) FROM $s.files WHERE name = $1`, c.want.Path)
		if pieceBytes != c.want.PieceBytes || octets != 32*len(c.want.Pieces) {
			t.Errorf("reserved %s: %d octets a piece, %d octets of hashes", c.name, pieceBytes, octets)
		}
	}
	// Twice in one batch: the one with hashes counts, also when it comes second.
	s.record(t, "house", without("e"), with("e", 4))
	if got, _, err := s.File(ctx, "e"); err != nil || len(got.Pieces) != 3 {
		t.Errorf("twice in a batch: %d pieces, %v", len(got.Pieces), err)
	}
}

// The error names the files that do not fit, and the others are recorded whole: a host that commits all the same has no recorded
// file without a mark.
func TestAHostThatCommitsAfterErrOther(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house", "vault")
	s.record(t, "house", file("old", "old"))
	if err := s.reserve(file("reserved", "reserved")); err != nil {
		t.Fatal(err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	err = s.Record(ctx, tx, "house", file("new", "new"), file("old", "another"), file("reserved", "another"), file("more", "more"))
	var other *keep.OtherError
	if !errors.As(err, &other) || !errors.Is(err, keep.ErrOther) {
		t.Fatal(err)
	}
	slices.Sort(other.Names)
	if !slices.Equal(other.Names, []string{"old", "reserved"}) {
		t.Errorf("the names: %q", other.Names)
	}
	if strings.Contains(err.Error(), "reserved") || !strings.Contains(err.Error(), "roll the transaction back") {
		t.Errorf("the text: %s", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, s, `SELECT count(*) FROM $s.files f WHERE f.state = 'recorded'
		AND (SELECT count(*) FROM $s.marks m WHERE m.name = f.name) <> 2`); n != 0 {
		t.Errorf("%d recorded files have no mark in each store", n)
	}
	for _, name := range []string{"new", "more"} {
		if s.mark(t, "house", name).Mark.Put.IsZero() {
			t.Error(name, "is not put")
		}
	}
	// Two sizes or hashes for one name in one batch: nothing is written.
	err = s.inTx(func(tx pgx.Tx) error {
		return s.Record(ctx, tx, "house", file("twice", "a"), file("twice", "b"))
	})
	if !errors.As(err, &other) || !slices.Equal(other.Names, []string{"twice"}) {
		t.Error("twice in a batch:", err)
	}
}

// A clock that was ahead writes no date later than the database's: such a date would put off every later look at the copy.
func TestNoDateIsAheadOfTheDatabase(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house", "vault")
	ahead := func() time.Time { return time.Now().AddDate(10, 0, 0) }
	s.SetNow(ahead)
	s.record(t, "house", file("recorded", "a"), file("found", "a"))
	if err := s.inTx(func(tx pgx.Tx) error {
		return s.Adopt(ctx, tx, "house", time.Hour, []keep.File{file("adopted/1", "a"), file("adopted/2", "a")})
	}); err != nil {
		t.Fatal(err)
	}
	k := s.mark(t, "house", "found")
	if ok, err := s.PutMark(ctx, "house", "found", copies.Mark{Name: "found", Put: ahead(), Found: ahead()}, k.Rev); !ok || err != nil {
		t.Fatal(ok, err)
	}
	n := scalar[int](t, s, `SELECT count(*) FROM $s.marks WHERE put_at > now() OR found_at > now() OR read_from > now()`)
	if n != 0 {
		t.Errorf("%d marks are dated ahead", n)
	}
	// What is not there has no date, and the dates of what was adopted are still spread.
	if n := scalar[int](t, s, `SELECT count(*) FROM $s.marks WHERE store = 'vault' AND (put_at IS NOT NULL OR found_at IS NOT NULL)`); n != 0 {
		t.Errorf("%d marks of the other store have a date", n)
	}
	if n := scalar[int](t, s, `SELECT count(DISTINCT read_from) FROM $s.marks WHERE name LIKE 'adopted/%' AND store = 'house'`); n != 2 {
		t.Errorf("%d dates of the adopted", n)
	}
}

// A bad input is refused before the SQL: the host's transaction goes on.
func TestInputIsCheckedBeforeTheSQL(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house")
	err := s.inTx(func(tx pgx.Tx) error {
		// Also names that no store can hold: a segment that begins with a dot or is empty or too long, or too many of them.
		for _, name := range []string{"", "a\x00b", "\xff", strings.Repeat("x", 1025), "mail/1/.profile", "a/../b", "a//b", "a/",
			strings.Repeat("x", 256), strings.Repeat("a/", 32) + "a"} {
			f := file(name, "a")
			if err := s.Reserve(ctx, tx, f); err == nil {
				t.Errorf("Reserve took %q", name)
			}
			if err := s.Record(ctx, tx, "house", f); err == nil {
				t.Errorf("Record took %q", name)
			}
			if err := s.Adopt(ctx, tx, "house", time.Hour, []keep.File{f}); err == nil {
				t.Errorf("Adopt took %q", name)
			}
		}
		wrong := file("a", "0123456789")
		wrong.Pieces = wrong.Pieces[:1]
		negative := file("a", "a")
		negative.Size, negative.Pieces = -1, nil
		for _, f := range []keep.File{wrong, negative} {
			if err := s.Record(ctx, tx, "house", f); err == nil {
				t.Errorf("Record took %+v", f.Sums)
			}
		}
		for _, store := range []string{"", strings.Repeat("x", 64)} {
			if err := s.Record(ctx, tx, store, file("a", "a")); err == nil {
				t.Errorf("Record took the store %q", store)
			}
		}
		// The longest names pass the constraints of the tables.
		empty := file("empty", "")
		longest := strings.Repeat(strings.Repeat("é", 127)+"/", 4) + "éé"
		return s.Record(ctx, tx, "house", file(longest, "a"), empty)
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range []postgres.Options{{Schema: "x"}, {Pool: s.pool}, {Pool: s.pool, Schema: "pg_x"}, {Pool: s.pool, Schema: "A"}, {Pool: s.pool, Schema: "x", Late: -1},
		// Below the shortest one a delete that is still on its way could be taken for a lost one.
		{Pool: s.pool, Schema: "x", Late: time.Minute}, {Pool: s.pool, Schema: "x", Late: keep.MinLate - time.Nanosecond}} {
		if _, err := postgres.New(o); err == nil {
			t.Errorf("New took %+v", o)
		}
	}
	for _, late := range []time.Duration{0, keep.MinLate, 2 * time.Hour} {
		if _, err := postgres.New(postgres.Options{Pool: s.pool, Schema: "x", Late: late}); err != nil {
			t.Error(late, err)
		}
	}
	if err := s.AddStore(ctx, ""); err == nil {
		t.Error("AddStore took an empty name")
	}
}

func TestAdopt(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house", "vault")
	old := names("old/", 500)
	adopt := func() error {
		return s.inTx(func(tx pgx.Tx) error { return s.Adopt(ctx, tx, "house", 24*time.Hour, old) })
	}
	var wg sync.WaitGroup
	// Uploads beside it: of names of the batch, and of others.
	for i := range 4 {
		wg.Go(func() {
			for j := range 25 {
				for _, f := range []keep.File{old[i*25+j], file(fmt.Sprintf("new/%d-%d", i, j), "n")} {
					var there *keep.RecordedError
					if err := s.reserve(f); err != nil && !errors.As(err, &there) {
						t.Error(err)
						return
					}
					if err := s.inTx(func(tx pgx.Tx) error { return s.Record(ctx, tx, "house", f) }); err != nil {
						t.Error(err)
						return
					}
				}
			}
		})
	}
	for range 2 {
		wg.Go(func() {
			if err := adopt(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if err := adopt(); err != nil {
		t.Fatal(err)
	}
	for sql, want := range map[string]int{
		`SELECT count(*) FROM $s.files WHERE state = 'recorded'`:                                         600,
		`SELECT count(*) FROM $s.files WHERE state = 'reserved'`:                                         0,
		`SELECT count(*) FROM $s.marks`:                                                                  1200,
		`SELECT count(*) FROM $s.marks WHERE store = 'house' AND put_at IS NOT NULL`:                     600,
		`SELECT count(*) FROM $s.marks WHERE found_at IS NOT NULL OR store = 'vault' AND put_at > now()`: 0,
	} {
		if got := scalar[int](t, s, sql); got != want {
			t.Errorf("%s: %d, want %d", sql, got, want)
		}
	}
}

func TestAdoptIsSpread(t *testing.T) {
	ctx := context.Background()
	s := newState(t, "house", "vault")
	const n, spread = 1000, 100 * time.Hour
	start := time.Now()
	err := s.inTx(func(tx pgx.Tx) error { return s.Adopt(ctx, tx, "house", spread, names("f/", n)) })
	if err != nil {
		t.Fatal(err)
	}
	// With a ReadBack of spread a copy is due at read_from + spread: at a time now + x when Due(before = now + x - spread) has it.
	dueAfter := func(x time.Duration) int {
		list, err := s.Due(ctx, "house", start.Add(x-spread), keep.Cursor{}, n+1)
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	if got := dueAfter(0); got != 0 {
		t.Fatalf("%d are due at once", got)
	}
	before := 0
	for tenth := 1; tenth <= 10; tenth++ {
		at := time.Duration(tenth) * spread / 10
		if tenth == 10 {
			at += time.Minute
		}
		got := dueAfter(at)
		if got-before < n/10-2 || got-before > n/10+2 {
			t.Errorf("tenth %d: %d came due, want about %d", tenth, got-before, n/10)
		}
		before = got
	}
	if before != n {
		t.Errorf("%d are due after the whole spread", before)
	}
	// Record itself spreads nothing: it is due at once.
	s.record(t, "house", file("g", "g"))
	if got := dueAfter(0); got != 1 {
		t.Fatalf("a recorded file: %d due at once, want 1", got)
	}
	err = s.inTx(func(tx pgx.Tx) error { return s.Adopt(ctx, tx, "house", -1, nil) })
	if err == nil {
		t.Fatal("a negative spread was taken")
	}
}
