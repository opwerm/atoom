package copies_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"atoom.id/blob/copies"
)

// The tests of a host with one line for each file.

// many is n lines of one file each, "f000" on, and the pairs that put them in a source.
func many(n int) (ls []copies.Line, pairs []string) {
	for i := range n {
		name := fmt.Sprintf("f%03d", i)
		pairs = append(pairs, name, "data "+name)
		ls = append(ls, line(name, name, "data "+name))
	}
	return ls, pairs
}

// batches is inRange given n lines at a time; 0 is all. It counts its calls.
func batches(ls []copies.Line, n int, calls *int) copies.Lines {
	return func(ctx context.Context, after, last string) ([]copies.Line, error) {
		*calls++
		out, err := inRange(ls)(ctx, after, last)
		if n > 0 && len(out) > n {
			out = out[:n]
		}
		return out, err
	}
}

// count is how many of the alerts are of the kind.
func count(alerts []copies.Alert, k copies.Kind) (n int) {
	for _, a := range alerts {
		if a.Kind == k {
			n++
		}
	}
	return n
}

// outside is how many of the lines have the word.
func (b *bench) outside(t *testing.T, ls []copies.Line) (n int) {
	t.Helper()
	r := b.report(t, ls...)
	for _, f := range r.Files {
		if f.Store == "out" && f.Has {
			n++
		}
	}
	return n
}

func TestAKeptStateDoesNotListForANewLine(t *testing.T) {
	ls, pairs := many(3)
	for _, kept := range []bool{false, true} {
		b := newBench(t, pairs...)
		b.kept = kept
		b.open(t)
		b.copy(t, ls[:2]...)
		b.copy(t, ls...) // one new line
		want := 2
		if kept {
			want = 0
		}
		if b.out.lists != want || b.home.lists != want {
			t.Errorf("kept %v: %d and %d listings; want %d", kept, b.home.lists, b.out.lists, want)
		}
		if n := b.outside(t, ls); n != 3 {
			t.Errorf("kept %v: %d outside", kept, n)
		}
	}
}

// A state that was lost although the host said it cannot be: what is there is still read and compared.
func TestAKeptStateStillComparesWhatIsTaken(t *testing.T) {
	b := newBench(t, "a", "1", "b", "2")
	b.kept = true
	b.open(t)
	b.out.set("a", "1")
	b.out.set("b", "other")
	ls := files("a", "1", "b", "2")
	b.copy(t, ls...)
	wantAlerts(t, b.heard(), alert(copies.Differs, "out", "b", "b"))
	if b.out.lists != 0 || b.out.opens != 2 {
		t.Errorf("%d listings, %d opens", b.out.lists, b.out.opens)
	}
	if b.words(t, copies.Outside, ls[0]) != "a" || b.words(t, copies.Outside, ls[1]) != "" {
		t.Error("the words are not those of the bytes")
	}
	wantFiles(t, "outside", b.out, map[string]string{"a": "1", "b": "other"})
}

// However the host gives the lines, all at once or in batches, the result is the same.
func TestLinesInBatches(t *testing.T) {
	ls, pairs := many(250)
	for _, page := range []int{0, 60} {
		for _, size := range []int{1, 100, 0} {
			t.Run(fmt.Sprintf("page %d batch %d", page, size), func(t *testing.T) {
				b := newBench(t, pairs...)
				b.copy(t, ls...)
				b.clock.add(time.Minute)
				b.out.page = page
				b.out.remove("f000")
				b.out.remove("f130")
				b.out.remove("f249")
				b.out.set("f010x", "nobody's")
				b.out.set("z", "nobody's")
				b.out.opens = 0
				calls := 0
				for at := ""; ; {
					next, err := b.c.FindGone(ctx, "out", at, batches(ls, size, &calls))
					if err != nil {
						t.Fatal(err)
					}
					if at = next; at == "" {
						break
					}
				}
				got := b.heard()
				slices.SortFunc(got, func(x, y copies.Alert) int { return strings.Compare(x.File, y.File) })
				wantAlerts(t, got,
					alert(copies.BadCopy, "out", "f000", "f000"), alert(copies.Unknown, "out", "", "f010x"),
					alert(copies.BadCopy, "out", "f130", "f130"), alert(copies.BadCopy, "out", "f249", "f249"),
					alert(copies.Unknown, "out", "", "z"))
				if b.out.opens != 3 || b.outside(t, ls) != 247 {
					t.Errorf("%d opens, %d outside", b.out.opens, b.outside(t, ls))
				}
				if size == 1 && calls < 250 {
					t.Errorf("%d calls of Lines", calls)
				}
			})
		}
	}
}

// A host that does not look at after gives the same lines again, and the call still ends.
func TestLinesThatIgnoreAfterEnd(t *testing.T) {
	ls, pairs := many(3)
	b := newBench(t, pairs...)
	b.copy(t, ls...)
	calls := 0
	_, err := b.c.FindGone(ctx, "out", "", func(context.Context, string, string) ([]copies.Line, error) {
		if calls++; calls > 10 {
			t.Fatal("it does not end")
		}
		return ls, nil
	})
	if err != nil || calls != 2 {
		t.Fatal(calls, err)
	}
	wantAlerts(t, b.heard())
}

// A store that came back empty is one thing to say: a call stops after 100 copies gone, and no other word is taken back.
func TestAnEmptyStoreStopsTheCall(t *testing.T) {
	ls, pairs := many(250)
	b := newBench(t, pairs...)
	b.copy(t, ls...)
	b.clock.add(time.Minute)
	for _, l := range ls {
		b.out.remove(l.Name)
	}
	for i, want := range []struct{ gone, much int }{{100, 1}, {100, 1}, {50, 0}} {
		b.out.opens = 0
		calls := 0
		next, err := b.c.FindGone(ctx, "out", "", batches(ls, 30, &calls))
		if errors.Is(err, copies.ErrMuchGone) != (want.much > 0) || (want.much == 0 && err != nil) || next != "" {
			t.Fatal(i, next, err)
		}
		got := b.heard()
		if count(got, copies.BadCopy) != want.gone || count(got, copies.MuchGone) != want.much || len(got) != want.gone+want.much {
			t.Fatalf("call %d: %d alerts, %d gone, %d much", i, len(got), count(got, copies.BadCopy), count(got, copies.MuchGone))
		}
		if want.much > 0 && got[len(got)-1] != alert(copies.MuchGone, "out", "", "") {
			t.Errorf("call %d: the last alert is %v", i, got[len(got)-1])
		}
		if b.out.opens != want.gone {
			t.Errorf("call %d: %d questions", i, b.out.opens)
		}
		if n, left := b.outside(t, ls), max(250-100*(i+1), 0); n != left {
			t.Errorf("call %d: %d outside; want %d", i, n, left)
		}
	}
	b.copy(t, ls...)
	if n := b.outside(t, ls); n != 250 || len(b.out.has()) != 250 {
		t.Errorf("%d outside after the copy", n)
	}
}

// Half of a store is gone, in pages: the call that stops returns its own position, and calls no name unknown.
func TestAHalfEmptyStoreStopsAndGoesOn(t *testing.T) {
	ls, pairs := many(300)
	b := newBench(t, pairs...)
	b.copy(t, ls...)
	b.clock.add(time.Minute)
	for _, l := range ls[150:] {
		b.out.remove(l.Name)
	}
	b.out.set("f149x", "nobody's")
	b.out.page = 60
	calls := 0
	var at []string
	var got []copies.Alert
	for from := ""; len(at) < 10; {
		next, err := b.c.FindGone(ctx, "out", from, batches(ls, 0, &calls))
		stopped := errors.Is(err, copies.ErrMuchGone)
		if err != nil && !stopped {
			t.Fatal(err)
		}
		at = append(at, next)
		a := b.heard()
		if stopped != (count(a, copies.MuchGone) > 0) {
			t.Errorf("the error and the alert do not agree: %v, %v", err, a)
		}
		if stopped {
			if next != from || count(a, copies.Unknown) != 0 || count(a, copies.BadCopy) != 100 {
				t.Errorf("stopped: from %q to %q, %v", from, next, a)
			}
		}
		got = append(got, a...)
		if from = next; next == "" && !stopped {
			break
		}
	}
	// Two pages, the last one twice: it stops once.
	if len(at) != 4 || count(got, copies.MuchGone) != 1 || count(got, copies.BadCopy) != 150 || count(got, copies.Unknown) != 1 {
		t.Errorf("%d calls, %d much, %d gone, %d unknown", len(at), count(got, copies.MuchGone), count(got, copies.BadCopy),
			count(got, copies.Unknown))
	}
	if n := b.outside(t, ls); n != 150 {
		t.Errorf("%d outside", n)
	}
}

// The files of one line count as those of many lines do.
func TestALongLineStopsTheCall(t *testing.T) {
	_, pairs := many(150)
	l := line("log", pairs...)
	b := newBench(t, pairs...)
	b.copy(t, l)
	b.clock.add(time.Minute)
	for _, f := range l.Files {
		b.out.remove(f.Name)
	}
	b.out.opens = 0
	if _, err := b.c.FindGone(ctx, "out", "", inRange([]copies.Line{l})); !errors.Is(err, copies.ErrMuchGone) {
		t.Fatal(err)
	}
	if got := b.heard(); b.out.opens != 100 || count(got, copies.BadCopy) != 100 || count(got, copies.MuchGone) != 1 {
		t.Errorf("%d opens, %d alerts", b.out.opens, len(got))
	}
}
