package appconfig_test

import (
	"sync"
	"testing"
	"time"
	"unsafe"

	"atoom.id/source/appconfig"
	"atoom.id/source/appconfig/internal/appconfigfake"
)

// shifted is t with its wall clock moved by d and its monotonic reading as it was: what a process sees after it was frozen for d, or
// after its wall clock was set. The first word of a time.Time with a monotonic reading holds the wall seconds above 30 bits.
func shifted(t time.Time, d time.Duration) time.Time {
	*(*uint64)(unsafe.Pointer(&t)) += uint64(int64(d/time.Second) << 30) //nolint:gosec // a test of clocks
	return t
}

// The interval is counted by the wall clock too: the monotonic one stands still in a frozen process. A wall clock that was set back
// makes a poll due, so the document is not used for longer.
func TestTheIntervalCountsWhileTheProcessIsFrozen(t *testing.T) {
	base := time.Now()
	if s := shifted(base, time.Hour); s.Sub(base) != 0 || s.Round(0).Sub(base.Round(0)) != time.Hour {
		t.Fatalf("the test's clock does not stand still: %v %v", s.Sub(base), s.Round(0).Sub(base.Round(0)))
	}
	for name, step := range map[string]time.Duration{"frozen for ten minutes": 10 * time.Minute, "set back an hour": -time.Hour} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			now := base
			fake := appconfigfake.New()
			api, stop := fake.Serve()
			t.Cleanup(stop)
			svc, err := appconfig.New(appconfig.Options{
				AppConfig: api, Application: app, Environment: env, PollInterval: 30 * time.Second,
				Now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now },
			})
			if err != nil {
				t.Fatal(err)
			}
			fake.Deploy(app, env, "site", []byte("one"))
			if _, err := svc.Document(t.Context(), "site"); err != nil {
				t.Fatal(err)
			}
			fake.Deploy(app, env, "site", []byte("two"))
			mu.Lock()
			now = shifted(base, step)
			mu.Unlock()
			got, err := svc.Document(t.Context(), "site")
			if err != nil || string(got.Data) != "two" {
				t.Fatalf("%q %v, want a new poll", got.Data, err)
			}
		})
	}
}
