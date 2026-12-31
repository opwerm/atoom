package main

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

// Nothing is sent unless it was asked for, which is a promise about money; and a renewal is waited for at a stop.
func TestServeBeside(t *testing.T) {
	failed := errors.New("no socket")
	for name, ahead := range map[string]bool{"not asked": false, "asked": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var started, returned bool
				var err error
				release := make(chan struct{})
				stop := make(chan struct{})
				done := make(chan struct{})
				go func() {
					defer close(done)
					err = serveBeside(context.Background(), ahead, func(ctx context.Context) {
						started = true
						<-ctx.Done()
						<-release // what a renewal does before it returns
					}, func(context.Context) error {
						<-stop
						return failed
					})
					returned = true
				}()
				synctest.Wait()
				if started != ahead {
					t.Errorf("a renewal was started: %v", started)
				}
				close(stop) // the server ends by itself, with an error
				synctest.Wait()
				if returned == ahead {
					t.Errorf("returned %v while the renewal was at work", returned)
				}
				close(release)
				<-done
				if !errors.Is(err, failed) {
					t.Errorf("%v", err)
				}
			})
		})
	}
}
