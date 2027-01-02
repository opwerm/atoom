package ctaphid

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
)

// Selection is what SelectOne saw.
type Selection struct {
	// Touched holds the indexes of the keys that answered with a touch, in the order of the keys: none, one, or more.
	Touched []int
	// Errs holds for each key, by its index, why it did not answer with a touch; nil for a touched key. A key that was cancelled
	// after another one's touch has context.Canceled. A key with ErrStillWaiting or ErrAnswerLost does not take a touch of
	// another away, but the person should be told to unplug it.
	Errs []error
}

// SelectOne asks every key which one the person touches: one selection on each, all cancelled at the first touch, and it returns
// only when all have ended. Two keys touched at about the same time are two touches: the caller decides what that means, usually
// "no choice". ctx needs a deadline. Each Key must allow CommandSelection; one that does not has ErrNotAllowed.
//
// Before the selection SelectOne asks each key what it is (getInfo, by itself: it needs no entry in Allow). A key that lists
// neither FIDO_2_1 nor FIDO_2_3 gets no selection and has ErrNoBlink: it would not blink.
//
// onKey, which may be nil, tells while the call runs which keys the person can touch: onKey(i, nil) means that the key at index
// i waits for a touch, onKey(i, err) that it failed with err and does not wait (with ErrStillWaiting or ErrAnswerLost: that
// nobody knows). A key that is cancelled after another one's touch is not told, and a key that was cancelled or has ended is not
// told as waiting. The calls come one at a time, from other goroutines. A call that was already being handed over when ctx ended
// may still run, once, after SelectOne returned; no other starts then. onKey should return at once: SelectOne can wait for it.
func SelectOne(ctx context.Context, onKey func(i int, err error), keys ...*Key) (Selection, error) {
	if len(keys) == 0 || slices.Contains(keys, nil) {
		return Selection{}, ErrNoKeys
	}
	for i, k := range keys {
		if slices.Contains(keys[i+1:], k) {
			return Selection{}, ErrNoKeys
		}
	}
	if _, ok := ctx.Deadline(); !ok {
		return Selection{}, ErrNoDeadline
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	errs := make([]error, len(keys))
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		failed  any // what a call panicked with
		say     sync.Mutex
		over    atomic.Bool
		touched atomic.Bool
	)
	ended := make([]atomic.Bool, len(keys))
	tell := func(i int, err error) {
		if onKey == nil {
			return
		}
		say.Lock()
		defer say.Unlock()
		// The call before this one may have taken long: a key that was cancelled or has ended meanwhile does not wait.
		if over.Load() || err == nil && (ctx.Err() != nil || ended[i].Load()) {
			return
		}
		onKey(i, err)
	}
	for i, k := range keys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				// The other keys are cancelled and waited for before the panic goes on.
				if p := recover(); p != nil {
					mu.Lock()
					failed = p
					mu.Unlock()
					cancel()
				}
			}()
			said := false
			err := k.blink(ctx, func(s Status) {
				if s == TouchNeeded && !said {
					said = true
					tell(i, nil)
				}
			})
			errs[i] = err
			ended[i].Store(true)
			switch {
			case err == nil:
				touched.Store(true)
				cancel()
			case touched.Load() && errors.Is(err, context.Canceled) && !errors.Is(err, ErrStillWaiting):
			default:
				tell(i, err)
			}
		}()
	}
	wg.Wait()
	over.Store(true)
	if failed != nil {
		panic(failed)
	}
	s := Selection{Errs: errs}
	for i, err := range errs {
		if err == nil {
			s.Touched = append(s.Touched, i)
		}
	}
	return s, nil
}

// blink is the selection of one key of SelectOne: only a key that lists a version with this command gets it.
func (k *Key) blink(ctx context.Context, onWait func(Status)) error {
	if !slices.Contains(k.allow, CommandSelection) {
		return ErrNotAllowed
	}
	info, err := k.do(ctx, CommandInfo, nil)
	if err != nil {
		return err
	}
	if !listsSelection(info) {
		return ErrNoBlink
	}
	_, err = k.do(ctx, CommandSelection, onWait)
	return err
}
