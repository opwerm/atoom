//go:build unix

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"atoom.id/blob/copies"
	"atoom.id/largefile"
	"atoom.id/largefile/keep"
)

func TestReplace(t *testing.T) {
	ctx := context.Background()
	h := newHall(t)
	h.add(t, "bad", "gone", "fine", "silent", "wrong")
	k := h.keeper(t, "vault")
	vault := h.shops["vault"]

	h.rot(t, "bad")
	replace(t, k, "bad")
	h.isRight(t, "bad")

	h.lose(t, "gone")
	replace(t, k, "gone")
	h.isRight(t, "gone")

	// The mark says bad and the copy is right: it is read, and kept.
	h.s.put(t, "vault", "fine", bad())
	replace(t, k, "fine")
	h.isRight(t, "fine")

	// The reading gets no answer: nothing is deleted.
	h.rot(t, "silent")
	vault.faults(func() { vault.noRead = func(string) bool { return true } })
	if err := k.Replace(ctx, "silent", opens("silent")); err == nil {
		t.Error("no answer to the reading was a success")
	}
	vault.faults(func() { vault.noRead = nil })

	// The mark says good and the copy is right: one wrong reading deletes nothing.
	h.add(t, "once")
	read := 0
	vault.faults(func() { vault.corrupt = func(string) bool { read++; return read == 1 } })
	replace(t, k, "once")
	vault.faults(func() { vault.corrupt = nil })
	h.isRight(t, "once")

	// Wrong new bytes touch nothing.
	h.rot(t, "wrong")
	before := h.s.mark(t, "vault", "wrong")
	is(t, k.Replace(ctx, "wrong", opens("another")), largefile.ErrDigest)
	if after := h.s.mark(t, "vault", "wrong"); after.Rev != before.Rev {
		t.Errorf("the mark was touched: %+v", after)
	}
	if n := vault.count("delete"); n != 1 {
		t.Errorf("%d deletes, want that of the bad copy alone", n)
	}
}

// What the next call finds after the process was killed after each step of Replace.
func TestReplaceKilledAtEachStep(t *testing.T) {
	if point := os.Getenv(envPoint); point != "" {
		h := childHall(t)
		at := func(p string) {
			if p == point {
				kill()
			}
		}
		k := h.keeper(t, "vault", func(o *keep.KeeperOptions) {
			o.Files = &hooked{Files: h.s, at: at}
			o.Delete = deleteHook{o.Delete, func() { at("Delete1") }}
		})
		// The first reader that is closed is that of the check of the new bytes.
		open := func() (io.ReadCloser, error) {
			r, err := opens("a")()
			return closeHook{r, func() { at("checked") }}, err
		}
		t.Fatal(k.Replace(context.Background(), "a", open))
	}
	for _, c := range []struct {
		step, point   string
		waits         bool
		reads, delete int // the deletes of the whole case
	}{
		{step: "1, the new bytes are checked", point: "checked", delete: 1},
		{step: "2, the mark is read", point: "Mark1", delete: 1},
		{step: "3, the copy is read", point: "PutMark1", delete: 1},
		{step: "4, the permit", point: "Permit1", waits: true, delete: 1},
		{step: "5, the delete, not noted", point: "Delete1", waits: true, delete: 1},
		{step: "5, the delete, noted", point: "Answered1", delete: 1},
		{step: "6, the upload", point: "before PutMark2", delete: 1},
		{step: "7, the mark", point: "PutMark2", delete: 1},
	} {
		t.Run(c.step, func(t *testing.T) {
			h := newHall(t)
			h.add(t, "a")
			h.rot(t, "a")
			h.killedAt(t, c.point)
			waited := replace(t, h.keeper(t, "vault"), "a")
			if (waited > 0) != c.waits {
				t.Errorf("waited %d times, want a wait: %v", waited, c.waits)
			}
			h.isRight(t, "a")
			if n := h.shops["vault"].count("delete"); n != c.delete {
				t.Errorf("%d deletes, want %d", n, c.delete)
			}
		})
	}
}

type closeHook struct {
	io.ReadCloser
	closed func()
}

func (c closeHook) Close() error {
	c.closed()
	return c.ReadCloser.Close()
}

// The answer to a delete is lost, and the delete lands just before Late ends: nothing is uploaded before, so the new copy stays.
func TestADeleteWithoutAnAnswerLandsLater(t *testing.T) {
	ctx := context.Background()
	h := newHall(t)
	h.add(t, "a")
	h.rot(t, "a")
	vault := h.shops["vault"]
	vault.faults(func() {
		vault.del = func(string) deletion { return deletion{lost: true, after: late - 200*time.Millisecond} }
	})
	k, other := h.keeper(t, "vault"), h.keeper(t, "vault")
	var wait *keep.WaitError
	if err := k.Replace(ctx, "a", opens("a")); !errors.As(err, &wait) || wait.For <= 0 || wait.For > late {
		t.Fatalf("no answer to the delete: %v", err)
	}
	// Until then every call is told to wait, and the rounds add nothing, also when the copy is gone by itself meanwhile.
	vault.faults(func() { vault.del = nil })
	if err := other.Replace(ctx, "a", opens("a")); !errors.As(err, &wait) {
		t.Fatalf("another process: %v", err)
	}
	if err := errors.Join(other.Copy(ctx), other.ReadBack(ctx)); err != nil {
		t.Fatal(err)
	}
	if n := vault.count("create"); n != 0 {
		t.Fatalf("%d uploads while the delete may land", n)
	}
	replace(t, k, "a")
	vault.landing.Wait()
	h.isRight(t, "a")
}

// A copy that the mark says is gone is not added while a delete may still land: the delete would take what was added.
func TestACopyAddsNothingWhileADeleteMayLand(t *testing.T) {
	ctx := context.Background()
	h := newHall(t)
	h.add(t, "a")
	h.rot(t, "a")
	vault := h.shops["vault"]
	vault.faults(func() {
		vault.del = func(string) deletion { return deletion{lost: true, after: late - 200*time.Millisecond} }
	})
	k := h.keeper(t, "vault")
	var wait *keep.WaitError
	if err := k.Replace(ctx, "a", opens("a")); !errors.As(err, &wait) {
		t.Fatalf("no answer to the delete: %v", err)
	}
	// The store loses the copy by itself before the delete arrives, and the listing finds it gone.
	vault.faults(func() { vault.del = nil })
	vault.set("a", nil)
	if err := k.FindGone(ctx); err != nil {
		t.Fatal(err)
	}
	if m := h.s.mark(t, "vault", "a"); !m.Mark.Missing || m.Wait <= 0 {
		t.Fatalf("the mark: %+v, %v to wait", m.Mark, m.Wait)
	}
	if err := k.Copy(ctx); err != nil || vault.count("create") != 0 {
		t.Fatalf("%d uploads while the delete may land: %v", vault.count("create"), err)
	}
	vault.landing.Wait()
	time.Sleep(late)
	if err := k.Copy(ctx); err != nil {
		t.Fatal(err)
	}
	h.isRight(t, "a")
}

// Two processes replace one copy. One is stopped at a point until the other has finished, and then goes on: the good copy stays.
func TestReplaceTwiceAtOnce(t *testing.T) {
	if point := os.Getenv(envPoint); point != "" {
		h := childHall(t)
		var later time.Duration // by which the clock of this process is ahead
		k := h.keeper(t, "vault", func(o *keep.KeeperOptions) {
			o.Now = func() time.Time { return time.Now().Add(later) }
			o.Files = &hooked{Files: h.s, at: func(p string) {
				if p != point {
					return
				}
				// The signal stops the process a moment later: without the wait for the SIGCONT the code under test would run on
				// past the point, with the clock already ahead, and its deadline would not see the stop.
				resumed := make(chan os.Signal, 1)
				signal.Notify(resumed, syscall.SIGCONT)
				if err := syscall.Kill(os.Getpid(), syscall.SIGSTOP); err != nil {
					t.Fatal(err)
				}
				<-resumed
				signal.Stop(resumed)
				// As long as it was stopped for a real process whose others stopped waiting: longer than the minute of a delete.
				later = 2 * time.Minute
			}}
		})
		fmt.Printf("RESULT %v\n", k.Replace(context.Background(), "a", opens("a")))
		return
	}
	for _, c := range []struct {
		when, point string
		readWrong   bool   // the new copy is read wrong once, before the stopped process goes on
		result      string // of the stopped process
	}{
		{when: "after the reading of the copy", point: "PutMark1", result: "RESULT <nil>"},
		{when: "before the permit", point: "Mark2", result: "RESULT <nil>"},
		{when: "before the permit, and the new copy is read wrong once", point: "Mark2", readWrong: true, result: "RESULT <nil>"},
		// Only the rev refuses this permit: the mark says bad again, of the new copy.
		{when: "after the second reading, and the new copy is read wrong once", point: "before Permit1", readWrong: true, result: "RESULT <nil>"},
		{when: "after the permit", point: "Permit1", result: "came too late"},
	} {
		t.Run(c.when, func(t *testing.T) {
			h := newHall(t)
			h.add(t, "a")
			h.rot(t, "a")
			resume := h.stoppedAt(t, c.point)
			replace(t, h.keeper(t, "vault"), "a")
			h.isRight(t, "a")
			vault := h.shops["vault"]
			if c.readWrong {
				once := true
				vault.faults(func() {
					vault.corrupt = func(string) bool { was := once; once = false; return was }
				})
				if err := h.keeper(t, "vault").ReadBack(context.Background()); err != nil {
					t.Fatal(err)
				}
				if !h.s.mark(t, "vault", "a").Mark.Bad {
					t.Fatal("the wrong reading did not mark the copy")
				}
			}
			if out := resume(); !strings.Contains(out, c.result) {
				t.Errorf("the stopped process: %s; want %q", out, c.result)
			}
			if !vault.right("a") {
				t.Error("the good copy is gone")
			}
			if n := vault.count("delete"); n != 1 {
				t.Errorf("%d deletes, want 1", n)
			}
			replace(t, h.keeper(t, "vault"), "a")
			h.isRight(t, "a")
		})
	}
}

// A reading of the bad copy that ends after it was replaced changes no mark and raises no alert.
func TestAnOldFindingIsDropped(t *testing.T) {
	ctx := context.Background()
	h := newHall(t)
	h.add(t, "a")
	h.shops["vault"].set("a", []byte("rot"))
	vault := h.shops["vault"]
	began, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	vault.faults(func() {
		vault.hold = func(string) {
			held := false
			first.Do(func() { held = true })
			if held {
				close(began)
				<-release
			}
		}
	})
	slow := h.keeper(t, "vault", func(o *keep.KeeperOptions) { o.Alert = func(a keep.Alert) { t.Errorf("an old finding: %+v", a) } })
	done := make(chan error, 1)
	go func() { done <- slow.ReadBack(ctx) }()
	<-began
	replace(t, h.keeper(t, "vault"), "a")
	after := h.s.mark(t, "vault", "a")
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if now := h.s.mark(t, "vault", "a"); now.Rev != after.Rev || now.Mark != after.Mark {
		t.Errorf("the mark changed: %+v, was %+v", now.Mark, after.Mark)
	}
	h.isRight(t, "a")
}

// unknowns puts n objects into the vault that the tables do not know.
func (h *hall) unknowns(n int) {
	for i := range n {
		h.shops["vault"].set(fmt.Sprintf("u/%04d", i), []byte("x"))
	}
}

// listed calls FindGone until the listing of the vault is at its end.
func (h *hall) listed(t *testing.T, k *keep.Keeper) {
	t.Helper()
	ctx := context.Background()
	for range 100 {
		if err := k.FindGone(ctx); err != nil {
			t.Fatal(err)
		}
		position, _, err := h.s.Listing(ctx, "vault")
		if err != nil {
			t.Fatal(err)
		}
		if position == "" {
			return
		}
	}
	t.Fatal("the listing does not end")
}

func oneUnknown(t *testing.T, alerts []keep.Alert, count int64) {
	t.Helper()
	var unknown []keep.Alert
	for _, a := range alerts {
		if a.Kind == copies.Unknown {
			unknown = append(unknown, a)
		}
	}
	if len(unknown) != 1 || unknown[0].Count != count || unknown[0].Store != "vault" {
		t.Errorf("the alerts about unknown names: %+v; want one with %d", unknown, count)
	}
}

// While one loop lists a page, another does the whole call for the same page: the page counts once, and a lost copy is marked.
func TestTwoLoopsOfOneStore(t *testing.T) {
	ctx := context.Background()
	h := newHall(t)
	h.add(t, "v")
	h.unknowns(250)
	vault := h.shops["vault"]
	vault.set("v", nil)
	one, two := h.keeper(t, "vault"), h.keeper(t, "vault")
	var inner sync.Mutex
	var errs []error
	vault.faults(func() {
		vault.listing = func() {
			if !inner.TryLock() {
				return
			}
			defer inner.Unlock()
			if err := two.FindGone(ctx); err != nil {
				errs = append(errs, err)
			}
		}
	})
	h.listed(t, one)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	alerts := h.heard()
	oneUnknown(t, alerts, 250)
	if len(alerts) != 2 {
		t.Errorf("%+v; want the lost copy and the unknown names", alerts)
	}
	if !h.s.mark(t, "vault", "v").Mark.Missing {
		t.Error("the lost copy is not marked")
	}
}

// 1,000 unknown objects are one alert, also when a process was killed in the middle of the listing, and Unknown names them.
func TestUnknownIsOneAlert(t *testing.T) {
	ctx := context.Background()
	if point := os.Getenv(envPoint); point != "" {
		h := childHall(t)
		k := h.keeper(t, "vault", func(o *keep.KeeperOptions) {
			o.Files = &hooked{Files: h.s, at: func(p string) {
				if p == point {
					kill()
				}
			}}
		})
		h.listed(t, k)
		t.Fatal("not killed")
	}
	h := newHall(t)
	h.add(t, "u/0500x")
	h.unknowns(1000)
	// Killed before a page is counted, and then after one is.
	h.killedAt(t, "before SetListing4")
	h.killedAt(t, "SetListing3")
	// Six pages of 100, one of them with the known name.
	if _, n, err := h.s.Listing(ctx, "vault"); err != nil || n != 599 {
		t.Fatalf("%d unknown names counted on the way, %v; want 599", n, err)
	}
	h.listed(t, h.keeper(t, "vault"))
	oneUnknown(t, h.heard(), 1000)
	var names []string
	if err := h.keeper(t, "vault").Unknown(ctx, func(e copies.Entry) error { names = append(names, e.Name); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(names) != 1000 || !slices.IsSorted(names) || slices.Contains(names, "u/0500x") {
		t.Errorf("%d names", len(names))
	}
}

// slowly gives the bytes of a file, the last of them once go is closed.
func slowly(name string, began chan<- struct{}, goOn <-chan struct{}) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) {
		r, w := io.Pipe()
		go func() {
			b := bytesOf(name)
			if _, err := w.Write(b[:len(b)/2]); err != nil {
				return
			}
			close(began)
			<-goOn
			_, err := w.Write(b[len(b)/2:])
			_ = w.CloseWithError(err)
		}()
		return r, nil
	}
}

// A reserved name is given up while its upload runs: the upload lands later.
func TestAGivenUpUploadLandsLater(t *testing.T) {
	ctx := context.Background()
	for _, again := range []bool{false, true} {
		t.Run(fmt.Sprintf("beside a new upload: %v", again), func(t *testing.T) {
			h := newHall(t)
			f := recordOf("a")
			vault := h.shops["vault"]
			if err := h.s.reserve(f); err != nil {
				t.Fatal(err)
			}
			began, goOn := make(chan struct{}), make(chan struct{})
			old := make(chan error, 1)
			go func() { old <- keep.Upload(ctx, h.clients["vault"], f, slowly("a", began, goOn)) }()
			<-began
			if freed, err := h.s.GiveUp(ctx, "a"); err != nil || !freed {
				t.Fatal(freed, err)
			}
			record := func() {
				h.s.record(t, "vault", f)
				h.isRight(t, "a")
			}
			if again {
				if err := h.s.reserve(f); err != nil {
					t.Fatal(err)
				}
				if err := keep.Upload(ctx, h.clients["vault"], f, opens("a")); err != nil {
					t.Fatal(err)
				}
				record()
			}
			close(goOn)
			if err := <-old; err != nil {
				t.Fatalf("the old upload: %v", err)
			}
			if !vault.right("a") || vault.count("create") != 1 {
				t.Fatalf("%d copies were taken", vault.count("create"))
			}
			k := h.keeper(t, "vault")
			h.listed(t, k)
			if again {
				if n := scalar[int](t, h.s, `SELECT count(*) FROM $s.files`); n != 1 {
					t.Errorf("%d files", n)
				}
				if a := h.heard(); len(a) != 0 {
					t.Errorf("alerts: %+v", a)
				}
				return
			}
			// Nobody tries again: an object that nobody knows, and nothing touches it. Its uploader may record it all the same.
			oneUnknown(t, h.heard(), 1)
			if err := pgx.BeginFunc(ctx, h.s.pool, func(tx pgx.Tx) error { return h.s.Record(ctx, tx, "vault", f) }); err != nil {
				t.Fatal(err)
			}
			h.isRight(t, "a")
		})
	}
}

// 300 bad copies that nothing can repair by itself hold up no new file.
func TestAStuckFileHoldsUpNothing(t *testing.T) {
	ctx := context.Background()
	h := newHall(t)
	var stuck []string
	for i := range 300 {
		stuck = append(stuck, fmt.Sprintf("stuck/%03d", i))
	}
	h.add(t, stuck...)
	h.s.sql(t, `UPDATE $s.marks SET put_at = now(), bad = true WHERE store = 'vault'`)
	h.shops["house"].set("new", bytesOf("new"))
	h.s.record(t, "house", recordOf("new"))
	k := h.keeper(t, "vault")
	for range len(stuck)/100 + 1 {
		if err := k.Copy(ctx); err != nil {
			t.Fatal(err)
		}
	}
	h.isRight(t, "new")
}
