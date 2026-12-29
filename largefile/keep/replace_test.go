package keep_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/blob/copies"
	"atoom.id/largefile"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
	"atoom.id/largefile/keep"
)

// replace calls Replace of the keeper with the right bytes of a name.
func replace(k *keep.Keeper, name string) error { return k.Replace(ctx, name, opens(data(name))) }

func TestReplace(t *testing.T) {
	cases := []struct {
		name    string
		start   func(*world)
		deletes int
		creates int
		alerts  []copies.Kind
	}{
		{"bad", func(w *world) { w.bad("f") }, 1, 1, nil},
		{"missing", func(w *world) { w.missing("f") }, 0, 1, nil},
		{"not there yet", func(*world) {}, 0, 1, nil},
		{"right after all", func(w *world) { w.bad("f"); w.shelves["a"].set("f", data("f")) }, 0, 0, nil},
		// The mark may be of a copy that was there before: it does not count as a reading of this one.
		{"a mark of an earlier copy and one wrong reading", func(w *world) {
			w.bad("f")
			n := 0
			w.shelves["a"].open = func(string) error {
				if n++; n == 1 {
					w.shelves["a"].set("f", []byte("rot"))
				} else {
					w.shelves["a"].set("f", data("f"))
				}
				return nil
			}
		}, 0, 0, nil},
		{"good", func(w *world) { w.good("f") }, 0, 0, nil},
		{"the mark says good and it rots", func(w *world) { w.good("f"); w.shelves["a"].set("f", []byte("rot")) }, 1, 1, []copies.Kind{copies.BadCopy}},
		{"gone under a bad mark", func(w *world) { w.bad("f"); w.shelves["a"].set("f", nil) }, 0, 1, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			w.record("f")
			c.start(w)
			if err := replace(w.keeper(), "f"); err != nil {
				t.Fatal(err)
			}
			w.isRight("f")
			s := w.shelves["a"]
			if s.count("delete") != c.deletes || s.count("create") != c.creates {
				t.Errorf("%d deletes, %d creates", s.count("delete"), s.count("create"))
			}
			w.said(c.alerts...)
		})
	}
}

func TestReplaceRefuses(t *testing.T) {
	// Nothing is deleted and nothing is uploaded.
	untouched := func(w *world) {
		t.Helper()
		s := w.shelves["a"]
		if len(s.gone) != 0 || s.count("create") != 0 {
			t.Errorf("deleted %d, created %d", len(s.gone), s.count("create"))
		}
	}
	t.Run("wrong new bytes", func(t *testing.T) {
		w := newWorld(t)
		w.record("f")
		w.bad("f")
		rev := w.files.row("a", "f").rev
		if err := w.keeper().Replace(ctx, "f", opens([]byte("others"))); !errors.Is(err, largefile.ErrDigest) {
			t.Fatal(err)
		}
		untouched(w)
		if w.files.row("a", "f").rev != rev || w.shelves["a"].count("open") != 0 {
			t.Error("the copy or the mark was touched")
		}
	})
	t.Run("no answer to the reading", func(t *testing.T) {
		w := newWorld(t)
		w.record("f")
		w.bad("f")
		w.shelves["a"].open = func(string) error { return errBroken }
		if err := replace(w.keeper(), "f"); err == nil {
			t.Fatal("no error")
		}
		untouched(w)
	})
	t.Run("a stream that breaks", func(t *testing.T) {
		w := newWorld(t)
		w.record("f")
		w.good("f")
		w.shelves["a"].cut = true
		if err := replace(w.keeper(), "f"); err == nil {
			t.Fatal("no error")
		}
		untouched(w)
		if m := w.files.row("a", "f").mark; m.Bad {
			t.Error("a broken stream made it bad")
		}
	})
	t.Run("no delete service", func(t *testing.T) {
		w := newWorld(t)
		w.record("f")
		w.bad("f")
		k := w.keeper(func(o *keep.KeeperOptions) { o.Delete = nil })
		if err := replace(k, "f"); !errors.Is(err, keep.ErrNoDelete) {
			t.Fatal(err)
		}
		untouched(w)
		w.missing("f")
		if err := replace(k, "f"); err != nil {
			t.Fatal(err)
		}
		w.isRight("f")
	})
	for name, answer := range map[string]error{"locked": largefile.ErrLocked, "rule": largefile.ErrDenied} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.record("f")
			w.bad("f")
			w.shelves["a"].del = answer
			err := replace(w.keeper(), "f")
			if !largefile.Refused(err, name) {
				t.Fatal(err)
			}
			untouched(w)
			if r := w.files.row("a", "f"); !r.deleteAt.IsZero() || !r.mark.Bad || r.mark.Missing {
				t.Errorf("the mark: %+v", r)
			}
		})
	}
	t.Run("not recorded", func(t *testing.T) {
		w := newWorld(t)
		w.files.reserve(fileOf("f"))
		if err := replace(w.keeper(), "f"); !errors.Is(err, keep.ErrNotRecorded) {
			t.Fatal(err)
		}
	})
}

// A process that ends after each step leaves what the next call finds, and it ends with the right bytes.
func TestReplaceStoppedAtEachStep(t *testing.T) {
	stopAt := func(w *world, call string, nth int) {
		n := 0
		w.files.on = func(c string) error {
			if c == call {
				if n++; n == nth {
					return errStopped
				}
			}
			return nil
		}
	}
	cases := []struct {
		name string
		stop func(*world, *keep.KeeperOptions)
		// wait says that the next call must wait until late has passed.
		wait bool
	}{
		{"after the check of the new bytes", func(w *world, _ *keep.KeeperOptions) { stopAt(w, "Mark", 1) }, false},
		{"after the mark was read", func(w *world, _ *keep.KeeperOptions) {
			w.shelves["a"].open = func(string) error { return errStopped }
		}, false},
		{"after the copy was read", func(w *world, _ *keep.KeeperOptions) { stopAt(w, "Permit", 1) }, false},
		{"after the permit", func(_ *world, o *keep.KeeperOptions) {
			o.Delete = deleteFunc(func(context.Context, *connect.Request[largefilev1alpha1.DeleteRequest]) (*connect.Response[largefilev1alpha1.DeleteResponse], error) {
				return nil, errStopped
			})
		}, true},
		{"after the delete, not noted", func(w *world, _ *keep.KeeperOptions) { stopAt(w, "Answered", 1) }, true},
		{"after the delete, noted", func(w *world, _ *keep.KeeperOptions) { stopAt(w, "Mark", 3) }, false},
		{"after the upload", func(w *world, _ *keep.KeeperOptions) { stopAt(w, "PutMark", 2) }, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			w.record("f")
			w.bad("f")
			var o keep.KeeperOptions
			k := w.keeper(func(p *keep.KeeperOptions) { c.stop(w, p); o = *p })
			if err := replace(k, "f"); err == nil {
				t.Fatal("it was not stopped")
			}
			w.files.on = nil
			w.shelves["a"].open = nil
			o.Delete = w.deletes["a"]
			next, err := keep.NewKeeper(o)
			if err != nil {
				t.Fatal(err)
			}
			err = replace(next, "f")
			var wait *keep.WaitError
			if errors.As(err, &wait) != c.wait {
				t.Fatalf("the next call: %v", err)
			}
			if c.wait {
				if w.shelves["a"].count("create") != 0 {
					t.Fatal("uploaded while a delete may land")
				}
				w.pass(w.files.late)
				err = replace(next, "f")
			}
			if err != nil {
				t.Fatal(err)
			}
			w.isRight("f")
		})
	}
}

// A delete that got no answer and lands just before late ends takes nothing that was uploaded, because nothing is until then.
func TestADeleteWithoutAnAnswerLandsLater(t *testing.T) {
	w := newWorld(t)
	w.record("f")
	w.bad("f")
	lost := true
	k := w.keeper(func(o *keep.KeeperOptions) {
		driver := o.Delete
		o.Delete = deleteFunc(func(ctx context.Context, r *connect.Request[largefilev1alpha1.DeleteRequest]) (*connect.Response[largefilev1alpha1.DeleteResponse], error) {
			if lost {
				return nil, connect.NewError(connect.CodeUnavailable, errBroken)
			}
			return driver.Delete(ctx, r)
		})
	})
	var wait *keep.WaitError
	if err := replace(k, "f"); !errors.As(err, &wait) || wait.For != w.files.late {
		t.Fatal(err)
	}
	lost = false
	w.pass(w.files.late - time.Second)
	if err := replace(k, "f"); !errors.As(err, &wait) || wait.For != time.Second {
		t.Fatal(err)
	}
	// A round leaves it alone too.
	if err := k.Copy(ctx); err != nil || w.shelves["a"].count("create") != 0 {
		t.Fatal(err)
	}
	w.shelves["a"].set("f", nil) // it lands
	// The listing finds it gone, and another store has it: a round adds nothing either, for another delete may be on its way.
	w.shelves["b"].set("f", data("f"))
	w.files.set("b", "f", copies.Mark{Name: "f", Put: w.now()})
	if err := errors.Join(k.FindGone(ctx), k.Copy(ctx)); err != nil || w.shelves["a"].count("create") != 0 {
		t.Fatal(err)
	}
	if !w.files.row("a", "f").mark.Missing {
		t.Fatal("not found gone")
	}
	w.heard()
	if err := replace(k, "f"); !errors.As(err, &wait) {
		t.Fatal(err)
	}
	w.pass(time.Second)
	if err := replace(k, "f"); err != nil {
		t.Fatal(err)
	}
	w.isRight("f")
}

// Two processes replace one file, and one of them is stopped in the middle until the other is done.
func TestReplaceTwiceAtOnce(t *testing.T) {
	// stop makes the first caller of a point wait: reached is closed when it is there, and it goes on when release is closed.
	stopped := func() (at func(), reached, release chan struct{}) {
		reached, release = make(chan struct{}), make(chan struct{})
		var once sync.Once
		return func() {
			first := false
			once.Do(func() { first = true })
			if first {
				close(reached)
				<-release
			}
		}, reached, release
	}
	t.Run("after the reading", func(t *testing.T) {
		w := newWorld(t)
		w.record("f")
		w.bad("f")
		at, reached, release := stopped()
		w.files.on = func(c string) error {
			if c == "Permit" {
				at()
			}
			return nil
		}
		first := make(chan error)
		k1, k2 := w.keeper(), w.keeper()
		go func() { first <- replace(k1, "f") }()
		<-reached
		if err := replace(k2, "f"); err != nil {
			t.Fatal(err)
		}
		close(release)
		if err := <-first; err != nil {
			t.Fatal(err)
		}
		w.isRight("f")
		if s := w.shelves["a"]; len(s.gone) != 1 || bytes.Equal(s.gone[0], data("f")) {
			t.Errorf("deleted: %q", s.gone)
		}
	})
	t.Run("after the permit", func(t *testing.T) {
		w := newWorld(t)
		w.record("f")
		w.bad("f")
		at, reached, release := stopped()
		w.files.permitted = at
		first := make(chan error)
		k1, k2 := w.keeper(), w.keeper()
		go func() { first <- replace(k1, "f") }()
		<-reached
		var wait *keep.WaitError
		if err := replace(k2, "f"); !errors.As(err, &wait) || w.shelves["a"].count("create") != 0 {
			t.Fatal(err)
		}
		w.pass(w.files.late)
		if err := replace(k2, "f"); err != nil {
			t.Fatal(err)
		}
		deletes := w.shelves["a"].count("delete")
		close(release)
		if err := <-first; err == nil {
			t.Fatal("the stalled one did not say that it came too late")
		}
		w.isRight("f")
		if s := w.shelves["a"]; s.count("delete") != deletes || len(s.gone) != 1 {
			t.Errorf("the stalled one sent its delete: %d, %q", s.count("delete"), s.gone)
		}
	})
}

// A process that stalls between the permit and the delete sends nothing, and takes its note away.
func TestAPermitThatComesTooLate(t *testing.T) {
	w := newWorld(t)
	w.record("f")
	w.bad("f")
	w.files.permitted = func() { w.pass(time.Minute) }
	if err := replace(w.keeper(), "f"); err == nil {
		t.Fatal("no error")
	}
	if s := w.shelves["a"]; s.count("delete") != 0 || !w.files.row("a", "f").deleteAt.IsZero() {
		t.Errorf("%d deletes", s.count("delete"))
	}
}

// Others change the mark again and again.
func TestReplaceIsBusy(t *testing.T) {
	w := newWorld(t)
	w.record("f")
	w.bad("f")
	permits := 0
	w.files.on = func(c string) error {
		if c == "Permit" {
			permits++
			w.files.set("a", "f", w.files.row("a", "f").mark)
		}
		return nil
	}
	if err := replace(w.keeper(), "f"); !errors.Is(err, keep.ErrBusy) || permits != 3 {
		t.Fatal(permits, err)
	}
	if w.shelves["a"].count("delete") != 0 {
		t.Error("deleted")
	}
}

// The mark changes while the copy is read, and the copy is gone: a delete of somebody else may be on its way, so nothing is
// uploaded on that finding.
func TestAnOldFindingOfAGoneCopyUploadsNothing(t *testing.T) {
	w := newWorld(t)
	w.record("f")
	w.bad("f")
	w.shelves["a"].set("f", nil)
	w.shelves["a"].open = func(string) error {
		w.shelves["a"].open = nil
		// Somebody else got a permit meanwhile.
		if ok, err := w.files.Permit(ctx, "a", "f", w.files.row("a", "f").rev, [16]byte{1}); !ok || err != nil {
			t.Error("no permit", err)
		}
		return nil
	}
	var wait *keep.WaitError
	if err := replace(w.keeper(), "f"); !errors.As(err, &wait) || w.shelves["a"].count("create") != 0 {
		t.Fatal(err)
	}
}

func TestReplaceEndsAStalledUpload(t *testing.T) {
	w := newWorld(t)
	w.record("f")
	w.missing("f")
	release := make(chan struct{})
	defer close(release)
	w.shelves["a"].create = func(string) error { <-release; return errStopped }
	k := w.keeper(func(o *keep.KeeperOptions) { o.Idle = 100 * time.Millisecond })
	done := make(chan error, 1)
	go func() { done <- replace(k, "f") }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the upload did not end")
	}
}

func TestUpload(t *testing.T) {
	w := newWorld(t)
	f, s, c := fileOf("f"), w.shelves["a"], w.clients["a"]
	up := func() error { return keep.Upload(ctx, c, f, opens(data("f"))) }
	if err := up(); err != nil {
		t.Fatal(err)
	}
	// Taken with the same bytes: read and compared.
	if err := up(); err != nil || s.count("open") != 1 {
		t.Fatal(s.count("open"), err)
	}
	// A store that checked the hash itself is believed.
	s.sum = true
	if err := up(); err != nil || s.count("open") != 1 {
		t.Fatal(s.count("open"), err)
	}
	other := bytes.Repeat([]byte("!"), len(data("f")))
	for _, sum := range []bool{true, false} {
		s.sum = sum
		s.set("f", other)
		if err := up(); !errors.Is(err, keep.ErrDiffers) {
			t.Fatal(sum, err)
		}
		if b, _ := s.get("f"); !bytes.Equal(b, other) {
			t.Fatal("something changed")
		}
	}
	s.open = func(string) error { return errBroken }
	if err := up(); err == nil || errors.Is(err, keep.ErrDiffers) {
		t.Fatal(err)
	}
	if err := keep.Upload(ctx, c, f, func() (io.ReadCloser, error) { return nil, errStopped }); !errors.Is(err, errStopped) {
		t.Fatal(err)
	}
}
