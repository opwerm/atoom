package ctaphid_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"atoom.id/key/usbhid/ctaphid"
	"atoom.id/key/usbhid/usbhidtest"
)

func three(t *testing.T, specs [3]usbhidtest.Spec) (keys []*ctaphid.Key, sims []*usbhidtest.Key) {
	t.Helper()
	for _, s := range specs {
		k, sim := open(t, s)
		keys, sims = append(keys, k), append(sims, sim)
	}
	return keys, sims
}

// touchWhenAllWait touches the first key once the other two wait too.
func touchWhenAllWait(sims []*usbhidtest.Key) {
	sims[0].OnFrame(func(int) {
		if sims[1].Waiting() && sims[2].Waiting() {
			sims[0].Touch()
		}
	})
}

func TestSelectOneTouch(t *testing.T) {
	keys, sims := three(t, [3]usbhidtest.Spec{})
	touchWhenAllWait(sims)
	s, err := ctaphid.SelectOne(newCtx(t), nil, keys...)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.Touched, []int{0}) || s.Errs[0] != nil {
		t.Fatalf("%v %v", s.Touched, s.Errs)
	}
	for i := 1; i < 3; i++ {
		if !errors.Is(s.Errs[i], context.Canceled) {
			t.Errorf("key %d: %v", i, s.Errs[i])
		}
		wantSent(t, sims[i], sentInit, sentCBOR, sentCBOR, sentCancel)
		if sims[i].Waiting() {
			t.Errorf("key %d still waits", i)
		}
	}
}

func TestSelectOneTwoTouchesAreTwo(t *testing.T) {
	keys, sims := three(t, [3]usbhidtest.Spec{{}, {CrossTouch: true}, {}})
	touchWhenAllWait(sims)
	s, err := ctaphid.SelectOne(newCtx(t), nil, keys...)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.Touched, []int{0, 1}) {
		t.Fatalf("%v %v", s.Touched, s.Errs)
	}
}

func TestSelectOneSilentKeyKeepsTheTouch(t *testing.T) {
	keys, sims := three(t, [3]usbhidtest.Spec{{}, {Silent: true}, {}})
	touchWhenAllWait(sims)
	var o told
	s, err := ctaphid.SelectOne(newCtx(t), o.tell, keys...)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.Touched, []int{0}) || !errors.Is(s.Errs[1], ctaphid.ErrStillWaiting) {
		t.Fatalf("%v %v", s.Touched, s.Errs)
	}
	// The key that did not answer is told, the one that was cancelled cleanly is not told as failed.
	if got := o.m[1]; len(got) == 0 || !errors.Is(got[len(got)-1], ctaphid.ErrStillWaiting) {
		t.Errorf("told %v", o.m)
	}
	for _, e := range o.m[2] {
		if e != nil {
			t.Errorf("told %v", o.m)
		}
	}
}

func TestSelectOneNoTouch(t *testing.T) {
	keys, sims := three(t, [3]usbhidtest.Spec{})
	ctx := newCtx(t)
	sims[0].OnFrame(func(int) {
		if sims[0].Waiting() && sims[1].Waiting() && sims[2].Waiting() {
			ctx.end(context.DeadlineExceeded)
		}
	})
	s, err := ctaphid.SelectOne(ctx, nil, keys...)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Touched) != 0 {
		t.Fatalf("%v %v", s.Touched, s.Errs)
	}
	for i := range keys {
		if !errors.Is(s.Errs[i], context.DeadlineExceeded) {
			t.Errorf("key %d: %v", i, s.Errs[i])
		}
	}
}

func TestSelectOnePanicBelowCancelsTheOthers(t *testing.T) {
	keys, sims := three(t, [3]usbhidtest.Spec{})
	whenWaiting(sims[0], func() { panic("below") })
	func() {
		defer func() {
			if p := recover(); p != "below" {
				t.Errorf("recovered %v", p)
			}
		}()
		_, _ = ctaphid.SelectOne(newCtx(t), nil, keys...)
	}()
	for i, sim := range sims {
		if sim.Waiting() {
			t.Errorf("key %d still waits", i)
		}
	}
}

func TestSelectOneArguments(t *testing.T) {
	k, sim := open(t, usbhidtest.Spec{})
	for name, keys := range map[string][]*ctaphid.Key{"none": nil, "nil": {k, nil}, "twice": {k, k}} {
		if _, err := ctaphid.SelectOne(newCtx(t), nil, keys...); !errors.Is(err, ctaphid.ErrNoKeys) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := ctaphid.SelectOne(context.Background(), nil, k); !errors.Is(err, ctaphid.ErrNoDeadline) {
		t.Error(err)
	}
	wantSent(t, sim, sentInit)
}
