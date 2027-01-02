package ctaphid

import (
	"context"
	"slices"
	"sync"
)

// Selection is what SelectOne saw.
type Selection struct {
	// Touched holds the indexes of the keys that answered with a touch, in the order of the keys: none, one, or more.
	Touched []int
	// Errs holds for each key, by its index, why it did not answer with a touch; nil for a touched key. A key that was cancelled
	// after another one's touch has context.Canceled. A key with ErrStillWaiting does not take a touch of another away, but the
	// person should be told to unplug it.
	Errs []error
}

// SelectOne asks every key which one the person touches: one selection on each, all cancelled at the first touch, and it returns
// only when all have ended. Two keys touched at about the same time are two touches: the caller decides what that means, usually
// "no choice". ctx needs a deadline. Each Key must allow CommandSelection; one that does not has ErrNotAllowed.
func SelectOne(ctx context.Context, keys ...*Key) (Selection, error) {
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
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed any // what a Do panicked with
	)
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
			_, errs[i] = k.Do(ctx, CommandSelection, nil, nil)
			if errs[i] == nil {
				cancel()
			}
		}()
	}
	wg.Wait()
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
