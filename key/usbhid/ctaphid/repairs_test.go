package ctaphid_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"atoom.id/key/usbhid/ctaphid"
	"atoom.id/key/usbhid/usbhidtest"
)

// A key that drops a CANCEL and goes on with its keepalives gets it again.
func TestCancelIsSentAgain(t *testing.T) {
	k, sim := open(t, usbhidtest.Spec{DropCancels: 2})
	ctx := newCtx(t)
	whenWaiting(sim, func() { ctx.end(context.Canceled) })
	if _, err := k.Do(ctx, ctaphid.CommandSelection, nil, nil); !errors.Is(err, context.Canceled) || errors.Is(err, ctaphid.ErrStillWaiting) {
		t.Fatal(err)
	}
	wantSent(t, sim, sentInit, sentCBOR, sentCancel, sentCancel, sentCancel)
	if sim.Waiting() {
		t.Error("the key still waits")
	}
}

func TestShortBusyIsAskedAgain(t *testing.T) {
	k, sim := open(t, usbhidtest.Spec{Busy: 3, TouchAfter: 2})
	if _, err := k.Do(newCtx(t), ctaphid.CommandSelection, nil, nil); err != nil {
		t.Fatal(err)
	}
	wantSent(t, sim, sentInit, sentCBOR, sentCBOR, sentCBOR, sentCBOR)
}

func TestLongBusyEndsAfterAboutASecond(t *testing.T) {
	clock := usbhidtest.NewClock()
	sim := usbhidtest.NewKey(clock, usbhidtest.Spec{})
	k, err := ctaphid.Open(newCtx(t), sim.Device(), ctaphid.Options{Allow: both, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = k.Close() }()
	sim.Occupy(true)
	start := clock.Now()
	if _, err := k.Do(newCtx(t), ctaphid.CommandSelection, nil, nil); !errors.Is(err, ctaphid.ErrBusyElsewhere) {
		t.Fatal(err)
	}
	if took := clock.Now().Sub(start); took != time.Second {
		t.Errorf("busy was given up after %v", took)
	}
	if n := len(sim.Sent()) - 1; n != 11 {
		t.Errorf("%d requests went out, want one every 100 ms for a second", n)
	}
}

// Nothing is open while a busy key is waited for, so a call that gives up then sends no CANCEL.
func TestGivenUpWhileBusy(t *testing.T) {
	k, sim := open(t, usbhidtest.Spec{})
	sim.Occupy(true)
	ctx := newCtx(t)
	sim.OnFrame(func(n int) {
		if n >= 4 { // the request and "busy" have moved
			ctx.end(context.Canceled)
		}
	})
	_, err := k.Do(ctx, ctaphid.CommandSelection, nil, nil)
	if !errors.Is(err, ctaphid.ErrBusyElsewhere) || !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	wantSent(t, sim, sentInit, sentCBOR)
}

func TestQuietKeyIsAnAnswerLost(t *testing.T) {
	clock := usbhidtest.NewClock()
	sim := usbhidtest.NewKey(clock, usbhidtest.Spec{Quiet: true})
	k, err := ctaphid.Open(newCtx(t), sim.Device(), ctaphid.Options{Allow: both, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = k.Close() }()
	ctx := newCtx(t)
	var frames atomic.Int32
	sim.OnFrame(func(int) {
		if frames.Add(1) > 100 { // without the notice of silence the call would go on to the end of ctx
			ctx.end(context.DeadlineExceeded)
		}
	})
	start := clock.Now()
	if _, err := k.Do(ctx, ctaphid.CommandSelection, nil, nil); !errors.Is(err, ctaphid.ErrAnswerLost) {
		t.Fatal(err)
	}
	// One keepalive after 100 ms, 2 seconds of nothing, 1 second of reading after CANCEL.
	if took := clock.Now().Sub(start); took != 3100*time.Millisecond {
		t.Errorf("the call took %v", took)
	}
	wantSent(t, sim, sentInit, sentCBOR, sentCancel)
	if _, err := k.Do(newCtx(t), ctaphid.CommandInfo, nil, nil); !errors.Is(err, ctaphid.ErrAnswerLost) {
		t.Error("a later call:", err)
	}
}

// A function that is slow hears only the newest status, and nothing once the answer is there.
func TestNoStatusAfterTheAnswer(t *testing.T) {
	k, sim := open(t, usbhidtest.Spec{Statuses: []byte{1, 2, 1, 2}, TouchAfter: 4})
	entered, release := make(chan struct{}), make(chan struct{})
	var first, let sync.Once
	sim.OnFrame(func(n int) {
		switch {
		case n == 5: // the first keepalive was handed to the function
			<-entered
		case n > 5 && !sim.Waiting(): // the answer is read now
			let.Do(func() { time.AfterFunc(50*time.Millisecond, func() { close(release) }) })
		}
	})
	var got []ctaphid.Status
	_, err := k.Do(newCtx(t), ctaphid.CommandSelection, nil, func(s ctaphid.Status) {
		got = append(got, s)
		first.Do(func() { close(entered) })
		<-release
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []ctaphid.Status{ctaphid.Processing}) {
		t.Errorf("statuses %v", got)
	}
}

func TestSerialFromVersion41(t *testing.T) {
	for _, c := range []struct {
		version [3]byte
		asked   bool
	}{{[3]byte{3, 5, 0}, false}, {[3]byte{4, 0, 9}, false}, {[3]byte{4, 1, 0}, true}, {[3]byte{5, 0, 0}, true}} {
		k, sim := open(t, usbhidtest.Spec{Version: c.version})
		_, err := k.Serial(newCtx(t))
		if c.asked {
			if err != nil {
				t.Error(c.version, err)
			}
			wantSent(t, sim, sentInit, sentInfo)
			continue
		}
		if !errors.Is(err, ctaphid.ErrNoSerial) {
			t.Error(c.version, err)
		}
		wantSent(t, sim, sentInit)
	}
}

// told collects the calls of onKey.
type told struct {
	mu sync.Mutex
	m  map[int][]error
}

func (o *told) tell(i int, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.m == nil {
		o.m = map[int][]error{}
	}
	o.m[i] = append(o.m[i], err)
}

// A key without FIDO_2_1 gets no selection, and the caller hears at once which keys wait and which do not.
func TestSelectOneTellsWhichKeysWait(t *testing.T) {
	old := append([]byte{0xA1, 0x01, 0x81, 0x68}, "FIDO_2_0"...)
	keys, sims := three(t, [3]usbhidtest.Spec{{}, {Info: old}, {}})
	var o told
	var early atomic.Bool
	sims[0].OnFrame(func(int) {
		o.mu.Lock()
		all := len(o.m) == 3 // both others wait, and the old one was told
		o.mu.Unlock()
		if all && !early.Swap(true) {
			sims[0].Touch()
		}
	})
	ctx := newCtx(t)
	stop := time.AfterFunc(5*time.Second, func() { ctx.end(context.DeadlineExceeded) })
	defer stop.Stop()
	s, err := ctaphid.SelectOne(ctx, o.tell, keys...)
	if err != nil {
		t.Fatal(err)
	}
	if !early.Load() || !slices.Equal(s.Touched, []int{0}) {
		t.Fatalf("%v %v", s.Touched, s.Errs)
	}
	if !errors.Is(s.Errs[1], ctaphid.ErrNoBlink) {
		t.Error(s.Errs[1])
	}
	wantSent(t, sims[1], sentInit, sentCBOR)
	if d := sims[1].Sent()[1].Data; !slices.Equal(d, []byte{0x04}) {
		t.Errorf("the old key got %#x", d)
	}
	if len(o.m[0]) != 1 || o.m[0][0] != nil || len(o.m[1]) != 1 || !errors.Is(o.m[1][0], ctaphid.ErrNoBlink) || len(o.m[2]) != 1 || o.m[2][0] != nil {
		t.Errorf("told %v", o.m)
	}
}

// A key that is busy for a short while stays in SelectOne.
func TestSelectOneShortBusy(t *testing.T) {
	keys, sims := three(t, [3]usbhidtest.Spec{{Busy: 2}, {}, {}})
	sims[0].OnFrame(func(int) {
		if sims[0].Waiting() && sims[1].Waiting() && sims[2].Waiting() {
			sims[0].Touch()
		}
	})
	s, err := ctaphid.SelectOne(newCtx(t), nil, keys...)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.Touched, []int{0}) {
		t.Fatalf("%v %v", s.Touched, s.Errs)
	}
}
