package ctaphid_test

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"atoom.id/key/usbhid/ctaphid"
	"atoom.id/key/usbhid/usbhidtest"
)

// Every test here runs against the simulated key of usbhidtest, on its virtual clock. None opens a device or reads sysfs.

var both = []ctaphid.Command{ctaphid.CommandInfo, ctaphid.CommandSelection}

// ended is a context that a test ends by hand, with the error it wants: its deadline is an hour away on the machine's clock.
type ended struct {
	context.Context
	mu   sync.Mutex
	err  error
	done chan struct{}
}

func newCtx(t *testing.T) *ended {
	t.Helper()
	base, cancel := context.WithTimeout(context.Background(), time.Hour)
	t.Cleanup(cancel)
	return &ended{Context: base, done: make(chan struct{})}
}

func (e *ended) Done() <-chan struct{} { return e.done }

func (e *ended) Err() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.err
}

func (e *ended) end(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.err == nil {
		e.err = err
		close(e.done)
	}
}

func open(t *testing.T, spec usbhidtest.Spec) (*ctaphid.Key, *usbhidtest.Key) {
	t.Helper()
	clock := usbhidtest.NewClock()
	sim := usbhidtest.NewKey(clock, spec)
	k, err := ctaphid.Open(newCtx(t), sim.Device(), ctaphid.Options{Allow: both, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k.Close() })
	return k, sim
}

// until waits, on the machine's clock, for another goroutine to do its part. It gives up after a few seconds, and the test
// then fails by what it finds.
func until(done func() bool) {
	for end := time.Now().Add(5 * time.Second); !done() && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
}

// whenWaiting runs fn once, after a frame that moves while the selection is open in the key and at least one keepalive was read.
func whenWaiting(sim *usbhidtest.Key, fn func()) {
	var seen atomic.Int32
	var once sync.Once
	sim.OnFrame(func(int) {
		if sim.Waiting() && seen.Add(1) > 2 {
			once.Do(fn)
		}
	})
}

func cmds(sim *usbhidtest.Key) []byte {
	var out []byte
	for _, m := range sim.Sent() {
		out = append(out, m.Cmd)
	}
	return out
}

const (
	sentInit   = 0x06
	sentCBOR   = 0x10
	sentCancel = 0x11
	sentInfo   = 0x42
)

func wantSent(t *testing.T, sim *usbhidtest.Key, want ...byte) {
	t.Helper()
	if got := cmds(sim); !slices.Equal(got, want) {
		t.Errorf("the host sent %#x, want %#x", got, want)
	}
}
