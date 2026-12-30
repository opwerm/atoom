package keep_test

// A Keeper whose store refuses uploads in pieces, and a store that stands still under a Copy.

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"atoom.id/blob/copies"
	"atoom.id/largefile"
	"atoom.id/largefile/keep"
)

// lacking makes p answer as a store whose role lacks the right to list the parts, to abort an upload, or both: without the
// listing neither the Commit nor the Begin of a kept token is answered.
func lacking(p *pieced, list, abort bool) {
	if list {
		p.commit = func() error { return largefile.ErrDenied }
		p.begin = func() error {
			if p.asked[len(p.asked)-1] != "" {
				return largefile.ErrDenied
			}
			return nil
		}
	}
	if abort {
		p.abort = func() error { return largefile.ErrDenied }
	}
}

var roles = map[string]struct{ list, abort bool }{
	"no right to list":  {true, false},
	"no right to abort": {false, true},
	"neither":           {true, true},
}

// A file that one Create takes is copied also by a role that lacks a right of an upload in pieces.
func TestCopyByARoleThatLacksARight(t *testing.T) {
	for name, role := range roles {
		t.Run(name, func(t *testing.T) {
			w, p, _, pieces := inPieces(t, data("f"), 4)
			w.shelves["b"].set("f", data("f"))
			w.files.set("b", "f", copies.Mark{Name: "f", Put: w.now()})
			lacking(p, role.list, role.abort)
			k := w.keeper(pieces)
			err := k.Copy(ctx)
			if role.list {
				if !largefile.Refused(err, "rule") || errors.Is(err, copies.ErrReadOnly) {
					t.Fatalf("the first round: %v", err)
				}
				w.said(keep.PiecesRefused)
				if len(p.aborted) != 1 {
					t.Errorf("aborted %q", p.aborted)
				}
				err = k.Copy(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			w.said()
			if got, _ := p.get("f"); !bytes.Equal(got, data("f")) {
				t.Errorf("the store holds %q", got)
			}
		})
	}
}

// Replace has deleted the bad copy when the upload is refused, so it sends the file by one Create in the same call.
func TestReplaceByARoleThatLacksARight(t *testing.T) {
	for name, role := range roles {
		t.Run(name, func(t *testing.T) {
			w, p, _, pieces := inPieces(t, data("f"), 4)
			lacking(p, role.list, role.abort)
			k := w.keeper(pieces)
			w.bad("f")
			if err := replace(k, "f"); err != nil {
				t.Fatal(err)
			}
			w.isRight("f")
			if role.list {
				w.said(keep.PiecesRefused)
			} else {
				w.said()
			}
			// The next one goes by one Create at once, and nothing more is said.
			begun := len(p.asked)
			w.bad("f")
			if err := replace(k, "f"); err != nil {
				t.Fatal(err)
			}
			w.isRight("f")
			w.said()
			if role.list && len(p.asked) != begun {
				t.Errorf("an upload in pieces was begun again: %q", p.asked)
			}
		})
	}
}

// A file that one Create does not take has no other way: it stays in pieces, and the refusal is the answer.
func TestAFileThatOneCreateDoesNotTakeStaysInPieces(t *testing.T) {
	w, p, _, pieces := inPieces(t, data("f"), 4)
	w.shelves["b"].set("f", data("f"))
	w.files.set("b", "f", copies.Mark{Name: "f", Put: w.now()})
	p.maxFile = 4
	lacking(p, true, false)
	k := w.keeper(pieces)
	for range 2 {
		if err := k.Copy(ctx); !largefile.Refused(err, "rule") {
			t.Fatalf("copy: %v", err)
		}
	}
	w.said()
	if len(p.asked) != 2 || p.count("create") != 0 {
		t.Errorf("Begin was given %q, %d creates", p.asked, p.count("create"))
	}

	// Also after the Keeper has given pieces up for the files that one Create takes.
	p.maxFile = 0
	if err := k.Copy(ctx); !largefile.Refused(err, "rule") {
		t.Fatalf("copy: %v", err)
	}
	w.said(keep.PiecesRefused)
	p.maxFile = 4
	begun := len(p.asked)
	if err := k.Copy(ctx); !largefile.Refused(err, "rule") || len(p.asked) != begun+1 {
		t.Errorf("copy of a large file: %v, Begin was given %q", err, p.asked)
	}
}

// Two calls that are refused at once are one news.
func TestTheRefusalOfPiecesIsSaidOnce(t *testing.T) {
	w, p, _, pieces := inPieces(t, data("f"), 4)
	h := largefile.NewHasher(4)
	_, _ = h.Write(data("g"))
	w.files.record(keep.File{Path: "g", Sums: h.Sum()}, "a", "b", "c")
	lacking(p, true, false)
	k := w.keeper(pieces)
	// Both uploads have chosen pieces before either of them sends.
	var chosen sync.WaitGroup
	chosen.Add(2)
	var done sync.WaitGroup
	for _, name := range []string{"f", "g"} {
		w.missing(name)
		opened := 0
		done.Go(func() {
			err := k.Replace(ctx, name, func() (io.ReadCloser, error) {
				if opened++; opened == 2 { // the first reading proves the bytes, the second sends them
					chosen.Done()
					chosen.Wait()
				}
				return opens(data(name))()
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	done.Wait()
	w.said(keep.PiecesRefused)
}

// Between the refusal of the pieces and the one Create a delete of somebody else travels: the mark is asked again, and nothing
// is sent.
func TestTheMarkIsAskedAgainBeforeTheOneCreate(t *testing.T) {
	w, p, _, pieces := inPieces(t, data("f"), 4)
	p.commit = func() error { return largefile.ErrDenied }
	p.abort = func() error { w.files.aDeleteTravels("a", "f"); return nil }
	k := w.keeper(pieces)
	w.bad("f")
	err := replace(k, "f")
	var wait *keep.WaitError
	if _, there := p.get("f"); !errors.As(err, &wait) || there || p.count("create") != 0 {
		t.Errorf("there %v, %d creates, %v", there, p.count("create"), err)
	}
}

// An upload that broke off before pieces were given up is ended when its file goes by one Create. An abort that the store
// refuses holds nothing up.
func TestAnEarlierUploadIsEndedWhenItsFileGoesByOneCreate(t *testing.T) {
	for name, refused := range map[string]bool{"aborted": false, "the abort is refused": true} {
		t.Run(name, func(t *testing.T) {
			w, p, _, pieces := inPieces(t, data("f"), 4)
			h := largefile.NewHasher(4)
			_, _ = h.Write(data("g"))
			w.files.record(keep.File{Path: "g", Sums: h.Sum()}, "a", "b", "c")
			k := w.keeper(pieces)
			w.missing("f")
			w.missing("g")
			p.part = func(n int) error {
				if n == 2 {
					return errBroken
				}
				return nil
			}
			if err := replace(k, "f"); err == nil {
				t.Fatal("the upload did not break")
			}
			p.part = nil
			p.commit = func() error { return largefile.ErrDenied }
			if refused {
				p.abort = func() error { return largefile.ErrDenied }
			}
			for _, file := range []string{"g", "f"} {
				if err := replace(k, file); err != nil {
					t.Fatal(err)
				}
			}
			w.isRight("f")
			// u1 is the upload of f that broke off, u2 the one of g that was refused.
			if !slices.Equal(p.aborted, []string{"u2", "u1"}) {
				t.Errorf("aborted %q", p.aborted)
			}
		})
	}
}

// Until its Commit an upload has the idle time, also in a Copy of a large file, where the Commit has much more.
func TestACopyDoesNotWaitForAStoreThatStandsStill(t *testing.T) {
	big := bytes.Repeat([]byte("0123456789abcdef"), 51<<16) // 51 MiB: five seconds more at Commit
	for name, stand := range map[string]func(w *world, p *pieced, wait func()){
		"at a part": func(_ *world, p *pieced, wait func()) {
			p.part = func(int) error { wait(); return errBroken }
		},
		"at the comparison of a name that is taken": func(_ *world, p *pieced, wait func()) {
			p.set("f", big)
			p.open = func(string) error { wait(); return errBroken }
		},
	} {
		t.Run(name, func(t *testing.T) {
			w, p, _, pieces := inPieces(t, big, 8<<20)
			w.shelves["b"].set("f", big)
			w.files.set("b", "f", copies.Mark{Name: "f", Put: w.now()})
			release := make(chan struct{})
			t.Cleanup(func() { close(release) }) // before the server of p is stopped
			var stood atomic.Int64               // when the store first stood still
			stand(w, p, func() {
				stood.CompareAndSwap(0, time.Now().UnixNano())
				<-release
			})
			err := w.keeper(pieces, func(o *keep.KeeperOptions) { o.Idle = time.Second }).Copy(ctx)
			if at := stood.Load(); err == nil || at == 0 {
				t.Errorf("the store did not stand still: %v", err)
			} else if after := time.Since(time.Unix(0, at)); after > 4*time.Second {
				t.Errorf("after %s: %v", after, err)
			}
		})
	}
}
