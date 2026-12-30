package seal

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestALineLockIsWaitedForOnlyAsLongAsTheContextLasts(t *testing.T) {
	var locks lineLocks
	k := line{purpose: "p", scope: "s"}
	unlock, err := locks.lock(context.Background(), k)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	left := make(chan error, 1)
	go func() {
		u, err := locks.lock(ctx, k)
		if err == nil {
			u()
		}
		left <- err
	}()
	select {
	case err := <-left:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("the waiter left with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter did not leave when its context ended")
	}
	unlock()
	if n := len(locks.m); n != 0 {
		t.Fatalf("%d locks are kept after the last user left", n)
	}
}
