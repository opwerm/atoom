package openbao_test

import (
	"sync"
	"testing"
	"time"
	"unsafe"

	"connectrpc.com/connect"

	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/openbao"
)

// shifted is t with its wall clock moved by d and its monotonic reading as it was: what a process sees after it was frozen for d, or
// after its wall clock was set. The first word of a time.Time with a monotonic reading holds the wall seconds above 30 bits.
func shifted(t time.Time, d time.Duration) time.Time {
	*(*uint64)(unsafe.Pointer(&t)) += uint64(int64(d/time.Second) << 30) //nolint:gosec // a test of clocks
	return t
}

// The life of a login's token is counted by the wall clock too: the monotonic one stands still in a frozen process. A wall clock that
// was set back ends the token, so it is not used for longer.
func TestALoginEndsWhileTheProcessIsFrozen(t *testing.T) {
	base := time.Now()
	if s := shifted(base, time.Hour); s.Sub(base) != 0 || s.Round(0).Sub(base.Round(0)) != time.Hour {
		t.Fatalf("the test's clock does not stand still: %v %v", s.Sub(base), s.Round(0).Sub(base.Round(0)))
	}
	for name, step := range map[string]time.Duration{"frozen for ten minutes": 10 * time.Minute, "set back an hour": -time.Hour} {
		t.Run(name, func(t *testing.T) {
			f, url := newFake(t)
			f.lease = 600 // used for 400 s
			f.add(t, "atoom-root", "aes256-gcm96")
			o := options(t, url, root)
			o.TokenFile, o.JWTFile, o.Role = "", writeFile(t, "a.jwt.value"), "atoom"
			svc, err := openbao.New(o)
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			now := base
			svc.SetNow(func() time.Time { mu.Lock(); defer mu.Unlock(); return now })
			encrypt := func() {
				t.Helper()
				if _, err := svc.Encrypt(t.Context(), connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: "root", Context: ec, Plaintext: []byte("x")})); err != nil {
					t.Fatal(err)
				}
			}
			encrypt()
			encrypt()
			if f.logins != 1 {
				t.Fatalf("%d logins before the step, want 1", f.logins)
			}
			mu.Lock()
			now = shifted(base, step)
			mu.Unlock()
			encrypt()
			if f.logins != 2 {
				t.Errorf("%d logins, want 2", f.logins)
			}
		})
	}
}
