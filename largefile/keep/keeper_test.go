package keep_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"atoom.id/blob/copies"
	"atoom.id/largefile"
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
	// The wrong bytes, and the copy that is gone and that no store can give.
	w.said(copies.BadCopy, copies.BadCopy)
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

// Everything of a keeper that goes to its store or comes from it shares one speed; a listing and the question for one name do not.
func TestKeeperLimit(t *testing.T) {
	const size, rate = 256 << 10, 1 << 20 // a quarter of a second each way
	w := newWorld(t)
	content := bytes.Repeat([]byte("x"), size)
	wrong := bytes.Repeat([]byte("y"), size)
	h := largefile.NewHasher(0)
	_, _ = h.Write(content)
	sums := h.Sum()
	for _, name := range []string{"big", "other"} {
		w.files.record(keep.File{Path: name, Sums: sums}, "a", "b")
	}
	w.shelves["b"].set("big", content)
	w.files.set("b", "big", copies.Mark{Name: "big", Put: w.now(), Found: w.now()})
	k := w.keeper(func(o *keep.KeeperOptions) { o.BytesPerSecond = rate })
	// takes requires that call took the time of so many times the size.
	takes := func(what string, times int, call func() error) {
		t.Helper()
		start := time.Now()
		if err := call(); err != nil {
			t.Fatal(what, err)
		}
		if took := time.Since(start); took < time.Duration(times)*size*time.Second/rate {
			t.Errorf("%s: %d times %d bytes at %d a second took %v", what, times, size, rate, took)
		}
	}
	replace := func(name string) error { return k.Replace(ctx, name, opens(content)) }

	takes("what Copy sends", 1, func() error { return k.Copy(ctx) }) // "big" from b; "other" is nowhere
	w.pass(2 * time.Hour)
	takes("what ReadBack reads", 1, func() error { return k.ReadBack(ctx) })
	if err := w.files.Look(ctx, "a", "big"); err != nil {
		t.Fatal(err)
	}
	takes("what Copy reads", 1, func() error { return k.Copy(ctx) })
	takes("the upload of Replace", 1, func() error { return replace("other") })
	w.shelves["a"].set("big", wrong)
	takes("the reading and the upload of Replace", 2, func() error { return replace("big") })

	// One limit for both: a reading beside an upload of Replace, and the two take the time of both.
	w.shelves["a"].set("other", nil)
	w.files.set("a", "other", copies.Mark{Name: "other", Put: w.now(), Bad: true, Missing: true})
	w.pass(2 * time.Hour)
	began := make(chan struct{})
	w.shelves["a"].create = func(string) error { close(began); return nil }
	takes("an upload beside a reading", 2, func() error {
		done := make(chan error, 1)
		go func() { done <- replace("other") }()
		select {
		case <-began:
		case err := <-done:
			return fmt.Errorf("nothing was uploaded: %w", err)
		}
		return errors.Join(k.ReadBack(ctx), <-done)
	})
	w.shelves["a"].create = nil

	// The listing and the question for a name are not slowed: at one byte a second anything paced would not end.
	slow := w.keeper(func(o *keep.KeeperOptions) { o.BytesPerSecond, o.From = 1, nil })
	w.record("nowhere")
	short, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := errors.Join(slow.FindGone(short), slow.Copy(short)); err != nil {
		t.Fatal(err)
	}
}

// Wrong bytes under the name, where another store has a good copy: the copy is read against the record and marked bad, so that it
// comes to Replace and not to every round of Copy.
func TestCopyMarksWrongBytesBad(t *testing.T) {
	for name, start := range map[string]func(*world){"not there yet": func(*world) {}, "gone before": func(w *world) { w.missing("f") }} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.record("f")
			start(w)
			w.shelves["a"].set("f", []byte("rot"))
			w.shelves["b"].set("f", data("f"))
			w.files.set("b", "f", copies.Mark{Name: "f", Put: w.now()})
			k := w.keeper()
			if err := k.Copy(ctx); err != nil {
				t.Fatal(err)
			}
			if m := w.files.row("a", "f").mark; !m.Bad || m.Missing {
				t.Fatalf("the mark: %+v", m)
			}
			w.said(copies.Differs, copies.BadCopy)
			if len(w.shelves["a"].gone) != 0 {
				t.Error("deleted")
			}
			if err := replace(k, "f"); err != nil {
				t.Fatal(err)
			}
			w.isRight("f")
		})
	}
}

// A process may end between writing a finding and saying it, so each round says again what it passes: a bad copy, also one whose
// delete is waited for, and a missing one that no other store can give.
func TestAnAlertIsSaidAgain(t *testing.T) {
	w := newWorld(t)
	w.record("bad", "waited", "lost", "rotten source", "coming", "new")
	w.bad("bad")
	w.bad("waited")
	w.missing("lost")
	w.missing("rotten source")
	w.missing("coming")
	w.shelves["b"].set("coming", data("coming"))
	w.files.set("b", "coming", copies.Mark{Name: "coming", Put: w.now()})
	w.shelves["b"].set("rotten source", []byte("rot"))
	w.files.set("b", "rotten source", copies.Mark{Name: "rotten source", Put: w.now()})
	if ok, err := w.files.Permit(ctx, "a", "waited", w.files.row("a", "waited").rev, [16]byte{1}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	k := w.keeper()
	for round := range 2 {
		// The source that gives wrong bytes is an error of the round as well.
		if err := k.Copy(ctx); err == nil {
			t.Error("no error")
		}
		var said []string
		for _, a := range w.heard() {
			if a.Kind == copies.BadCopy {
				said = append(said, a.File)
			}
		}
		slices.Sort(said)
		if want := []string{"bad", "lost", "rotten source", "waited"}; !slices.Equal(said, want) {
			t.Errorf("round %d: %q", round, said)
		}
	}
	w.isRight("coming")
}

// A name whose question fails does not hold up the listing: the position moves, and the error is returned.
func TestFindGoneGoesOnPastAName(t *testing.T) {
	w := newWorld(t)
	w.record("broken", "gone")
	w.good("broken")
	w.good("gone")
	s := w.shelves["a"]
	s.set("broken", nil)
	s.set("gone", nil)
	for i := range 9 { // pages of two names, as the store of this test lists
		s.set(fmt.Sprintf("nobody/%d", i), []byte("x"))
	}
	s.stat = func(path string) error {
		if path == "broken" {
			return errBroken
		}
		return nil
	}
	w.pass(time.Minute)
	k := w.keeper()
	if err := k.FindGone(ctx); err == nil {
		t.Fatal("no error")
	}
	if at, unknown, _ := w.files.Listing(ctx, "a"); at == "" || unknown == 0 {
		t.Fatalf("the listing did not move: %q, %d unknown", at, unknown)
	}
	for range 100 {
		if at, _, _ := w.files.Listing(ctx, "a"); at == "" {
			break
		}
		if err := k.FindGone(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if !w.files.row("a", "gone").mark.Missing || w.files.row("a", "broken").mark.Bad {
		t.Error("the marks")
	}
	var said int64
	for _, a := range w.heard() {
		if a.Kind == copies.Unknown {
			said = a.Count
		}
	}
	if said != 9 {
		t.Errorf("%d unknown", said)
	}
}

// A call about one file does not wait while another call of the same Keeper reads another file.
func TestReplaceWaitsForNoOtherFile(t *testing.T) {
	w := newWorld(t)
	w.record("big", "f")
	w.good("big")
	w.missing("f")
	w.pass(2 * time.Hour)
	inside, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	w.shelves["a"].open = func(path string) error {
		if path == "big" {
			once.Do(func() { close(inside) })
			<-release
		}
		return nil
	}
	k := w.keeper()
	read := make(chan error, 1)
	go func() { read <- k.ReadBack(ctx) }()
	<-inside
	done := make(chan error, 1)
	go func() { done <- replace(k, "f") }()
	select {
	case err := <-done:
		close(release)
		if err != nil {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		close(release)
		t.Error("Replace waited for the reading of another file")
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if err := <-read; err != nil {
		t.Error(err)
	}
	w.isRight("f")
	w.isRight("big")
}

// ends notes the calls that write what is known: how long each may take when the caller's context has no end.
type ends struct {
	keep.Files
	mu   sync.Mutex
	took map[string]time.Duration // the time until the deadline; 0: none
}

func (e *ends) note(c context.Context, call string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var left time.Duration
	if at, ok := c.Deadline(); ok {
		left = time.Until(at)
	}
	e.took[call] = left
}

func (e *ends) PutMark(c context.Context, store, name string, m copies.Mark, rev int64) (bool, error) {
	e.note(c, "PutMark")
	return e.Files.PutMark(c, store, name, m, rev)
}

func (e *ends) Answered(c context.Context, store, name string, id [16]byte, deleted bool) error {
	e.note(c, "Answered")
	return e.Files.Answered(c, store, name, id, deleted)
}

// The writes that go on after the caller has given up have an end of their own.
func TestWritesHaveADeadline(t *testing.T) {
	w := newWorld(t)
	w.record("read", "put", "deleted")
	w.good("read")
	w.missing("put")
	w.bad("deleted")
	w.pass(2 * time.Hour)
	e := &ends{Files: w.files, took: map[string]time.Duration{}}
	k := w.keeper(func(o *keep.KeeperOptions) { o.Files = e })
	for _, step := range []struct {
		call string
		run  func() error
	}{
		{"PutMark", func() error { return k.ReadBack(ctx) }},
		{"PutMark", func() error { return replace(k, "put") }},
		{"Answered", func() error { return replace(k, "deleted") }},
	} {
		clear(e.took)
		if err := step.run(); err != nil {
			t.Fatal(err)
		}
		if left := e.took[step.call]; left <= 0 || left > 10*time.Second {
			t.Errorf("%s may take %v", step.call, left)
		}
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
		"a negative speed":   func(o *keep.KeeperOptions) { o.BytesPerSecond = -1 },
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
