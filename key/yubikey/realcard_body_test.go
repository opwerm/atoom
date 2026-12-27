package yubikey

// What the tests against a real card do beyond the kit (realcard_test.go), without its build tag: here the same steps run over a
// simulated card, so that a run on hardware does not find a mistake of the test itself.

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/key/conformance"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/pivattest/pivtest"
)

// bothWays opens the locked board b with the PIN of a simulated board, signs with b's key of the purpose, and then opens another
// simulated board with the PIN that b holds. b has the factory PIN and is on the list of peers; it ends locked, with no try used.
func bothWays(t *testing.T, b *board, name string, peers *peerList) {
	t.Helper()
	from, to := newBoard(t, nodeOne, peers, pivtest.Options{}), newBoard(t, nodeTwo, peers, pivtest.Options{})
	if err := from.doUnlock(pivtest.DefaultPIN, holdSession); err != nil {
		t.Fatal(err)
	}
	tries := b.status(t).GetPinRetries()
	wantRefusal(t, "a signature of the locked board", b.sign(name, ES384), connect.CodeFailedPrecondition, reasonLocked)

	if err := b.finish(exchange(t, from, b)); err != nil {
		t.Fatalf("the board is not opened: %v", err)
	}
	if err := b.sign(name, ES384); err != nil {
		t.Fatalf("a signature with the released PIN: %v", err)
	}
	if err := to.finish(exchange(t, b, to)); err != nil {
		t.Fatalf("the board does not open another one: %v", err)
	}
	if err := to.sign("sig", ES384); err != nil {
		t.Fatal(err)
	}

	if err := b.s.Unlocker().Lock(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := b.status(t); !st.GetLocked() || st.GetPinRetries() != tries {
		t.Fatalf("at the end: locked %v, %d tries, %d before", st.GetLocked(), st.GetPinRetries(), tries)
	}
}

// measure logs how long the operations of the kit's keys take: n of each, one after another, then four callers at once with each of them
// each signatures. It calls the driver itself, and checks every result in software, outside the measured time.
func measure(t *testing.T, r running, n, each int) {
	t.Helper()
	ctx := context.Background()
	if err := r.doUnlock(factoryPIN, holdSession); err != nil {
		t.Fatal(err)
	}
	public := func(name, alg string) *ecdsa.PublicKey {
		pub, err := x509.ParsePKIXPublicKey(r.ensure(t, name, alg).GetSpkiDer())
		if err != nil {
			t.Fatal(err)
		}
		return pub.(*ecdsa.PublicKey)
	}
	// sign makes one signature of a digest that no other call has, and gives the time in the driver.
	sign := func(name, alg string, pub *ecdsa.PublicKey, i int) (time.Duration, error) {
		msg := []byte(strconv.Itoa(i))
		digest := sha512.New384()
		if alg == ES256 {
			digest = sha256.New()
		}
		digest.Write(msg)
		d := digest.Sum(nil)
		start := time.Now()
		res, err := r.s.Sign(ctx, connect.NewRequest(&keyv1alpha1.SignRequest{Purpose: name, Algorithm: alg, Digest: d}))
		took := time.Since(start)
		if err != nil {
			return 0, err
		}
		if !ecdsa.VerifyASN1(pub, d, res.Msg.GetSignatureDer()) {
			t.Errorf("%s: a signature does not verify", alg)
		}
		return took, nil
	}

	es256, es384 := public(conformance.PurposeES256, ES256), public(conformance.PurposeES384, ES384)
	for _, c := range []struct {
		name, alg string
		pub       *ecdsa.PublicKey
	}{{conformance.PurposeES256, ES256, es256}, {conformance.PurposeES384, ES384, es384}} {
		var all []time.Duration
		for i := range n {
			took, err := sign(c.name, c.alg, c.pub, i)
			if err != nil {
				t.Fatalf("%s: signature %d: %v", c.alg, i+1, err)
			}
			all = append(all, took)
		}
		report(t, "sign "+c.alg, all)
	}

	card, err := public(conformance.PurposeAgree, ECDHP384).ECDH()
	if err != nil {
		t.Fatal(err)
	}
	var all []time.Duration
	for i := range n {
		own, err := ecdh.P384().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		want, err := own.ECDH(card)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		res, err := r.s.Ecdh(ctx, connect.NewRequest(&keyv1alpha1.EcdhRequest{Purpose: conformance.PurposeAgree, PeerPublic: own.PublicKey().Bytes()}))
		took := time.Since(start)
		if err != nil {
			t.Fatalf("agreement %d: %v", i+1, err)
		}
		if !bytes.Equal(want, res.Msg.GetSharedSecret()) {
			t.Error("ECDH-P384: the shared secret is not the one of software")
		}
		all = append(all, took)
	}
	report(t, "agree ECDH-P384", all)

	const callers = 4
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		wait []time.Duration
	)
	start := time.Now()
	for caller := range callers {
		wg.Go(func() {
			for i := range each {
				took, err := sign(conformance.PurposeES384, ES384, es384, caller*each+i)
				if err != nil {
					t.Errorf("caller %d, signature %d: %v", caller+1, i+1, err)
					return
				}
				mu.Lock()
				wait = append(wait, took)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	total := time.Since(start)
	if t.Failed() {
		return
	}
	report(t, "sign ES384, 4 callers at once, each call", wait)
	t.Logf("MEASURED: 4 callers at once: %d signatures in %s, %.1f a second together", len(wait), total.Round(time.Millisecond), float64(len(wait))/total.Seconds())
}

// report logs the median, the values that 95 and 99 of 100 operations stay at or below, and the slowest.
func report(t *testing.T, what string, all []time.Duration) {
	t.Helper()
	slices.Sort(all)
	at := func(percent int) float64 { // the nearest rank
		return float64(all[(len(all)*percent+99)/100-1].Microseconds()) / 1000
	}
	t.Logf("MEASURED: %s: %d operations, p50 %.1f ms, p95 %.1f ms, p99 %.1f ms, slowest %.1f ms", what, len(all), at(50), at(95), at(99), at(100))
}

func TestTheReleaseStepsOfTheRealCardRunOverASimulatedOne(t *testing.T) {
	peers := &peerList{keys: map[string]*ecdsa.PublicKey{}}
	b := newBoard(t, "node-real", peers, pivtest.Options{})
	bothWays(t, b, "sig", peers)
}

func TestTheMeasurementRunsOverASimulatedCard(t *testing.T) {
	w := newWorld(t)
	w.addCard(pivtest.Options{}, attestAs{})
	measure(t, w.run(Options{Purposes: kitDeclaration(), AllowFactoryDefaults: true}), 3, 2)
}
