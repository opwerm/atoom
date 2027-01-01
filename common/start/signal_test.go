//go:build unix

package start_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"
	"time"

	"atoom.id/common/start"
)

const signalChild = "START_TEST_SIGNAL_CHILD"

// TestSignalChild is the program of TestSecondSignal: it does nothing in a run of the tests. Its drain lasts until its input ends.
func TestSignalChild(t *testing.T) {
	how := os.Getenv(signalChild)
	if how == "" {
		t.Skip("the child of TestSecondSignal")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if how == "restore" {
		context.AfterFunc(ctx, stop) // a second signal ends the program
	}
	drained := make(chan struct{})
	err := start.Run(ctx, time.Minute, start.Unit{
		Name: "unit",
		Serve: func() error {
			fmt.Println("serving")
			<-drained
			return nil
		},
		Stop: func(context.Context) error {
			defer close(drained)
			fmt.Println("draining")
			_, err := io.Copy(io.Discard, os.Stdin)
			return err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSecondSignal(t *testing.T) {
	for _, how := range []string{"restore", "keep"} {
		t.Run(how, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSignalChild$") //nolint:gosec // this test binary
			child.Env = append(os.Environ(), signalChild+"="+how)
			input, err := child.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			output, err := child.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			lines := bufio.NewScanner(output)
			await := func(line string) {
				for lines.Scan() {
					if lines.Text() == line {
						return
					}
				}
				t.Fatalf("the child ended before %q", line)
			}
			send := func() { _ = child.Process.Signal(syscall.SIGTERM) } // it may have ended
			await("serving")
			send()
			await("draining")

			ended := make(chan error, 1)
			go func() {
				_, _ = io.Copy(io.Discard, output)
				ended <- child.Wait()
			}()
			if how == "keep" {
				for range 20 {
					send()
					time.Sleep(10 * time.Millisecond)
				}
				if err := input.Close(); err != nil { // the end of the drain
					t.Fatal(err)
				}
				if err := <-ended; err != nil {
					t.Fatalf("the signals during the drain were not ignored: %v", err)
				}
				return
			}
			// The signals are given back a moment after the context ends: send until the child is gone. Its input stays open, so
			// that only a signal ends it before the time of this test is over.
			for {
				send()
				select {
				case err := <-ended:
					var exit *exec.ExitError
					if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGTERM {
						t.Fatalf("the second signal did not end the child: %v", err)
					}
					return
				case <-time.After(25 * time.Millisecond):
				}
			}
		})
	}
}
