package copies_test

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"atoom.id/blob/copies"
)

// files are lines of one file each, as for large files, named as the pairs say.
func files(pairs ...string) []copies.Line {
	var ls []copies.Line
	for i := 0; i < len(pairs); i += 2 {
		ls = append(ls, line(pairs[i], pairs[i], pairs[i+1])) //nolint:gosec // the tests give pairs
	}
	return ls
}

// inRange is the host's answer to the pass: the lines with a file in the range.
func inRange(ls []copies.Line) copies.Lines {
	return func(_ context.Context, after, last string) ([]copies.Line, error) {
		var out []copies.Line
		for _, l := range ls {
			if n := l.Files[0].Name; n > after && (last == "" || n <= last) {
				out = append(out, l)
			}
		}
		return out, nil
	}
}

// pages runs the pass over a whole store and returns how many calls that took.
func (b *bench) pages(t *testing.T, store string, ls []copies.Line) (n int) {
	t.Helper()
	for at := ""; ; {
		next, err := b.c.FindGone(ctx, store, at, inRange(ls))
		if err != nil {
			t.Fatal(err)
		}
		if n++; next == "" || n > 100 {
			return n
		}
		at = next
	}
}

// What is gone is found by the listing, page by page, with nothing read; what has another size is damaged; what nobody knows stays.
func TestWhatIsGoneIsFoundWithoutReading(t *testing.T) {
	b := newBench(t, "a", "1", "b", "2", "c", "3", "d", "4", "e", "5")
	b.asks = true
	b.open(t)
	ls := files("a", "1", "b", "2", "c", "3", "d", "4", "e", "5")
	b.copy(t, ls...)
	b.out.page = 2
	b.clock.add(time.Minute)
	b.out.remove("a")
	b.out.remove("c")
	b.out.remove("e")
	b.out.set("d", "44")
	b.out.set("bb", "nobody's")
	b.out.opens = 0
	if n := b.pages(t, "out", ls); n != 2 {
		t.Errorf("%d pages", n)
	}
	// a, c and e, which the pages do not hold, and d, which has another size there, were asked for by name, and nothing was read.
	if b.out.opens != 4 {
		t.Errorf("%d opens", b.out.opens)
	}
	got := b.heard()
	slices.SortFunc(got, func(x, y copies.Alert) int { return strings.Compare(x.File, y.File) })
	wantAlerts(t, got,
		alert(copies.BadCopy, "out", "a", "a"), alert(copies.Unknown, "out", "", "bb"), alert(copies.BadCopy, "out", "c", "c"),
		alert(copies.BadCopy, "out", "d", "d"), alert(copies.BadCopy, "out", "e", "e"))
	for _, l := range ls {
		name := l.Files[0].Name
		if has := b.words(t, copies.Outside, l) != ""; has != (name == "b") {
			t.Errorf("%s: outside %v", name, has)
		}
	}
	// What is gone is added again, and what is damaged stays.
	b.copy(t, ls...)
	wantFiles(t, "outside", b.out, map[string]string{"a": "1", "b": "2", "bb": "nobody's", "c": "3", "d": "44", "e": "5"})
	b.pages(t, "out", ls)
	wantAlerts(t, b.heard(), alert(copies.Unknown, "out", "", "bb"))
}

// A file that was put while the store was listed is not gone, and a file that the page missed is asked for by name.
func TestAFilePutDuringTheListingIsNotGone(t *testing.T) {
	b := newBench(t, "a", "1")
	ls := files("a", "1")
	b.copy(t, ls...)
	b.out.remove("a")
	// The clock has not moved: the file was not put before the listing began.
	b.pages(t, "out", ls)
	wantAlerts(t, b.heard())
	b.clock.add(time.Second)
	b.pages(t, "out", ls)
	wantAlerts(t, b.heard(), alert(copies.BadCopy, "out", "a", "a"))
}

// A copy put since the listing began may have been replaced, so the size in the page says nothing of it.
func TestACopyPutDuringTheListingIsNotJudgedByItsSize(t *testing.T) {
	b := newBench(t, "a", "1")
	b.asks = true
	b.open(t)
	ls := files("a", "1")
	b.copy(t, ls...)
	b.out.set("a", "the size of the copy before")
	// The clock has not moved: the file was not put before the listing began.
	b.pages(t, "out", ls)
	wantAlerts(t, b.heard())
	if !b.entry(t, "out", ls[0], "a").Has {
		t.Error("the word was taken back")
	}
	b.clock.add(time.Second)
	b.pages(t, "out", ls)
	wantAlerts(t, b.heard(), alert(copies.BadCopy, "out", "a", "a"))
}

// The page may be older than the copy, whatever the clock of the host says: a size that differs there is asked for again.
func TestASizeOfTheListingAloneMarksNothing(t *testing.T) {
	b := newBench(t, "a", "1", "b", "2")
	b.asks = true
	b.open(t)
	ls := files("a", "1", "b", "2")
	b.copy(t, ls...)
	b.clock.add(time.Minute)
	b.out.stale = map[string]int64{"a": 100, "b": 100}
	// The listing still names b, as a page that was made before it went would.
	b.out.remove("b")
	next, err := b.c.FindGone(ctx, "out", "", inRange(ls))
	if err != nil || next != "" {
		t.Fatal(next, err)
	}
	// Only b is bad: it is gone, and the next round adds it.
	wantAlerts(t, b.heard(), alert(copies.BadCopy, "out", "b", "b"))
	if !b.entry(t, "out", ls[0], "a").Has {
		t.Error("a right copy lost its word")
	}
	b.copy(t, ls...)
	wantFiles(t, "outside", b.out, map[string]string{"a": "1", "b": "2"})
}

// A store that is away says nothing about a file, and a position that is lost starts over.
func TestFindGoneKeepsItsPlace(t *testing.T) {
	b := newBench(t, "a", "1", "b", "2", "c", "3")
	ls := files("a", "1", "b", "2", "c", "3")
	b.copy(t, ls...)
	b.clock.add(time.Minute)
	b.out.page = 1
	at, err := b.c.FindGone(ctx, "out", "", inRange(ls))
	if err != nil || at == "" {
		t.Fatal(at, err)
	}
	b.out.down = true
	if again, err := b.c.FindGone(ctx, "out", at, inRange(ls)); !errors.Is(err, errDown) || again != at {
		t.Fatal(again, err)
	}
	b.out.down = false
	if next, err := b.c.FindGone(ctx, "out", "not a position", inRange(ls)); err != nil || next != at {
		t.Fatal(next, err)
	}
	wantAlerts(t, b.heard())
}

// A forgotten line has no marks in any store, and nothing of a store changes.
func TestForget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	state, err := copies.NewFileState(path)
	if err != nil {
		t.Fatal(err)
	}
	b := newBench(t, "a", "1", "b", "2")
	b.state = state
	b.open(t)
	ls := files("a", "1", "b", "2")
	b.copy(t, ls...)
	if err := b.c.Forget(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if state, err = copies.NewFileState(path); err != nil {
		t.Fatal(err)
	}
	for _, store := range []string{"home", "out"} {
		a, errA := state.Get(ctx, store, "a")
		m, errB := state.Get(ctx, store, "b")
		if errA != nil || errB != nil || len(a) != 0 || len(m) != 1 {
			t.Fatal(store, a, m, errA, errB)
		}
	}
	wantFiles(t, "outside", b.out, map[string]string{"a": "1", "b": "2"})
}

// slow gives a byte at a time, each after a while: longer in all than the idle time, and never idle for it.
type slow struct{ *fake }

func (s slow) Create(ctx context.Context, f copies.File, r io.Reader) error {
	var data []byte
	one := make([]byte, 1)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
		n, err := r.Read(one)
		data = append(data, one[:n]...)
		if errors.Is(err, io.EOF) {
			s.set(f.Name, string(data))
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func TestASlowStoreIsNotAnIdleOne(t *testing.T) {
	dst := newFake()
	data := strings.Repeat("x", 30)
	c, err := copies.New(copies.Options{
		Source: newFake("a", data), State: copies.NewMemoryState(), Idle: 200 * time.Millisecond,
		Targets: []copies.Target{{Name: "out", Word: copies.Outside, Store: slow{dst}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if err := c.Copy(ctx, []copies.Line{line("a", "a", data)}); err != nil {
		t.Fatal(err)
	}
	if time.Since(began) < 400*time.Millisecond {
		t.Fatal("the store was not slow")
	}
	wantFiles(t, "the store", dst, map[string]string{"a": data})
}
