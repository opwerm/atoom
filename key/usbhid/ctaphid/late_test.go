package ctaphid_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"atoom.id/key/usbhid/ctaphid"
	"atoom.id/key/usbhid/usbhidtest"
)

// A key that goes silent and then obeys CANCEL is free, and the error says so.
func TestSilentKeyThatObeysCancelIsFree(t *testing.T) {
	k, sim := open(t, usbhidtest.Spec{Mute: true})
	_, err := k.Do(newCtx(t), ctaphid.CommandSelection, nil, nil)
	if !errors.Is(err, ctaphid.ErrSilent) || errors.Is(err, ctaphid.ErrAnswerLost) || errors.Is(err, ctaphid.ErrStillWaiting) {
		t.Fatal(err)
	}
	wantSent(t, sim, sentInit, sentCBOR, sentCancel)
	if sim.Waiting() {
		t.Error("the key still waits")
	}
	if _, err := k.Do(newCtx(t), ctaphid.CommandInfo, nil, nil); err != nil {
		t.Error("a later call:", err)
	}
}

// A key that sends keepalives far more often than it should gets CANCEL at most every 100 ms.
func TestCancelIsNotRepeatedAtEveryKeepalive(t *testing.T) {
	k, sim := open(t, usbhidtest.Spec{KeepAlive: time.Millisecond, DropCancels: 1 << 20})
	ctx := newCtx(t)
	whenWaiting(sim, func() { ctx.end(context.Canceled) })
	if _, err := k.Do(ctx, ctaphid.CommandSelection, nil, nil); !errors.Is(err, ctaphid.ErrStillWaiting) {
		t.Fatal(err)
	}
	// The first at once, then one every 100 ms of the second of reading.
	if n := len(cmds(sim)) - 2; n < 2 || n > 11 {
		t.Errorf("%d CANCELs went out", n)
	}
}

// A function that is slow is not told afterwards that a key waits which was cancelled in the meantime.
func TestSelectOneNoWaitsForACancelledKey(t *testing.T) {
	keys, sims := three(t, [3]usbhidtest.Spec{})
	ctx := newCtx(t)
	var calls, late atomic.Int32
	var once sync.Once
	onKey := func(_ int, err error) {
		if calls.Add(1) > 1 {
			if err == nil {
				late.Add(1)
			}
			return
		}
		once.Do(func() {
			until(func() bool { return sims[0].Waiting() && sims[1].Waiting() && sims[2].Waiting() })
			time.Sleep(50 * time.Millisecond) // the others are told now and wait for this call to return
			ctx.end(context.DeadlineExceeded)
			until(func() bool { return !sims[0].Waiting() && !sims[1].Waiting() && !sims[2].Waiting() })
		})
	}
	if _, err := ctaphid.SelectOne(ctx, onKey, keys...); err != nil {
		t.Fatal(err)
	}
	if n := late.Load(); n != 0 {
		t.Errorf("%d times a key that was cancelled was said to wait", n)
	}
}
