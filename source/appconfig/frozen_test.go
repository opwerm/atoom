package appconfig_test

import (
	"sync"
	"testing"
	"time"

	"atoom.id/common/age/agetest"
	"atoom.id/source/appconfig"
	"atoom.id/source/appconfig/internal/appconfigfake"
)

// The interval is counted by the wall clock too: the monotonic one stands still in a frozen process. A wall clock that was set back
// makes a poll due, so the document is not used for longer.
func TestTheIntervalCountsWhileTheProcessIsFrozen(t *testing.T) {
	base := time.Now()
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
			now = agetest.Step(base, step)
			mu.Unlock()
			got, err := svc.Document(t.Context(), "site")
			if err != nil || string(got.Data) != "two" {
				t.Fatalf("%q %v, want a new poll", got.Data, err)
			}
		})
	}
}
