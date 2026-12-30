package socket

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"atoom.id/common/age/agetest"
	"atoom.id/socket/sockettest"
)

// A client's CA file and certificate are read again by the wall clock too: the monotonic one stands still in a frozen process.
func TestTheFilesOfAClientAreReadAgainAfterAFreeze(t *testing.T) {
	for name, step := range map[string]time.Duration{"frozen": 10 * time.Minute, "set back": -time.Hour} {
		t.Run(name, func(t *testing.T) {
			base := time.Now()
			now := base
			clock := func() time.Time { return now }
			one, two := sockettest.NewCA(t, "one"), sockettest.NewCA(t, "two")
			dir := t.TempDir()
			caFile, certFile, keyFile := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
			sockettest.WriteFile(t, caFile, one.PEM)
			one.Issue(t, sockettest.Leaf{Client: true}).Write(t, certFile, keyFile)

			roots := &caReloader{file: caFile, every: 30 * time.Second, now: clock}
			pair := &pairReloader{certFile: certFile, keyFile: keyFile, every: 30 * time.Second, now: clock}
			if err := roots.load(); err != nil {
				t.Fatal(err)
			}
			if err := pair.load(); err != nil {
				t.Fatal(err)
			}
			pool, cert := roots.pool(), pair.get()

			raw, err := os.ReadFile(two.File())
			if err != nil {
				t.Fatal(err)
			}
			sockettest.WriteFile(t, caFile, raw)
			two.Issue(t, sockettest.Leaf{Client: true}).Write(t, certFile, keyFile)
			if !roots.pool().Equal(pool) || pair.get() != cert {
				t.Fatal("read again before its time")
			}
			now = agetest.Step(base, step)
			if roots.pool().Equal(pool) {
				t.Error("the CA file was not read again")
			}
			if pair.get() == cert {
				t.Error("the certificate was not read again")
			}
		})
	}
}
