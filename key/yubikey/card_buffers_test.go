package yubikey

import (
	"bytes"
	"context"
	"testing"
	"time"

	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/usbccid"
)

// The secrets of the calls in Go, as far as Go can show it: the caller's slices are never written, and the buffers that the driver gives
// to the USB transfer hold no secret once the call has returned. The locked pages are released, so nothing reads them afterwards
// (TestTheSecretsOfARequestAreClearedAndTheirMemoryIsGivenBack); the piv layer has its own test of its command buffers.

var (
	bufferPIN  = []byte("7391-pin")
	bufferNext = []byte("5503-new")
	bufferPUK  = []byte("12345678")
)

// secretCalls are the calls that send a secret to the card, each with the secrets that reach a command.
type secretCall struct {
	name    string
	secrets [][]byte
	call    func(ctx context.Context, c CardSetup, s [][]byte) error
	blocked bool // the PIN is blocked first
}

func secretCalls() []secretCall {
	return []secretCall{
		{name: "ChangePin", secrets: [][]byte{[]byte(factoryPIN), bufferNext}, call: func(ctx context.Context, c CardSetup, s [][]byte) error {
			return c.ChangePin(ctx, s[0], s[1], false)
		}},
		{name: "ChangePin refused", secrets: [][]byte{bufferPIN, bufferNext}, call: func(ctx context.Context, c CardSetup, s [][]byte) error {
			return c.ChangePin(ctx, s[0], s[1], false)
		}},
		{name: "ChangePuk", secrets: [][]byte{bufferPUK, bufferNext}, call: func(ctx context.Context, c CardSetup, s [][]byte) error {
			return c.ChangePuk(ctx, s[0], s[1], false)
		}},
		{name: "CheckPuk", secrets: [][]byte{bufferPUK}, call: func(ctx context.Context, c CardSetup, s [][]byte) error {
			return c.CheckPuk(ctx, s[0], false)
		}},
		{name: "UnblockPin", blocked: true, secrets: [][]byte{bufferPUK, bufferNext}, call: func(ctx context.Context, c CardSetup, s [][]byte) error {
			return c.UnblockPin(ctx, s[0], s[1], false)
		}},
		// The current key is never sent: it encrypts. The new one is.
		{name: "SetManagementKey", secrets: [][]byte{factoryManagementKey, hostKey}, call: func(ctx context.Context, c CardSetup, s [][]byte) error {
			return c.SetManagementKey(ctx, s[0], s[1])
		}},
	}
}

func TestNoSecretStaysInTheDriversBuffers(t *testing.T) {
	for _, v := range secretCalls() {
		// The ways a call ends: it returns, the transfer of the command fails, or it panics.
		for _, end := range []string{"returns", "fails", "panics"} {
			t.Run(v.name+", "+end, func(t *testing.T) {
				w := newWorld(t)
				s := &stepper{}
				w.addCard(pivtest.Options{}, attestAs{})
				r := w.runSteps(cardOptions(), s)
				c, ctx := goSetup(t, r.s), context.Background()
				if v.blocked {
					for range 3 {
						_ = c.ChangePin(ctx, []byte("wrong-0"), []byte("abcdefg"), true)
					}
				}
				secrets := make([][]byte, len(v.secrets))
				for i := range secrets {
					secrets[i] = bytes.Clone(v.secrets[i])
				}
				// The driver's buffers that held a secret, as they were given out.
				var held [][]byte
				s.seen = func(data []byte) error {
					for _, secret := range v.secrets {
						if bytes.Contains(data, secret) {
							held = append(held, data)
							switch end {
							case "fails":
								return usbccid.ErrGone
							case "panics":
								panic("a port that panics")
							}
						}
					}
					return nil
				}
				panicked := func() (p any) {
					defer func() { p = recover() }()
					_ = v.call(ctx, c, secrets)
					return nil
				}()
				s.seen = nil
				if (panicked != nil) != (end == "panics") {
					t.Fatalf("panicked: %v", panicked)
				}
				if len(held) == 0 {
					t.Fatal("no buffer with a secret was seen: the test looks at the wrong thing")
				}
				for _, b := range held {
					if !bytes.Equal(b, make([]byte, len(b))) {
						t.Error("a buffer of the driver still holds what was in it")
					}
				}
				for i := range secrets {
					if !bytes.Equal(secrets[i], v.secrets[i]) {
						t.Errorf("the caller's slice %d was written", i)
					}
				}
				// The card token and the queue are free again.
				done, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				_, _ = c.Describe(done)
				if _, err := c.Describe(done); err != nil {
					t.Errorf("the next call: %v", err)
				}
			})
		}
	}
}
