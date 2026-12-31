package seal_test

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal"
	"atoom.id/blocks/seal/conformance"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
)

// sealDirect calls the block itself, so that the call ends when the block ends it and not when a client gives up.
func (e *env) sealDirect(ctx context.Context) error {
	_, err := e.block.Seal(ctx, connect.NewRequest(&sealv1alpha1.SealRequest{
		Purpose: conformance.PurposeSeal, Scope: "s", Address: []string{"a"}, Plaintext: []byte("v"),
	}))
	return err
}

// A store that does not answer for the counter ends a Seal with no deadline of its own at Options.OpenTimeout, a second Seal of the key
// ends at its own deadline while the first still waits, and a Close waits no longer than the reservation.
func TestAReservationThatHangsEndsAtTheOpenTimeout(t *testing.T) {
	for _, c := range []struct {
		name string
		hang func(f *fakeItems) (hung <-chan struct{})
	}{
		{"the read of the counter", func(f *fakeItems) <-chan struct{} {
			f.lostGet = make(chan struct{})
			part := "count"
			f.loseGet.Store(&part)
			return f.lostGet
		}},
		{"the write of the counter", func(f *fakeItems) <-chan struct{} {
			f.lateWrite = make(chan struct{})
			part := "count"
			f.loseTransact.Store(&part)
			return nil
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := start(t, setup{openTimeout: time.Second})
			hung := c.hang(e.items)
			first := make(chan error, 1)
			began := time.Now()
			go func() { first <- e.sealDirect(context.Background()) }()
			if hung != nil {
				<-hung
			} else {
				time.Sleep(200 * time.Millisecond) // the key is made and the write of the counter is held
			}
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			err := e.sealDirect(ctx)
			wantRefusal(t, "the second seal", err, connect.CodeDeadlineExceeded, "", "")
			select {
			case err := <-first:
				t.Fatalf("the first seal ended before the second: %v", err)
			default:
			}
			select {
			case err := <-first:
				wantRefusal(t, "the first seal", err, connect.CodeUnavailable, seal.ReasonStore, "")
			case <-time.After(seal.DefaultOpenTimeout / 2):
				t.Fatal("the first seal is still waiting")
			}
			if took := time.Since(began); took < time.Second {
				t.Fatalf("the first seal ended after %s, before the bound", took)
			}
			if err := e.sealDirect(t.Context()); err != nil {
				t.Fatalf("a seal after the store answers again: %v", err)
			}
		})
	}
	t.Run("a close", func(t *testing.T) {
		e := start(t, setup{openTimeout: time.Second})
		e.items.lostGet = make(chan struct{})
		part := "count"
		e.items.loseGet.Store(&part)
		first := make(chan error, 1)
		go func() { first <- e.sealDirect(context.Background()) }()
		<-e.items.lostGet
		closed := make(chan struct{})
		go func() { e.block.Close(); close(closed) }()
		select {
		case <-closed:
		case <-time.After(seal.DefaultOpenTimeout / 2):
			t.Fatal("Close is still waiting")
		}
		wantRefusal(t, "the seal that was reserving", <-first, connect.CodeUnavailable, seal.ReasonStore, "")
	})
}

// The caller that reserves ends at its own deadline with its own error, when that is before the bound.
func TestTheReservingCallerGetsItsOwnDeadline(t *testing.T) {
	e := start(t, setup{openTimeout: 3 * time.Second})
	e.items.lostGet = make(chan struct{})
	part := "count"
	e.items.loseGet.Store(&part)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	began := time.Now()
	wantRefusal(t, "the reserving seal", e.sealDirect(ctx), connect.CodeDeadlineExceeded, "", "")
	if took := time.Since(began); took >= 3*time.Second {
		t.Fatalf("it ended after %s, at the bound and not at its deadline", took)
	}
}

// A reservation that the bound ends adds nothing to the instance's budget, though its write reaches the store later: the generation makes
// fewer seals than its limit, never more.
func TestAReservationWrittenLateMakesNoSeals(t *testing.T) {
	e := start(t, setup{openTimeout: time.Second, limit: 4, reserve: 2})
	e.items.lateWrite = make(chan struct{})
	part := "count"
	e.items.loseTransact.Store(&part)
	wantRefusal(t, "the lost reservation", e.sealDirect(t.Context()), connect.CodeUnavailable, seal.ReasonStore, "")
	<-e.items.lateWrite
	made := map[uint32]int{}
	for range 6 {
		_, g, err := e.sealAt(conformance.PurposeSeal, "s")
		if err != nil {
			t.Fatal(err)
		}
		made[g]++
	}
	// 2 of the first generation's 4 are counted and lost.
	if made[1] != 2 || made[2] != 4 {
		t.Fatalf("seals by generation: %v, want 2 of the first and 4 of the second", made)
	}
}
