package ctaphid_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"atoom.id/key/usbhid"
	"atoom.id/key/usbhid/ctaphid"
	"atoom.id/key/usbhid/usbhidtest"
)

func TestInfo(t *testing.T) {
	info := bytes.Repeat([]byte{0xA5}, 200) // several frames
	k, sim := open(t, usbhidtest.Spec{Info: info})
	got, err := k.Do(newCtx(t), ctaphid.CommandInfo, nil, nil)
	if err != nil || !bytes.Equal(got, info) {
		t.Fatalf("%d bytes, %v", len(got), err)
	}
	wantSent(t, sim, sentInit, sentCBOR)
	if m := sim.Sent()[1]; !bytes.Equal(m.Data, []byte{0x04}) {
		t.Errorf("getInfo went out as %#x", m.Data)
	}
}

func TestSelectionTouched(t *testing.T) {
	k, sim := open(t, usbhidtest.Spec{})
	var got []ctaphid.Status
	if _, err := k.Do(newCtx(t), ctaphid.CommandSelection, nil, func(s ctaphid.Status) {
		got = append(got, s)
		sim.Touch()
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []ctaphid.Status{ctaphid.TouchNeeded}) {
		t.Errorf("statuses %v", got)
	}
	wantSent(t, sim, sentInit, sentCBOR)
	if m := sim.Sent()[1]; !bytes.Equal(m.Data, []byte{0x0B}) {
		t.Errorf("selection went out as %#x", m.Data)
	}
}

func TestStatusChangesOnly(t *testing.T) {
	k, sim := open(t, usbhidtest.Spec{Statuses: []byte{2, 2, 1, 1, 7, 2}, TouchAfter: 7})
	var got []ctaphid.Status
	var told atomic.Int32
	// The keepalives are frames 4 on, and the status changes with frames 4, 6 and 9: each is told before the next is read.
	sim.OnFrame(func(n int) {
		want := 0
		for _, changed := range []int{4, 6, 9} {
			if n > changed {
				want++
			}
		}
		until(func() bool { return int(told.Load()) >= want })
	})
	if _, err := k.Do(newCtx(t), ctaphid.CommandSelection, nil, func(s ctaphid.Status) {
		got = append(got, s)
		told.Add(1)
	}); err != nil {
		t.Fatal(err)
	}
	want := []ctaphid.Status{ctaphid.TouchNeeded, ctaphid.Processing, ctaphid.TouchNeeded}
	if !slices.Equal(got, want) {
		t.Errorf("statuses %v, want %v", got, want)
	}
}

func TestNothingIsSentForARefusedCall(t *testing.T) {
	clock := usbhidtest.NewClock()
	sim := usbhidtest.NewKey(clock, usbhidtest.Spec{})
	if _, err := ctaphid.Open(newCtx(t), sim.Device(), ctaphid.Options{Allow: []ctaphid.Command{0x07}}); !errors.Is(err, ctaphid.ErrUnknownCommand) {
		t.Fatal(err)
	}
	wantSent(t, sim)
	k, err := ctaphid.Open(newCtx(t), sim.Device(), ctaphid.Options{Clock: clock}) // allows nothing
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = k.Close() }()
	done := newCtx(t)
	done.end(context.Canceled)
	for _, c := range []struct {
		name string
		ctx  context.Context
		c    ctaphid.Command
		body []byte
		want error
	}{
		{"info not allowed", newCtx(t), ctaphid.CommandInfo, nil, ctaphid.ErrNotAllowed},
		{"selection not allowed", newCtx(t), ctaphid.CommandSelection, nil, ctaphid.ErrNotAllowed},
		{"reset", newCtx(t), 0x07, nil, ctaphid.ErrUnknownCommand},
		{"another", newCtx(t), 0x01, nil, ctaphid.ErrUnknownCommand},
	} {
		if _, err := k.Do(c.ctx, c.c, c.body, nil); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	wantSent(t, sim, sentInit)

	k2, sim2 := open(t, usbhidtest.Spec{})
	if _, err := k2.Do(newCtx(t), ctaphid.CommandInfo, []byte{1}, nil); !errors.Is(err, ctaphid.ErrBody) {
		t.Error(err)
	}
	if _, err := k2.Do(context.Background(), ctaphid.CommandInfo, nil, nil); !errors.Is(err, ctaphid.ErrNoDeadline) {
		t.Error(err)
	}
	if _, err := k2.Serial(context.Background()); !errors.Is(err, ctaphid.ErrNoDeadline) {
		t.Error(err)
	}
	if _, err := k2.Do(done, ctaphid.CommandInfo, nil, nil); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	wantSent(t, sim2, sentInit)
}

// Every way out of a request that is open sends CANCEL and reads the final answer.
func TestEveryWayOutCancels(t *testing.T) {
	cancelled := func(t *testing.T, sim *usbhidtest.Key) {
		t.Helper()
		wantSent(t, sim, sentInit, sentCBOR, sentCancel)
		if sim.Waiting() {
			t.Error("the key still waits")
		}
	}
	for _, reason := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(reason.Error(), func(t *testing.T) {
			k, sim := open(t, usbhidtest.Spec{})
			ctx := newCtx(t)
			whenWaiting(sim, func() { ctx.end(reason) })
			_, err := k.Do(ctx, ctaphid.CommandSelection, nil, nil)
			if !errors.Is(err, reason) {
				t.Error(err)
			}
			cancelled(t, sim)
			// The key answered, so it is free and the Key goes on.
			sim.OnFrame(nil)
			if _, err := k.Do(newCtx(t), ctaphid.CommandInfo, nil, nil); err != nil {
				t.Error("the next call:", err)
			}
		})
	}
	t.Run("a real context ends while the call waits", func(t *testing.T) {
		k, sim := open(t, usbhidtest.Spec{})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if _, err := k.Do(ctx, ctaphid.CommandSelection, nil, nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Error(err)
		}
		cancelled(t, sim)
	})
	t.Run("Close from another goroutine", func(t *testing.T) {
		k, sim := open(t, usbhidtest.Spec{})
		closed := make(chan error, 1)
		whenWaiting(sim, func() { go func() { closed <- k.Close() }() })
		_, err := k.Do(newCtx(t), ctaphid.CommandSelection, nil, nil)
		if !errors.Is(err, ctaphid.ErrClosed) {
			t.Error(err)
		}
		if err := <-closed; err != nil {
			t.Error(err)
		}
		cancelled(t, sim)
		if !sim.Closed() {
			t.Error("the device is open")
		}
		if err := k.Close(); err != nil {
			t.Error("second Close:", err)
		}
		if _, err := k.Do(newCtx(t), ctaphid.CommandInfo, nil, nil); !errors.Is(err, ctaphid.ErrClosed) {
			t.Error("after Close:", err)
		}
	})
	t.Run("onWait panics", func(t *testing.T) {
		k, sim := open(t, usbhidtest.Spec{})
		func() {
			defer func() {
				if p := recover(); p != "boom" {
					t.Errorf("recovered %v", p)
				}
			}()
			_, _ = k.Do(newCtx(t), ctaphid.CommandSelection, nil, func(ctaphid.Status) { panic("boom") })
			t.Error("Do returned")
		}()
		cancelled(t, sim)
		if _, err := k.Do(newCtx(t), ctaphid.CommandInfo, nil, nil); err != nil {
			t.Error("the next call:", err)
		}
	})
	t.Run("onWait blocks for ever", func(t *testing.T) {
		k, sim := open(t, usbhidtest.Spec{})
		ctx := newCtx(t)
		entered, release := make(chan struct{}), make(chan struct{})
		defer close(release)
		var blocked atomic.Bool
		sim.OnFrame(func(int) {
			if blocked.Load() {
				ctx.end(context.Canceled)
			}
		})
		_, err := k.Do(ctx, ctaphid.CommandSelection, nil, func(ctaphid.Status) {
			blocked.Store(true)
			close(entered)
			<-release
		})
		if !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		<-entered
		cancelled(t, sim)
	})
	t.Run("onWait calls the key", func(t *testing.T) {
		k, sim := open(t, usbhidtest.Spec{})
		var inUse, closeErr error
		var once sync.Once
		_, err := k.Do(newCtx(t), ctaphid.CommandSelection, nil, func(ctaphid.Status) {
			once.Do(func() {
				_, inUse = k.Do(newCtx(t), ctaphid.CommandInfo, nil, nil)
				closeErr = k.Close()
			})
		})
		if !errors.Is(err, ctaphid.ErrClosed) || !errors.Is(inUse, ctaphid.ErrInUse) || closeErr != nil {
			t.Errorf("Do %v, inside %v, Close %v", err, inUse, closeErr)
		}
		cancelled(t, sim)
	})
	t.Run("a panic below", func(t *testing.T) {
		k, sim := open(t, usbhidtest.Spec{})
		whenWaiting(sim, func() { panic("below") })
		func() {
			defer func() {
				if p := recover(); p != "below" {
					t.Errorf("recovered %v", p)
				}
			}()
			_, _ = k.Do(newCtx(t), ctaphid.CommandSelection, nil, nil)
		}()
		cancelled(t, sim)
		if _, err := k.Do(newCtx(t), ctaphid.CommandInfo, nil, nil); !errors.Is(err, ctaphid.ErrProtocol) {
			t.Error("a Key after a panic:", err)
		}
	})
}

func TestTouchAndCancelCross(t *testing.T) {
	k, sim := open(t, usbhidtest.Spec{CrossTouch: true})
	ctx := newCtx(t)
	whenWaiting(sim, func() { ctx.end(context.Canceled) })
	if _, err := k.Do(ctx, ctaphid.CommandSelection, nil, nil); err != nil {
		t.Fatal("a success stays a success:", err)
	}
	wantSent(t, sim, sentInit, sentCBOR, sentCancel)
}

func TestFinalAnswerLate(t *testing.T) {
	for _, c := range []struct {
		late time.Duration
		want error
	}{{ctaphid.CancelWait * 9 / 10, context.Canceled}, {2 * ctaphid.CancelWait, ctaphid.ErrStillWaiting}} {
		t.Run(c.late.String(), func(t *testing.T) {
			k, sim := open(t, usbhidtest.Spec{LateAnswer: c.late})
			ctx := newCtx(t)
			whenWaiting(sim, func() { ctx.end(context.Canceled) })
			_, err := k.Do(ctx, ctaphid.CommandSelection, nil, nil)
			if !errors.Is(err, c.want) || !errors.Is(err, context.Canceled) {
				t.Error(err)
			}
		})
	}
}

func TestSilentKey(t *testing.T) {
	k, sim := open(t, usbhidtest.Spec{Silent: true, TouchAfter: 5})
	ctx := newCtx(t)
	seen := make(chan ctaphid.Status, 8)
	var reads atomic.Int32
	sim.OnFrame(func(n int) {
		sim.Touch()
		if n == 5 { // only the newest status is kept: the first one is told before the next one is read
			until(func() bool { return len(seen) == 1 })
		}
		// The deadline passes once both statuses were told: a status still waiting then would be dropped.
		if reads.Add(1) > 20 && len(seen) == 2 {
			ctx.end(context.DeadlineExceeded)
		}
	})
	_, err := k.Do(ctx, ctaphid.CommandSelection, nil, func(s ctaphid.Status) { seen <- s })
	if !errors.Is(err, ctaphid.ErrStillWaiting) {
		t.Fatal(err)
	}
	if len(seen) != 2 || <-seen != ctaphid.TouchNeeded || <-seen != ctaphid.Processing {
		t.Error("the statuses were not touch needed, then processing")
	}
	// Nothing more goes out on this Key.
	if _, err := k.Do(newCtx(t), ctaphid.CommandInfo, nil, nil); !errors.Is(err, ctaphid.ErrStillWaiting) {
		t.Error("a later call:", err)
	}
	if _, err := k.Serial(newCtx(t)); !errors.Is(err, ctaphid.ErrStillWaiting) {
		t.Error("a later serial:", err)
	}
	// Each keepalive after a CANCEL brings one more, and nothing else goes out.
	got := cmds(sim)
	if len(got) < 3 || got[0] != sentInit || got[1] != sentCBOR || slices.ContainsFunc(got[2:], func(c byte) bool { return c != sentCancel }) {
		t.Errorf("the host sent %#x", got)
	}
}

func TestSilentKeyIgnoresInit(t *testing.T) {
	clock := usbhidtest.NewClock()
	sim := usbhidtest.NewKey(clock, usbhidtest.Spec{Silent: true})
	o := ctaphid.Options{Allow: both, Clock: clock}
	k, err := ctaphid.Open(newCtx(t), sim.Device(), o)
	if err != nil {
		t.Fatal(err)
	}
	ctx := newCtx(t)
	whenWaiting(sim, func() { ctx.end(context.Canceled) })
	if _, err := k.Do(ctx, ctaphid.CommandSelection, nil, nil); !errors.Is(err, ctaphid.ErrStillWaiting) {
		t.Fatal(err)
	}
	// The same key for a program that starts now.
	sim.OnFrame(nil)
	if err := k.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ctaphid.Open(newCtx(t), sim.Device(), o); !errors.Is(err, ctaphid.ErrNoAnswer) {
		t.Error(err)
	}
}

func TestBusyForAnotherProgram(t *testing.T) {
	k, sim := open(t, usbhidtest.Spec{})
	sim.Occupy(true)
	if _, err := k.Do(newCtx(t), ctaphid.CommandSelection, nil, nil); !errors.Is(err, ctaphid.ErrBusyElsewhere) {
		t.Fatal(err)
	}
	if _, err := k.Serial(newCtx(t)); !errors.Is(err, ctaphid.ErrBusyElsewhere) {
		t.Fatal(err)
	}
	// Nothing is cancelled: the request was refused, and CANCEL is not for another channel.
	if slices.Contains(cmds(sim), sentCancel) {
		t.Errorf("the host sent %#x", cmds(sim))
	}
	sim.Occupy(false)
	if _, err := k.Do(newCtx(t), ctaphid.CommandInfo, nil, nil); err != nil {
		t.Error(err)
	}
}

// The key is pulled at each frame of a whole run in turn: the result is a success that was read, or ErrGone.
func TestUnpluggedAtEveryFrame(t *testing.T) {
	for n := 1; n <= 10; n++ {
		clock := usbhidtest.NewClock()
		sim := usbhidtest.NewKey(clock, usbhidtest.Spec{TouchAfter: 3})
		sim.UnplugAt(n)
		k, err := ctaphid.Open(newCtx(t), sim.Device(), ctaphid.Options{Allow: both, Clock: clock})
		if err != nil {
			if !errors.Is(err, ctaphid.ErrGone) {
				t.Errorf("frame %d: open: %v", n, err)
			}
			continue
		}
		_, err = k.Do(newCtx(t), ctaphid.CommandSelection, nil, nil)
		// INIT, its answer, the request, three keepalives and the answer are seven frames.
		switch {
		case n <= 7 && !errors.Is(err, ctaphid.ErrGone):
			t.Errorf("frame %d: %v", n, err)
		case n > 7 && err != nil:
			t.Errorf("frame %d: %v", n, err)
		}
		if err := k.Close(); err != nil {
			t.Errorf("frame %d: close: %v", n, err)
		}
	}
}

func TestUnpluggedWhileCancelling(t *testing.T) {
	k, sim := open(t, usbhidtest.Spec{CrossTouch: true})
	ctx := newCtx(t)
	whenWaiting(sim, func() {
		sim.Unplug()
		ctx.end(context.Canceled)
	})
	if _, err := k.Do(ctx, ctaphid.CommandSelection, nil, nil); !errors.Is(err, ctaphid.ErrGone) {
		t.Fatal(err)
	}
	if _, err := k.Do(newCtx(t), ctaphid.CommandInfo, nil, nil); !errors.Is(err, ctaphid.ErrGone) {
		t.Error("a later call:", err)
	}
}

func TestFramesOfOtherChannels(t *testing.T) {
	k, sim := open(t, usbhidtest.Spec{Foreign: true, Info: bytes.Repeat([]byte{7}, 150)})
	var got []ctaphid.Status
	if _, err := k.Do(newCtx(t), ctaphid.CommandSelection, nil, func(s ctaphid.Status) {
		got = append(got, s)
		sim.Touch()
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Errorf("statuses %v", got)
	}
	if b, err := k.Do(newCtx(t), ctaphid.CommandInfo, nil, nil); err != nil || len(b) != 150 {
		t.Error(len(b), err)
	}
}

// A context that ends between the frames of an answer does not lose it: the rest is read, and the success stays.
func TestGivenUpInTheMiddleOfAnAnswer(t *testing.T) {
	info := bytes.Repeat([]byte{7}, 300)
	k, sim := open(t, usbhidtest.Spec{Info: info})
	ctx := newCtx(t)
	var reads atomic.Int32
	sim.OnFrame(func(int) {
		if reads.Add(1) == 3 { // the request and two frames of the answer have moved
			ctx.end(context.Canceled)
		}
	})
	got, err := k.Do(ctx, ctaphid.CommandInfo, nil, nil)
	if err != nil || !bytes.Equal(got, info) {
		t.Fatal(len(got), err)
	}
	wantSent(t, sim, sentInit, sentCBOR, sentCancel)
}

func TestBrokenFrames(t *testing.T) {
	long := bytes.Repeat([]byte{7}, 150)
	for name, spec := range map[string]usbhidtest.Spec{
		"wrong order": {WrongOrder: true, Info: long},
		"too long":    {TooLong: true},
		"short frame": {ShortFrame: true},
	} {
		t.Run(name, func(t *testing.T) {
			k, sim := open(t, spec)
			_, err := k.Do(newCtx(t), ctaphid.CommandInfo, nil, nil)
			// The key sends no further final answer, so nothing says it is free.
			if !errors.Is(err, ctaphid.ErrProtocol) || !errors.Is(err, ctaphid.ErrStillWaiting) {
				t.Error(err)
			}
			wantSent(t, sim, sentInit, sentCBOR, sentCancel)
			if _, err := k.Do(newCtx(t), ctaphid.CommandInfo, nil, nil); err == nil {
				t.Error("a later call succeeded")
			}
		})
	}
}

func TestOneOwnerOfADevice(t *testing.T) {
	k, sim := open(t, usbhidtest.Spec{})
	d := sim.Device()
	if _, err := ctaphid.Open(newCtx(t), d, ctaphid.Options{}); !errors.Is(err, usbhid.ErrInUse) {
		t.Error(err)
	}
	if err := d.Close(); !errors.Is(err, usbhid.ErrInUse) {
		t.Error("Close of a held device:", err)
	}
	if err := k.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ctaphid.Open(newCtx(t), d, ctaphid.Options{}); !errors.Is(err, ctaphid.ErrClosed) {
		t.Error(err)
	}
}

func TestOpenEnds(t *testing.T) {
	clock := usbhidtest.NewClock()
	sim := usbhidtest.NewKey(clock, usbhidtest.Spec{})
	done := newCtx(t)
	done.end(context.Canceled)
	if _, err := ctaphid.Open(done, sim.Device(), ctaphid.Options{Clock: clock}); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	// The device stays the caller's.
	if err := sim.Device().Close(); err != nil {
		t.Error(err)
	}
	if _, err := ctaphid.Open(newCtx(t), nil, ctaphid.Options{}); !errors.Is(err, ctaphid.ErrClosed) {
		t.Error(err)
	}
}

func TestErrorsHoldNoSerial(t *testing.T) {
	k, _ := open(t, usbhidtest.Spec{Serial: 12345678, DeviceInfo: []byte{7, 2, 4, 0, 0xBC, 0x61, 0x4E, 9}})
	_, err := k.Serial(newCtx(t))
	if !errors.Is(err, ctaphid.ErrNoSerial) {
		t.Fatal(err)
	}
	for _, s := range []string{"12345678", "bc614e", "BC614E", "188 97 78"} {
		if strings.Contains(err.Error(), s) {
			t.Error(err)
		}
	}
}
