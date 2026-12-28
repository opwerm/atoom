package copies_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"atoom.id/blob/copies"
)

// The tests are named for the numbered points of record 0089.

var ctx = context.Background()

func alert(k copies.Kind, store, l, file string) copies.Alert {
	return copies.Alert{Kind: k, Store: store, Line: l, File: file}
}

func wantAlerts(t *testing.T, got []copies.Alert, want ...copies.Alert) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("alerts %v; want %v", got, want)
	}
}

func wantFiles(t *testing.T, what string, f *fake, want map[string]string) {
	t.Helper()
	if got := f.has(); !maps.Equal(got, want) {
		t.Errorf("%s holds %v; want %v", what, got, want)
	}
}

// Point 1: the source is asked for each file and each try, so that a host may take a good copy from another store.
type fallback struct{ first, second copies.Source }

func (f fallback) Open(ctx context.Context, name string) (io.ReadCloser, error) {
	r, err := f.first.Open(ctx, name)
	if errors.Is(err, copies.ErrAbsent) {
		return f.second.Open(ctx, name)
	}
	return r, err
}

func TestPoint1TheSourceIsChosenForEachFile(t *testing.T) {
	first, second, dst := newFake("a", "1"), newFake("b", "2"), newFake()
	c, err := copies.New(copies.Options{
		Source: fallback{first, second}, State: copies.NewMemoryState(),
		Targets: []copies.Target{{Name: "home", Word: copies.Home, Store: dst}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Copy(ctx, []copies.Line{line("log", "a", "1", "b", "2")}); err != nil {
		t.Fatal(err)
	}
	wantFiles(t, "the store", dst, map[string]string{"a": "1", "b": "2"})
}

// Point 2: the words, from the stores the host names, each with the date it was put there and the date it was last read back.
func TestPoint2WordsAndDates(t *testing.T) {
	b := newBench(t, "a", "1")
	l := line("log", "a", "1")
	put := b.clock.now()
	b.out.down = true
	if err := b.c.Copy(ctx, []copies.Line{l}); !errors.Is(err, errDown) {
		t.Fatalf("a store away: %v", err)
	}
	r := b.report(t, l)
	if !r.Has("log", "a", copies.Home) || r.Has("log", "a", copies.Outside) {
		t.Fatalf("home and not outside: %+v", r.Files)
	}
	if e := b.entry(t, "home", l, "a"); e.Put != put || !e.Found.IsZero() || e.Word != copies.Home {
		t.Fatalf("%+v", e)
	}
	b.out.down = false
	later := b.clock.add(time.Minute)
	b.copy(t, l)
	if e := b.entry(t, "out", l, "a"); e.Put != later || !e.Has {
		t.Fatalf("%+v", e)
	}

	// A copy that was never read is due at once; one that was is due after the store's own interval.
	read := func(store string) {
		t.Helper()
		if err := b.c.ReadBack(ctx, store, []copies.Line{l}); err != nil {
			t.Fatal(err)
		}
	}
	first := b.clock.add(time.Minute)
	read("home")
	read("out")
	second := b.clock.add(2 * time.Hour)
	read("home")
	read("out")
	if e := b.entry(t, "home", l, "a"); e.Found != second || e.Put != put {
		t.Fatalf("home is read every hour: %+v", e)
	}
	if e := b.entry(t, "out", l, "a"); e.Found != first {
		t.Fatalf("outside is read once a day: %+v", e)
	}
}

// Point 2: a word that two stores make needs both.
func TestPoint2AWordNeedsEveryStoreThatMakesIt(t *testing.T) {
	one, two := newFake(), newFake()
	two.down = true
	l := line("log", "a", "1")
	c, err := copies.New(copies.Options{
		Source: newFake("a", "1"), State: copies.NewMemoryState(),
		Targets: []copies.Target{{Name: "one", Word: copies.Home, Store: one}, {Name: "two", Word: copies.Home, Store: two}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Copy(ctx, []copies.Line{l})
	r, err := c.Report(ctx, []copies.Line{l})
	if err != nil || r.Has("log", "a", copies.Home) {
		t.Fatalf("%v %+v", err, r.Files)
	}
	two.down = false
	if err := c.Copy(ctx, []copies.Line{l}); err != nil {
		t.Fatal(err)
	}
	if r, _ = c.Report(ctx, []copies.Line{l}); !r.Has("log", "a", copies.Home) || r.Has("log", "a", copies.Outside) {
		t.Fatalf("%+v", r.Files)
	}
}

// Point 3: a line is copied in order; a file that cannot be copied holds up its line, and no other.
func TestPoint3AStuckFileHoldsUpItsLineOnly(t *testing.T) {
	b := newBench(t, "a1", "1", "a3", "3", "b1", "x")
	stuck := line("a", "a1", "1", "a2", "2", "a3", "3")
	free := line("b", "b1", "x")
	b.copy(t, stuck, free)
	wantAlerts(t, b.heard(), alert(copies.SourceMissing, "home", "a", "a2"), alert(copies.SourceMissing, "out", "a", "a2"))
	wantFiles(t, "home", b.home, map[string]string{"a1": "1", "b1": "x"})
	if w := b.words(t, copies.Outside, stuck); w != "a1" {
		t.Fatalf("outside: %q", w)
	}
	if w := b.words(t, copies.Outside, free); w != "b1" {
		t.Fatalf("outside: %q", w)
	}
	b.src.set("a2", "2")
	b.copy(t, stuck, free)
	wantAlerts(t, b.heard())
	if w := b.words(t, copies.Outside, stuck); w != "a1 a2 a3" {
		t.Fatalf("outside: %q", w)
	}
}

// Point 3: a later file has no word while an earlier one of its line has lost it, though it is there.
func TestPoint3NoWordPastAFileThatLostIt(t *testing.T) {
	b := newBench(t, "a", "1", "b", "2", "c", "3")
	l := line("log", "a", "1", "b", "2", "c", "3")
	b.copy(t, l)
	b.home.set("b", "X")
	if err := b.c.ReadBack(ctx, "home", []copies.Line{l}); err != nil {
		t.Fatal(err)
	}
	if w := b.words(t, copies.Home, l); w != "a" {
		t.Fatalf("home: %q", w)
	}
	if w := b.words(t, copies.Outside, l); w != "a b c" {
		t.Fatalf("outside: %q", w)
	}
	if e := b.entry(t, "home", l, "c"); e.Has || e.Bad || e.Put.IsZero() {
		t.Fatalf("%+v", e)
	}
}

// Point 4: a file that went bad at the source is not copied, and the line stops; a copy that goes bad is blamed, and not the source.
func TestPoint4TheSourceAndTheCopiesAreChecked(t *testing.T) {
	for what, bad := range map[string]string{"other bytes": "X", "shorter": "", "longer": "22"} {
		t.Run(what, func(t *testing.T) {
			b := newBench(t, "a", "1", "b", bad, "c", "3")
			l := line("log", "a", "1", "b", "2", "c", "3")
			b.copy(t, l)
			wantAlerts(t, b.heard(), alert(copies.BadSource, "home", "log", "b"), alert(copies.BadSource, "out", "log", "b"))
			wantFiles(t, "outside", b.out, map[string]string{"a": "1"})
			if b.out.creates != 1 {
				t.Errorf("%d creates: a bad file was sent", b.out.creates)
			}
		})
	}
}

// Point 4: a source that changes between the check and the sending is not kept.
type changing struct {
	*fake
	opens int
}

func (c *changing) Open(ctx context.Context, name string) (io.ReadCloser, error) {
	if c.opens++; c.opens > 1 {
		c.set(name, c.next(name))
	}
	return c.fake.Open(ctx, name)
}

func (c *changing) next(name string) string { return strings.Repeat("Z", len(c.has()[name])) }

func TestPoint4ASourceThatChangesWhileItIsSent(t *testing.T) {
	for _, data := range []string{"content", strings.Repeat("long ", 100_000)} {
		dst := newFake()
		var alerts []copies.Alert
		c, err := copies.New(copies.Options{
			Source: &changing{fake: newFake("a", data)}, State: copies.NewMemoryState(),
			Alert:   func(a copies.Alert) { alerts = append(alerts, a) },
			Targets: []copies.Target{{Name: "home", Word: copies.Home, Store: dst}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Copy(ctx, []copies.Line{line("log", "a", data)}); err != nil {
			t.Fatal(err)
		}
		wantAlerts(t, alerts, alert(copies.BadSource, "home", "log", "a"))
		wantFiles(t, "the store", dst, map[string]string{})
	}
}

// Point 5: a name that is there with other bytes stops the line and raises an alert, is never counted and never written over.
func TestPoint5OtherBytesUnderTheName(t *testing.T) {
	rows := map[string]func(t *testing.T, b *bench, l copies.Line){
		// The state knows nothing of the line, and the listing finds the name.
		"found by listing": func(t *testing.T, b *bench, l copies.Line) { b.out.set("b", "other"); b.copy(t, l) },
		// The state knows the first file, and the store answers that the second name is taken.
		"answered as taken": func(t *testing.T, b *bench, l copies.Line) {
			first := l
			first.Files = l.Files[:1]
			b.copy(t, first)
			b.out.set("b", "other")
			b.copy(t, l)
		},
	}
	for what, run := range rows {
		t.Run(what, func(t *testing.T) {
			b := newBench(t, "a", "1", "b", "2", "c", "3")
			l := line("log", "a", "1", "b", "2", "c", "3")
			run(t, b, l)
			wantAlerts(t, b.heard(), alert(copies.Differs, "out", "log", "b"))
			wantFiles(t, "outside", b.out, map[string]string{"a": "1", "b": "other"})
			if w := b.words(t, copies.Outside, l); w != "a" {
				t.Errorf("outside: %q", w)
			}
			if w := b.words(t, copies.Home, l); w != "a b c" {
				t.Errorf("home: %q", w)
			}
			b.copy(t, l)
			wantAlerts(t, b.heard(), alert(copies.Differs, "out", "log", "b"))
		})
	}
}

// Point 5: a name that is there with the same bytes is counted.
func TestPoint5TheSameBytesAreCounted(t *testing.T) {
	b := newBench(t, "a", "1", "b", "2")
	l := line("log", "a", "1", "b", "2")
	first := l
	first.Files = l.Files[:1]
	b.copy(t, first)
	b.out.set("b", "2")
	b.copy(t, l)
	wantAlerts(t, b.heard())
	if e := b.entry(t, "out", l, "b"); !e.Has || e.Found.IsZero() {
		t.Fatalf("there, and read: %+v", e)
	}
}

// Point 6: nothing is replaced; a damaged copy loses its word, and gets it back when the host repairs it and asks.
func TestPoint6ADamagedCopyStaysUntilTheHostRepairsIt(t *testing.T) {
	b := newBench(t, "a", "1", "b", "2")
	l := line("log", "a", "1", "b", "2")
	b.copy(t, l)
	put := b.clock.now()
	b.out.set("a", "rot")
	b.clock.add(time.Minute)
	if err := b.c.ReadBack(ctx, "out", []copies.Line{l}); err != nil {
		t.Fatal(err)
	}
	wantAlerts(t, b.heard(), alert(copies.BadCopy, "out", "log", "a"))
	b.copy(t, l)
	wantFiles(t, "outside", b.out, map[string]string{"a": "rot", "b": "2"})
	if w := b.words(t, copies.Outside, l); w != "" {
		t.Fatalf("outside: %q", w)
	}
	// Asked before the repair, the answer is the same.
	if err := b.c.LookAgain(ctx, "out", l, "a"); err != nil {
		t.Fatal(err)
	}
	wantAlerts(t, b.heard(), alert(copies.BadCopy, "out", "log", "a"))

	b.out.set("a", "1")
	back := b.clock.add(time.Minute)
	if err := b.c.LookAgain(ctx, "out", l, "a"); err != nil {
		t.Fatal(err)
	}
	wantAlerts(t, b.heard())
	if w := b.words(t, copies.Outside, l); w != "a b" {
		t.Fatalf("outside: %q", w)
	}
	if e := b.entry(t, "out", l, "a"); e.Bad || e.Found != back || e.Put != put {
		t.Fatalf("%+v", e)
	}
	if err := b.c.LookAgain(ctx, "out", l, "none"); !errors.Is(err, copies.ErrNotCopied) {
		t.Fatalf("a file with no mark: %v", err)
	}
}

// Point 7: a lost state is found again by listing and comparing, and nothing is sent that is there.
func TestPoint7ALostStateIsRebuilt(t *testing.T) {
	b := newBench(t, "a", "1", "b", "2", "c", "3")
	l := line("log", "a", "1", "b", "2", "c", "3")
	b.copy(t, l)
	b.state = copies.NewMemoryState()
	b.open(t)
	b.out.creates, b.out.lists = 0, 0
	// The source may be gone by then: a copy that is there is compared with what the host says of the file.
	b.src.remove("a")
	b.copy(t, l)
	wantAlerts(t, b.heard())
	if b.out.creates != 0 || b.out.lists != 1 {
		t.Fatalf("%d creates, %d lists", b.out.creates, b.out.lists)
	}
	if w := b.words(t, copies.Outside, l); w != "a b c" {
		t.Fatalf("outside: %q", w)
	}
}

// Point 7: a finished line costs its record: no store is called and no file is opened.
func TestPoint7AFinishedLineCostsNothing(t *testing.T) {
	b := newBench(t, "a", "1")
	lines := []copies.Line{line("log", "a", "1")}
	b.copy(t, lines...)
	b.src.calls, b.home.calls, b.out.calls = 0, 0, 0
	b.copy(t, lines...)
	if b.src.calls+b.home.calls+b.out.calls != 0 {
		t.Fatalf("calls: %d %d %d", b.src.calls, b.home.calls, b.out.calls)
	}
}

// Point 7: the state in a file is there after a restart, and a state file that is gone is an empty one.
func TestPoint7TheStateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	b := newBench(t, "a", "1")
	open := func() {
		t.Helper()
		s, err := copies.NewFileState(path)
		if err != nil {
			t.Fatal(err)
		}
		b.state = s
		b.open(t)
	}
	open()
	l := line("log", "a", "1")
	b.copy(t, l)
	before := b.report(t, l)
	open()
	if after := b.report(t, l); !slices.EqualFunc(before.Files, after.Files, func(x, y copies.FileReport) bool {
		return x.Has == y.Has && x.Put.Equal(y.Put) && x.Found.Equal(y.Found)
	}) || !after.Has("log", "a", copies.Outside) {
		t.Fatalf("%+v; want %+v", after.Files, before.Files)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Fatalf("temporary files were left: %v %v", entries, err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := copies.NewFileState(path); err == nil {
		t.Fatal("half a file was taken for a state")
	}
}

// Point 8: each store runs by itself, and the age of the oldest file that is not outside grows.
func TestPoint8ASlowStoreHoldsUpNoOther(t *testing.T) {
	b := newBench(t, "a", "1", "b", "2")
	l := line("log", "a", "1", "b", "2")
	b.out.hold = make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- b.c.Copy(ctx, []copies.Line{l}) }()
	deadline := time.Now().Add(10 * time.Second)
	for len(b.home.has()) != 2 {
		if time.Now().After(deadline) {
			t.Fatal("the store in the house waits for the one outside")
		}
		time.Sleep(time.Millisecond)
	}
	// The report does not wait for the pass either. "a" was completed at start, an hour ago.
	if age := b.report(t, l).OldestNotOutside; age != time.Hour {
		t.Fatalf("age %s", age)
	}
	close(b.out.hold)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if age := b.report(t, l).OldestNotOutside; age != 0 {
		t.Fatalf("age %s", age)
	}
}

// A store that goes away in the middle: what arrived keeps its word, and the rest follows when it is back.
func TestAStoreThatGoesAwayInTheMiddle(t *testing.T) {
	b := newBench(t, "a", "1", "b", "2", "c", "3")
	l := line("log", "a", "1", "b", "2", "c", "3")
	b.out.downAfter = 1
	if err := b.c.Copy(ctx, []copies.Line{l}); !errors.Is(err, errDown) {
		t.Fatal(err)
	}
	if w := b.words(t, copies.Outside, l); w != "a" {
		t.Fatalf("outside: %q", w)
	}
	if age := b.report(t, l).OldestNotOutside; age != 59*time.Minute {
		t.Fatalf("age %s", age)
	}
	b.out.down = false
	b.copy(t, l)
	wantAlerts(t, b.heard())
	wantFiles(t, "outside", b.out, map[string]string{"a": "1", "b": "2", "c": "3"})
}

// A store that comes back empty, or older than it was: reading back takes the words, and the next pass adds what is gone.
func TestAStoreThatComesBackEmptyOrOlder(t *testing.T) {
	rows := map[string]struct {
		gone []string
		left string
	}{
		"empty": {[]string{"a", "b", "c"}, ""},
		"older": {[]string{"b", "c"}, "a"},
		"holed": {[]string{"b"}, "a"},
	}
	for what, r := range rows {
		t.Run(what, func(t *testing.T) {
			b := newBench(t, "a", "1", "b", "2", "c", "3")
			l := line("log", "a", "1", "b", "2", "c", "3")
			b.copy(t, l)
			for _, name := range r.gone {
				b.out.remove(name)
			}
			if err := b.c.ReadBack(ctx, "out", []copies.Line{l}); err != nil {
				t.Fatal(err)
			}
			if got := len(b.heard()); got != len(r.gone) {
				t.Fatalf("%d alerts, %d files gone", got, len(r.gone))
			}
			if w := b.words(t, copies.Outside, l); w != r.left {
				t.Fatalf("outside: %q", w)
			}
			b.out.creates = 0
			b.copy(t, l)
			if b.out.creates != len(r.gone) {
				t.Fatalf("%d creates for %d files gone", b.out.creates, len(r.gone))
			}
			wantFiles(t, "outside", b.out, map[string]string{"a": "1", "b": "2", "c": "3"})
			if w := b.words(t, copies.Outside, l); w != "a b c" {
				t.Fatalf("outside: %q", w)
			}
		})
	}
}

// A store that comes back empty while the state is lost too is filled again.
func TestAnEmptyStoreAndALostState(t *testing.T) {
	b := newBench(t, "a", "1", "b", "2")
	l := line("log", "a", "1", "b", "2")
	b.copy(t, l)
	b.out.remove("a")
	b.out.remove("b")
	b.state = copies.NewMemoryState()
	b.open(t)
	b.copy(t, l)
	wantFiles(t, "outside", b.out, map[string]string{"a": "1", "b": "2"})
}

// A call that never returns ends at the timeout, and the next line goes on.
func TestACallThatHangsHoldsUpItsLine(t *testing.T) {
	src, dst := newFake("a", "1", "b", "2"), newFake()
	c, err := copies.New(copies.Options{
		Source: src, State: copies.NewMemoryState(), Idle: 50 * time.Millisecond,
		Targets: []copies.Target{{Name: "out", Word: copies.Outside, Store: &hanging{dst}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = c.Copy(ctx, []copies.Line{line("a", "a", "1"), line("b", "b", "2")})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	wantFiles(t, "the store", dst, map[string]string{"b": "2"})
}

type hanging struct{ *fake }

func (h *hanging) Create(ctx context.Context, f copies.File, r io.Reader) error {
	if f.Name == "a" {
		<-ctx.Done()
		return ctx.Err()
	}
	return h.fake.Create(ctx, f, r)
}

// Point 9: beside a receiver the library reads its directory: it finds what arrived, sets the second date, and sends it on.
func TestPoint9BesideAReceiver(t *testing.T) {
	disk := t.TempDir()
	put := func(name, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(disk, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(disk, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out := newFake()
	var alerts []copies.Alert
	clk := &clock{t: start.Add(time.Hour)}
	c, err := copies.New(copies.Options{
		Source: copies.Dir(disk), State: copies.NewMemoryState(), Now: clk.now,
		Alert: func(a copies.Alert) { alerts = append(alerts, a) },
		Targets: []copies.Target{
			{Name: "house", Word: copies.Home, Store: copies.Dir(disk), LookOnly: true, ReadBack: time.Hour},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	outside, err := copies.New(copies.Options{
		Source: copies.Dir(disk), State: copies.NewMemoryState(),
		Targets: []copies.Target{{Name: "out", Word: copies.Outside, Store: out}},
	})
	if err != nil {
		t.Fatal(err)
	}
	l := line("log", "log/a", "1", "log/b", "2")
	lines := []copies.Line{l}
	put("log/a", "1")
	// What has not arrived yet is no alert.
	if err := c.Copy(ctx, lines); err != nil {
		t.Fatal(err)
	}
	wantAlerts(t, alerts)
	r, err := c.Report(ctx, lines)
	if err != nil || !r.Has("log", "log/a", copies.Home) || r.Has("log", "log/b", copies.Home) || r.Files[0].Found != clk.now() {
		t.Fatalf("%v %+v", err, r.Files)
	}
	put("log/b", "2")
	if err := errors.Join(c.Copy(ctx, lines), outside.Copy(ctx, lines)); err != nil {
		t.Fatal(err)
	}
	wantFiles(t, "outside", out, map[string]string{"log/a": "1", "log/b": "2"})

	// Gone from the disk: the word is taken back, and returns when the file does.
	if err := os.Remove(filepath.Join(disk, "log/a")); err != nil {
		t.Fatal(err)
	}
	clk.add(2 * time.Hour)
	if err := errors.Join(c.ReadBack(ctx, "house", lines), c.Copy(ctx, lines)); err != nil {
		t.Fatal(err)
	}
	wantAlerts(t, alerts, alert(copies.BadCopy, "house", "log", "log/a"))
	put("log/a", "1")
	if err := c.Copy(ctx, lines); err != nil {
		t.Fatal(err)
	}
	if r, err = c.Report(ctx, lines); err != nil || !r.Has("log", "log/b", copies.Home) {
		t.Fatalf("%v %+v", err, r.Files)
	}
}

func TestADirectory(t *testing.T) {
	disk := t.TempDir()
	for _, name := range []string{"log/a", "log/.tmp-1", ".hidden/x", "b"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(disk, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(disk, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d := copies.Dir(disk)
	page, next, err := d.List(ctx, "")
	if err != nil || next != "" || !slices.Equal(page, []copies.Entry{{Name: "b", Size: 1}, {Name: "log/a", Size: 1}}) {
		t.Fatalf("listed %v %q %v", page, next, err)
	}
	// After a name, and in the order of the bytes, not of the directories.
	for _, name := range []string{"log-x", "log/z/y", "m"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(disk, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(disk, name), []byte("xy"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	page, _, err = d.List(ctx, "log-x")
	if err != nil || !slices.Equal(page, []copies.Entry{{Name: "log/a", Size: 1}, {Name: "log/z/y", Size: 2}, {Name: "m", Size: 2}}) {
		t.Fatalf("listed after log-x %v %v", page, err)
	}
	if e, err := d.(copies.Finder).Find(ctx, "m"); err != nil || e.Size != 2 {
		t.Fatal(e, err)
	}
	if _, err := d.(copies.Finder).Find(ctx, "none"); !errors.Is(err, copies.ErrAbsent) {
		t.Fatal(err)
	}
	if _, err := d.Open(ctx, "none"); !errors.Is(err, copies.ErrAbsent) {
		t.Fatal(err)
	}
	if r, err := d.Open(ctx, "../x"); err == nil {
		_ = r.Close()
		t.Fatal("a name left the directory")
	}
	// A disk that is not there is not an empty one.
	if _, err := copies.Dir(filepath.Join(disk, "gone")).Open(ctx, "a"); err == nil || errors.Is(err, copies.ErrAbsent) {
		t.Fatalf("a missing directory: %v", err)
	}
}

func TestNewRefuses(t *testing.T) {
	s := copies.NewMemoryState()
	ok := copies.Target{Name: "a", Word: copies.Home, Store: newFake()}
	for i, o := range []copies.Options{
		{Source: newFake(), Targets: []copies.Target{ok}},
		{Source: newFake(), State: s},
		{State: s, Targets: []copies.Target{ok}},
		{Source: newFake(), State: s, Targets: []copies.Target{ok, ok}},
		{Source: newFake(), State: s, Targets: []copies.Target{{Name: "a", Word: "written", Store: newFake()}}},
		{Source: newFake(), State: s, Targets: []copies.Target{{Name: "a", Word: copies.Home}}},
	} {
		if _, err := copies.New(o); err == nil {
			t.Errorf("%s: taken", fmt.Sprint(i))
		}
	}
}
