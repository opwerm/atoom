package keep_test

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"atoom.id/blob/copies"
	"atoom.id/largefile/keep"
)

func TestCopyFromAnotherStore(t *testing.T) {
	w := newWorld(t)
	w.record("f", "g")
	for _, n := range []string{"f", "g"} {
		w.shelves["b"].set(n, data(n))
		w.shelves["c"].set(n, data(n))
		w.files.set("b", n, copies.Mark{Name: n, Put: w.now()})
		w.files.set("c", n, copies.Mark{Name: n, Put: w.now()})
	}
	w.missing("g")
	// The nearest store gives wrong bytes: the next one is asked, and the wrong one is looked at soon.
	w.shelves["b"].set("f", []byte("rot"))
	k := w.keeper()
	if err := k.Copy(ctx); err != nil {
		t.Fatal(err)
	}
	w.isRight("f")
	w.isRight("g")
	if !w.files.row("b", "f").look || w.files.row("b", "g").look || w.files.row("c", "f").look {
		t.Error("who is looked at")
	}
	if w.shelves["c"].count("open") == 0 {
		t.Error("the far store was not asked")
	}
	w.said()
}

func TestCopyReadsWhatIsThere(t *testing.T) {
	w := newWorld(t)
	w.record("right", "wrong", "absent", "gone")
	s := w.shelves["a"]
	s.set("right", data("right"))
	s.set("wrong", []byte("rot"))
	w.missing("gone")
	w.record("back")
	w.missing("back")
	s.set("back", data("back"))
	w.pass(time.Minute)
	k := w.keeper()
	if err := k.Copy(ctx); err != nil {
		t.Fatal(err)
	}
	w.isRight("right")
	w.isRight("back")
	// A copy that is there again is a new one for a listing that began before.
	if m := w.files.row("a", "back").mark; !m.Put.Equal(w.now()) {
		t.Errorf("back: put %v", m.Put)
	}
	if m := w.files.row("a", "wrong").mark; !m.Bad || m.Missing {
		t.Errorf("wrong: %+v", m)
	}
	if !w.files.row("a", "absent").mark.Put.IsZero() || !w.files.row("a", "gone").mark.Missing {
		t.Error("what is not there was marked")
	}
	if s.count("create") != 0 {
		t.Error("uploaded from nowhere")
	}
	// The one alert is that of the wrong bytes: a copy that waits for Replace says nothing.
	w.said(copies.BadCopy)
}

// A copy that somebody asked to look at is read.
func TestCopyLooks(t *testing.T) {
	w := newWorld(t)
	w.record("f")
	w.good("f")
	w.shelves["a"].set("f", []byte("rot"))
	k := w.keeper()
	if err := k.Copy(ctx); err != nil {
		t.Fatal(err)
	}
	w.said()
	if err := w.files.Look(ctx, "a", "f"); err != nil {
		t.Fatal(err)
	}
	if err := k.Copy(ctx); err != nil {
		t.Fatal(err)
	}
	if r := w.files.row("a", "f"); !r.mark.Bad || r.look {
		t.Errorf("%+v", r)
	}
	w.said(copies.BadCopy)
}

// A round takes 100 files and the next goes on behind them.
func TestAStuckFileHoldsUpNothing(t *testing.T) {
	w := newWorld(t)
	for i := range 300 {
		n := fmt.Sprintf("stuck/%03d", i)
		w.record(n)
		if i%2 == 0 {
			w.bad(n)
		} else {
			w.missing(n)
		}
	}
	w.record("new")
	w.shelves["b"].set("new", data("new"))
	w.files.set("b", "new", copies.Mark{Name: "new", Put: w.now()})
	k := w.keeper()
	for range 4 {
		if err := k.Copy(ctx); err != nil {
			t.Fatal(err)
		}
	}
	w.isRight("new")
	// After the last one it starts from the front.
	w.shelves["a"].set("stuck/001", data("stuck/001"))
	if err := k.Copy(ctx); err != nil {
		t.Fatal(err)
	}
	w.isRight("stuck/001")
}

func TestReadBack(t *testing.T) {
	w := newWorld(t)
	for i := range 101 {
		n := fmt.Sprintf("away/%03d", i)
		w.record(n)
		w.files.set("a", n, copies.Mark{Name: n, Put: w.now()})
	}
	w.record("rot", "fine", "fresh")
	w.files.set("a", "rot", copies.Mark{Name: "rot", Put: w.now(), Found: w.now()})
	w.files.set("a", "fine", copies.Mark{Name: "fine", Put: w.now(), Found: w.now()})
	w.pass(2 * time.Hour)
	w.good("fresh")
	s := w.shelves["a"]
	s.set("rot", []byte("rot"))
	s.set("fine", data("fine"))
	s.open = func(p string) error {
		if p[0] == 'a' {
			return errBroken
		}
		return nil
	}
	k := w.keeper()
	// The first round meets only copies that are not read, and the second goes on behind them.
	if err := k.ReadBack(ctx); err == nil {
		t.Fatal("no error")
	}
	if err := k.ReadBack(ctx); err == nil {
		t.Fatal("no error")
	}
	if m := w.files.row("a", "rot").mark; !m.Bad {
		t.Error("the rot was not found")
	}
	if m := w.files.row("a", "fine").mark; !m.Found.Equal(w.now()) {
		t.Error("no new date")
	}
	if m := w.files.row("a", "away/000").mark; m.Bad {
		t.Error("no answer made it bad")
	}
	if s.count("open") != 103 {
		t.Errorf("%d opens: what is not due was read", s.count("open"))
	}
	w.said(copies.BadCopy)
}

// The mark changes while the store is asked: the finding is dropped, and its alert with it.
func TestAnOldFindingIsDropped(t *testing.T) {
	w := newWorld(t)
	w.record("f")
	w.good("f")
	s := w.shelves["a"]
	s.set("f", []byte("rot"))
	s.open = func(string) error {
		s.open = nil
		w.files.set("a", "f", copies.Mark{Name: "f", Put: w.now()})
		return nil
	}
	w.pass(2 * time.Hour)
	if err := w.keeper().ReadBack(ctx); err != nil {
		t.Fatal(err)
	}
	if m := w.files.row("a", "f").mark; m.Bad {
		t.Errorf("%+v", m)
	}
	w.said()
}

// findAll runs the listing to its end.
func findAll(t *testing.T, w *world, k *keep.Keeper) {
	t.Helper()
	for range 2000 {
		if err := k.FindGone(ctx); err != nil {
			t.Fatal(err)
		}
		if at, _, _ := w.files.Listing(ctx, "a"); at == "" {
			return
		}
	}
	t.Fatal("the listing does not end")
}

func TestFindGone(t *testing.T) {
	w := newWorld(t)
	w.record("a1", "a2", "a3", "a4")
	for _, n := range []string{"a1", "a2", "a3", "a4"} {
		w.good(n)
	}
	w.files.reserve(fileOf("z-reserved"))
	w.shelves["a"].set("z-reserved", data("z-reserved"))
	w.pass(time.Minute)
	w.shelves["a"].set("a2", nil)
	w.shelves["a"].set("a3", []byte("other size"))
	findAll(t, w, w.keeper())
	for n, want := range map[string]struct{ bad, missing bool }{"a1": {}, "a2": {true, true}, "a3": {true, false}, "a4": {}} {
		if m := w.files.row("a", n).mark; m.Bad != want.bad || m.Missing != want.missing {
			t.Errorf("%s: %+v", n, m)
		}
	}
	w.said(copies.BadCopy, copies.BadCopy)
}

// A finding of the listing is dropped when the mark was changed, with its alert.
func TestAnOldListingIsDropped(t *testing.T) {
	w := newWorld(t)
	w.record("f")
	w.good("f")
	w.pass(time.Minute)
	w.shelves["a"].set("f", nil)
	w.files.on = func(c string) error {
		if c == "PutMark" {
			w.files.on = nil
			w.files.set("a", "f", w.files.row("a", "f").mark)
		}
		return nil
	}
	findAll(t, w, w.keeper())
	if w.files.row("a", "f").mark.Bad {
		t.Error("an old finding was written")
	}
	w.said()
}

// Much that is gone stops the call, and the next goes on behind it.
func TestMuchGone(t *testing.T) {
	w := newWorld(t)
	for i := range 150 {
		n := fmt.Sprintf("f%03d", i)
		w.record(n)
		w.good(n)
		w.shelves["a"].set(n, nil)
	}
	w.pass(time.Minute)
	k := w.keeper()
	if err := k.FindGone(ctx); !errors.Is(err, copies.ErrMuchGone) {
		t.Fatal(err)
	}
	if err := k.FindGone(ctx); err != nil {
		t.Fatal(err)
	}
	if !w.files.row("a", "f149").mark.Missing {
		t.Error("the rest was not found")
	}
}

func TestUnknownIsOneAlert(t *testing.T) {
	w := newWorld(t)
	for i := range 1000 {
		w.shelves["a"].set(fmt.Sprintf("u/%04d", i), []byte("x"))
	}
	w.record("u/0500x")
	w.good("u/0500x")
	k := w.keeper()
	// The process ends in the middle, and another goes on: nothing is counted twice.
	for range 100 {
		if err := k.FindGone(ctx); err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	w.files.on = func(c string) error {
		if c == "SetListing" && n == 0 {
			n++
			return errStopped
		}
		return nil
	}
	if err := k.FindGone(ctx); !errors.Is(err, errStopped) {
		t.Fatal(err)
	}
	w.said()
	findAll(t, w, w.keeper())
	got := w.heard()
	want := keep.Alert{Alert: copies.Alert{Kind: copies.Unknown, Store: "a"}, Count: 1000}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("%+v", got)
	}
	var names []string
	if err := k.Unknown(ctx, func(e copies.Entry) error { names = append(names, e.Name); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(names) != 1000 || !slices.IsSorted(names) || slices.Contains(names, "u/0500x") {
		t.Errorf("%d names", len(names))
	}
	if err := k.Unknown(ctx, func(copies.Entry) error { return errStopped }); !errors.Is(err, errStopped) {
		t.Fatal(err)
	}
}

// Two processes go through one store. A page that both read counts once.
func TestTwoLoopsOfOneStore(t *testing.T) {
	w := newWorld(t)
	for i := range 9 {
		w.shelves["a"].set(fmt.Sprintf("u/%d", i), []byte("x"))
	}
	w.record("v")
	w.good("v")
	w.pass(time.Minute)
	w.shelves["a"].set("v", nil)
	one, two := w.keeper(), w.keeper()
	// While one lists a page, the other does the whole call for the same page.
	var inner sync.Mutex
	w.shelves["a"].list = func(string) error {
		if !inner.TryLock() {
			return nil
		}
		defer inner.Unlock()
		return two.FindGone(ctx)
	}
	findAll(t, w, one)
	got := w.heard()
	slices.SortFunc(got, func(a, b keep.Alert) int { return int(a.Count - b.Count) })
	if len(got) != 2 || got[0].Kind != copies.BadCopy || got[1].Kind != copies.Unknown || got[1].Count != 9 {
		t.Fatalf("%+v", got)
	}
	if !w.files.row("a", "v").mark.Missing {
		t.Error("v")
	}
}

func TestKeeperOptions(t *testing.T) {
	w := newWorld(t)
	for name, change := range map[string]func(*keep.KeeperOptions){
		"no name":            func(o *keep.KeeperOptions) { o.Name = "" },
		"no client":          func(o *keep.KeeperOptions) { o.Client = nil },
		"no files":           func(o *keep.KeeperOptions) { o.Files = nil },
		"no word":            func(o *keep.KeeperOptions) { o.Word = "" },
		"a negative time":    func(o *keep.KeeperOptions) { o.ReadBack = -1 },
		"from itself":        func(o *keep.KeeperOptions) { o.From = []keep.Copy{{Name: "a", Client: w.clients["b"]}} },
		"from without a one": func(o *keep.KeeperOptions) { o.From = []keep.Copy{{Name: "b"}} },
		"from twice":         func(o *keep.KeeperOptions) { o.From = append(o.From, o.From[0]) },
	} {
		o := keep.KeeperOptions{
			Name: "a", Client: w.clients["a"], Word: copies.Home, Files: w.files, From: []keep.Copy{{Name: "b", Client: w.clients["b"]}},
		}
		change(&o)
		if _, err := keep.NewKeeper(o); err == nil {
			t.Error(name)
		}
	}
}
