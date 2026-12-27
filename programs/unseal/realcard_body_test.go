package unseal

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"

	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/yubikey"
	"atoom.id/key/yubikey/yubikeytest"
	"atoom.id/sealedfile"
)

// noTouch are the options of a key in slot 92 that nobody has to touch: a test board has no person beside it. The program itself takes only a key with a touch.
func noTouch(serial uint32) (yubikey.Options, cardPlace) {
	place := cardPlace{serial: serial, slot: 0x92}
	o := cardOptions(place)
	o.Purposes[0].PINPolicy, o.Purposes[0].TouchPolicy = "once", "never"
	o.AllowFactoryDefaults = true
	return o, place
}

// opensWithACard makes a pair with the P-384 key of the card, seals files for it, opens them with the program, and says how long one takes.
func opensWithACard(t *testing.T, s *yubikey.Service, place cardPlace, files int) {
	t.Helper()
	if _, err := s.Ensure(ctx, connect.NewRequest(&keyv1alpha1.EnsureRequest{Purpose: cardPurpose, Algorithm: "ECDH-P384"})); err != nil {
		t.Fatalf("the key: %v", err)
	}
	p := &person{secret: "123456"} // the factory PIN
	seed := newOwn(t).seed
	half, err := halfOf(ctx, s, place, p)
	if err != nil {
		t.Fatal(err)
	}
	h, err := withCard(seed, half)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	in := filepath.Join(dir, "in")
	for n := range files {
		put(t, in, fmt.Sprintf("%02d.age", n), seal(t, fmt.Sprint("id ", n), "content", sealedfile.ToPair(h.private.Public())))
	}
	e := Env{UI: p, card: simulated(s, p)}
	run(e, "open", "--identity", put(t, dir, "identity", []byte(h.line())), "--to", filepath.Join(dir, "out"), in).want(t, 0, fmt.Sprint(files, " opened, 0 FAILED"))
	if len(p.asked) != 1 {
		t.Errorf("the PIN was asked for %d times", len(p.asked))
	}
	if b, err := os.ReadFile(filepath.Join(dir, "out", "00")); err != nil || string(b) != "content" { //nolint:gosec // the file of this test
		t.Errorf("%q, %v", b, err)
	}

	// How long one file takes: the card, and the same with both halves in software.
	soft := newOwn(t)
	for name, id := range map[string]sealedfile.Identity{"the P-384 half on the card": sealedfile.WithPair(h.private), "both halves in software": sealedfile.WithPair(soft.pair)} {
		public := h.private.Public()
		if name == "both halves in software" {
			public = soft.pair.Public()
		}
		file := seal(t, "id", "content", sealedfile.ToPair(public))
		took := make([]time.Duration, 0, files)
		for range files {
			from := time.Now()
			if _, err := sealedfile.Open(ctx, bytes.NewReader(file), int64(len(file)), "id", []sealedfile.Identity{id}); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			took = append(took, time.Since(from))
		}
		slices.Sort(took)
		t.Logf("%s/%s, %d openings, %s: median %v, most %v", runtime.GOOS, runtime.GOARCH, files, name, took[files/2], took[files-1])
	}
}

// speed seals and opens one long content in memory, so that no disk counts.
func speed(t *testing.T, size int64) {
	t.Helper()
	k := hybrid(t)
	r, w := io.Pipe()
	from := time.Now()
	go func() {
		f, err := sealedfile.Create(context.Background(), w, sealedfile.Options{ID: "id", Recovery: []sealedfile.Recipient{sealedfile.ToAge(k.Recipient())}})
		if err == nil {
			_, err = io.CopyN(f, zeros{}, size)
		}
		if err == nil {
			err = f.Close()
		}
		_ = w.CloseWithError(err)
	}()
	s, err := sealedfile.OpenStream(ctx, r, "id", []sealedfile.Identity{sealedfile.WithAge(k)})
	if err != nil {
		t.Fatal(err)
	}
	n, err := io.Copy(io.Discard, s)
	if err != nil || n != size {
		t.Fatalf("%d octets, %v", n, err)
	}
	took := time.Since(from)
	t.Logf("%s/%s, sealed and opened at the same time: %d MiB in %v, %.0f MiB/s", runtime.GOOS, runtime.GOARCH, size>>20, took, float64(size>>20)/took.Seconds())
}

type zeros struct{}

func (zeros) Read(b []byte) (int, error) { clear(b); return len(b), nil }

// The steps of the test against a real card run over a simulated one in every CI.
func TestTheStepsOfTheRealCardRunOverASimulatedOne(t *testing.T) {
	o, place := noTouch(1234567)
	opensWithACard(t, yubikeytest.New(t, yubikeytest.Options{Service: &o}).Service(), place, 3)
	speed(t, 4<<20)
}
