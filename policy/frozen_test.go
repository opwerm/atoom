package policy

import (
	"context"
	"sync"
	"testing"
	"time"

	"atoom.id/common/age/agetest"
	sourcev1alpha1 "atoom.id/source/gen/atoom/source/v1alpha1"
)

// After a freeze the set is older than the poll time by the wall clock alone: ReloadIfDue reads once for all who ask at that moment.
func TestReloadIfDueAfterAFreeze(t *testing.T) {
	for name, step := range map[string]time.Duration{"frozen": 10 * time.Minute, "set back": -time.Hour} {
		t.Run(name, func(t *testing.T) {
			f := newFakeSource(sourcev1alpha1.Watch_POLL)
			f.set(bundleOf(t, permitAll))
			l, err := New(context.Background(), Options{Source: f.client(t)})
			if err != nil {
				t.Fatal(err)
			}
			base := l.tried
			now := base
			l.now = func() time.Time { return now }
			old := l.Current().Digest()
			f.set(bundleOf(t, map[string]string{"none": `forbid (principal, action, resource);`}))
			if _, ran := l.ReloadIfDue(t.Context()); ran || f.readCount() != 1 {
				t.Fatalf("a pass before its time: %v, %d reads", ran, f.readCount())
			}

			now = agetest.Step(base, step)
			var wg sync.WaitGroup
			for range 16 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					l.ReloadIfDue(t.Context())
					if l.Current().Digest() == old {
						t.Error("the old set after ReloadIfDue")
					}
				}()
			}
			wg.Wait()
			if got := f.readCount(); got != 2 {
				t.Errorf("%d reads, want one more for all", got)
			}

			// A pass that fails keeps the set, and the next is made MinInterval later.
			f.setDown(true)
			in := l.Current().Digest()
			now = agetest.Step(now, time.Minute)
			if out, ran := l.ReloadIfDue(t.Context()); !ran || out.Result != Unavailable || l.Current().Digest() != in {
				t.Fatalf("with the source down: %v %v", ran, out.Result)
			}
			if since, _ := l.Behind(); since.IsZero() {
				t.Error("not behind after a failed pass")
			}
			if _, ran := l.ReloadIfDue(t.Context()); ran {
				t.Error("a second try at once")
			}
			now = agetest.Step(now, 2*time.Second)
			if _, ran := l.ReloadIfDue(t.Context()); !ran || f.readCount() != 4 {
				t.Errorf("after MinInterval: %v, %d reads", ran, f.readCount())
			}
		})
	}
}

// A refused document is read at each call that is due, and reported once in the time between two polls while it is the same.
func TestReloadIfDueReportsARefusedDocumentOnce(t *testing.T) {
	f := newFakeSource(sourcev1alpha1.Watch_POLL)
	f.set(bundleOf(t, permitAll))
	var reports int
	l, err := New(context.Background(), Options{Source: f.client(t), OnReload: func(Outcome) { reports++ }})
	if err != nil {
		t.Fatal(err)
	}
	now := l.tried
	l.now = func() time.Time { return now }
	reports = 0
	call := func(after time.Duration, want Result, told int) {
		t.Helper()
		now = now.Add(after)
		out, ran := l.ReloadIfDue(t.Context())
		if !ran || out.Result != want || reports != told {
			t.Errorf("ran %v, %v, %d reports; want %v and %d", ran, out.Result, reports, want, told)
		}
	}
	f.set([]byte("not a bundle"))
	call(2*DefaultPollEvery, Rejected, 1)
	call(DefaultMinInterval, Rejected, 1)
	call(DefaultMinInterval, Rejected, 1)
	f.set([]byte("another that is not one"))
	call(DefaultMinInterval, Rejected, 2)
	call(DefaultPollEvery, Rejected, 3)
	// A pass of Reload reports as it always did.
	if out := l.Reload(t.Context()); out.Result != Rejected || reports != 4 {
		t.Errorf("Reload: %v, %d reports", out.Result, reports)
	}
	f.set(bundleOf(t, map[string]string{"none": `forbid (principal, action, resource);`}))
	call(DefaultMinInterval, Applied, 5)
}
