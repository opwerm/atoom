package service_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"atoom.id/common/observe"
)

// shifted is t with its wall clock moved by d and its monotonic reading as it was: what a process sees after it was frozen for d, or
// after its wall clock was set. The first word of a time.Time with a monotonic reading holds the wall seconds above 30 bits.
func shifted(t time.Time, d time.Duration) time.Time {
	*(*uint64)(unsafe.Pointer(&t)) += uint64(int64(d/time.Second) << 30) //nolint:gosec // a test of clocks
	return t
}

// clientCalls is an observer that keeps the client calls of the seal contract.
type clientCalls struct {
	mu    sync.Mutex
	codes []string
}

func (c *clientCalls) Start(ctx context.Context, op observe.Op) (context.Context, func(observe.Outcome)) {
	if op.Side != observe.Client || op.Procedure != "atoom.seal.v1alpha1.SealService/Seal" {
		return ctx, nil
	}
	return ctx, func(o observe.Outcome) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.codes = append(c.codes, o.Code)
	}
}

// lines are the lines of the log that hold msg.
func lines(all *bytes.Buffer, msg string) (out []string) {
	for _, l := range strings.Split(all.String(), "\n") {
		if strings.Contains(l, msg) {
			out = append(out, l)
		}
	}
	return out
}

func TestTheCallsAreCounted(t *testing.T) {
	seen := &clientCalls{}
	t.Cleanup(observe.Set(seen, nil))
	p := newPKI(t)
	f := newFake()
	address := "http://" + loopback(t, f.handler())
	n := 0
	f.setFault(func(w http.ResponseWriter, _ *http.Request) bool {
		if n++; n > 2 {
			return false
		}
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	})
	var log bytes.Buffer
	o := options(p, both, address)
	o.Logger, o.TryTimeout = slog.New(slog.NewTextHandler(&log, nil)), time.Minute
	svc, c := start(t, o)
	standStill(svc) // the address stays held between the two refusals, however long the machine takes
	svc.SetSleep(func(context.Context, time.Duration) error { return nil })
	base := time.Now()
	now := base
	svc.SetCallClock(func() time.Time { return now })
	call := func() {
		t.Helper()
		if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
			t.Fatal(err)
		}
	}

	call()
	if got := lines(&log, "says too many"); len(got) != 1 || !strings.Contains(got[0], "address=0") {
		t.Errorf("one line for the wait: %q", got)
	}
	if got := lines(&log, "in one minute"); len(got) != 0 {
		t.Errorf("a count inside its minute: %q", got)
	}
	if want := []string{"unavailable", "unavailable", ""}; !slices.Equal(seen.codes, want) {
		t.Errorf("the observer saw %q, want %q", seen.codes, want)
	}
	// The process is frozen for ten minutes: the window is over by the wall clock alone.
	now = shifted(base, 10*time.Minute)
	call()
	got := lines(&log, "in one minute")
	if len(got) != 1 || !strings.Contains(got[0], "operation=seal sent=3 ok=1 too_many=2 failed=0 again=2") {
		t.Errorf("the first window: %q", got)
	}
	// A wall clock that was set back ends a window too.
	log.Reset()
	now = shifted(base, -time.Hour)
	call()
	if got := lines(&log, "in one minute"); len(got) != 1 || !strings.Contains(got[0], "sent=1 ok=1 too_many=0 failed=0 again=0") {
		t.Errorf("after the clock was set back: %q", got)
	}
	// Close writes what is left.
	log.Reset()
	svc.Close()
	if got := lines(&log, "in one minute"); len(got) != 1 || !strings.Contains(got[0], "sent=1 ") {
		t.Errorf("at the close: %q", got)
	}
}
