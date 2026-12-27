package yubikey

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha512"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	pinreleasev1alpha1 "atoom.id/key/gen/atoom/key/pinrelease/v1alpha1"
	"atoom.id/key/gen/atoom/key/pinrelease/v1alpha1/pinreleasev1alpha1connect"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/purpose"
	"atoom.id/key/releaser"
)

// The PIN release between two drivers of simulated cards: each board has a card, a bus and a PKI of its own.

const (
	testGroup = "group-a"
	nodeOne   = "node-1"
	nodeTwo   = "node-2"
)

// peerList is the host's list of both boards. hook, when set, runs at the next question and is then gone.
type peerList struct {
	mu   sync.Mutex
	keys map[string]*ecdsa.PublicKey
	hook func()
}

func (p *peerList) PeerKey(_ context.Context, node string) (*ecdsa.PublicKey, error) {
	p.mu.Lock()
	hook := p.hook
	p.hook = nil
	pub, ok := p.keys[node]
	p.mu.Unlock()
	if hook != nil {
		hook()
	}
	if !ok {
		return nil, releaser.ErrUnlisted
	}
	return pub, nil
}

type board struct {
	running
	w     *world
	card  *fakeCard
	opts  Options
	rel   pinreleasev1alpha1connect.PinReleaseServiceClient
	mu    sync.Mutex
	asked []releaser.ReleaseRequest
	allow func(releaser.ReleaseRequest) error
}

func releasePurposes() []purpose.Declaration {
	return []purpose.Declaration{decl("pin-release", ES384, "", "never", "never"), decl("sig", ES384, "9c", "once", "never")}
}

func (b *board) options(node string, peers *peerList, stateDir string) Options {
	return Options{Purposes: releasePurposes(), AllowFactoryDefaults: true, Group: testGroup, Node: node, PeerKeys: peers, StateDir: stateDir,
		Allow: func(_ context.Context, r releaser.ReleaseRequest) error {
			b.mu.Lock()
			b.asked = append(b.asked, r)
			allow := b.allow
			b.mu.Unlock()
			if allow != nil {
				return allow(r)
			}
			return nil
		}}
}

// serveBoard starts the driver of a board and serves its three services.
func (b *board) serveBoard(t *testing.T) {
	t.Helper()
	s, err := b.w.start(b.opts)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	b.take(t, s)
}

// take serves a started driver as the driver of the board.
func (b *board) take(t *testing.T, s *Service) {
	t.Helper()
	b.running = serve(t, s, false)
	mux := http.NewServeMux()
	mux.Handle(s.ReleaseHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	b.rel = pinreleasev1alpha1connect.NewPinReleaseServiceClient(srv.Client(), srv.URL)
}

// newBoard is a board with a card in factory state but for o, its keys made, listed to the others.
func newBoard(t *testing.T, node string, peers *peerList, o pivtest.Options) *board {
	t.Helper()
	w := newWorld(t)
	w.bus.cut = &cutter{}
	b := &board{w: w, card: w.addCard(o, attestAs{})}
	b.opts = b.options(node, peers, t.TempDir())
	b.serveBoard(t)
	b.list(t, node, peers)
	b.ensure(t, "sig", ES384)
	return b
}

// list makes the board's pin-release key and puts it on the host's list.
func (b *board) list(t *testing.T, node string, peers *peerList) {
	t.Helper()
	spki := b.ensure(t, "pin-release", ES384).GetSpkiDer()
	pub, err := x509.ParsePKIXPublicKey(spki)
	if err != nil {
		t.Fatal(err)
	}
	peers.mu.Lock()
	defer peers.mu.Unlock()
	peers.keys[node] = pub.(*ecdsa.PublicKey)
}

// pair is two boards that list each other: one unlocked for the session, one locked.
func pair(t *testing.T) (from, to *board, peers *peerList) {
	t.Helper()
	peers = &peerList{keys: map[string]*ecdsa.PublicKey{}}
	from, to = newBoard(t, nodeOne, peers, pivtest.Options{}), newBoard(t, nodeTwo, peers, pivtest.Options{})
	if err := from.doUnlock(pivtest.DefaultPIN, keyv1alpha1.PinHold_PIN_HOLD_SESSION); err != nil {
		t.Fatal(err)
	}
	return from, to, peers
}

func (b *board) begin() (*pinreleasev1alpha1.BeginResponse, error) {
	res, err := b.rel.Begin(context.Background(), connect.NewRequest(&pinreleasev1alpha1.BeginRequest{}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func (b *board) seal(q *pinreleasev1alpha1.BeginResponse) (*pinreleasev1alpha1.SealResponse, error) {
	res, err := b.rel.Seal(context.Background(), connect.NewRequest(&pinreleasev1alpha1.SealRequest{
		RequestText: q.GetRequestText(), RequestSignatureDer: q.GetRequestSignatureDer()}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func (b *board) finish(a *pinreleasev1alpha1.SealResponse) error {
	_, err := b.rel.Finish(context.Background(), connect.NewRequest(&pinreleasev1alpha1.FinishRequest{
		AnswerText: a.GetAnswerText(), AnswerSignatureDer: a.GetAnswerSignatureDer()}))
	return err
}

// exchange is Begin on the locked board and Seal on the other.
func exchange(t *testing.T, from, to *board) *pinreleasev1alpha1.SealResponse {
	t.Helper()
	q, err := to.begin()
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	a, err := from.seal(q)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	return a
}

func TestThePINReleaseNeedsItsOptions(t *testing.T) {
	w := newWorld(t)
	w.addCard(pivtest.Options{}, attestAs{})
	b := &board{}
	full := func() Options { return b.options(nodeOne, &peerList{}, t.TempDir()) }

	o := full()
	o.Allow = nil
	if _, err := w.start(o); !errors.Is(err, releaser.ErrNoAllow) {
		t.Fatalf("no Allow: %v", err)
	}
	for name, change := range map[string]func(*Options){
		"no state directory": func(o *Options) { o.StateDir = "" },
		"no node":            func(o *Options) { o.Node = "" },
		"no group":           func(o *Options) { o.Group = "" },
		"no pin-release":     func(o *Options) { o.Purposes = o.Purposes[1:] },
		"a key that forbids the session form": func(o *Options) {
			o.Purposes = append(o.Purposes, decl("each", ES384, "9a", "always", "never"))
		},
	} {
		o := full()
		change(&o)
		var p *Problems
		if s, err := w.start(o); !errors.As(err, &p) || len(p.List) != 1 {
			t.Errorf("%s: %v", name, err)
			if s != nil {
				_ = s.Close()
			}
		}
	}
	o = full()
	o.PeerKeys, o.Allow, o.StateDir, o.Node, o.Group = nil, nil, "", "", ""
	s, err := w.start(o)
	if err != nil {
		t.Fatalf("without the release: %v", err)
	}
	_ = s.Close()
}

func TestAPINIsReleasedFromOneBoardToAnother(t *testing.T) {
	from, to, _ := pair(t)
	q, err := to.begin()
	if err != nil {
		t.Fatal(err)
	}
	// A carrier that could not write the answer asks again with the same text.
	if _, err := from.seal(q); err != nil {
		t.Fatal(err)
	}
	a, err := from.seal(q)
	if err != nil {
		t.Fatalf("the same text again: %v", err)
	}
	if len(from.asked) != 2 || from.asked[0].RequestSHA384 != sha512.Sum384(q.GetRequestText()) || from.asked[0] != from.asked[1] ||
		from.asked[0].Node != nodeTwo || from.asked[0].Group != testGroup {
		t.Fatalf("asked %+v", from.asked)
	}
	if err := to.finish(a); err != nil {
		t.Fatal(err)
	}
	if to.status(t).GetLocked() {
		t.Fatal("still locked")
	}
	if err := to.sign("sig", ES384); err != nil {
		t.Fatal(err)
	}
	_, err = to.begin()
	wantRefusal(t, "Begin when unlocked", err, connect.CodeFailedPrecondition, "unlocked")
	// The released PIN is held for the session: it can be released on, and ends with the idle time.
	_, err = from.begin()
	wantRefusal(t, "Begin of the releaser", err, connect.CodeFailedPrecondition, "unlocked")
	from.w.clock.Advance(DefaultPINIdle)
	if q, err = from.begin(); err != nil {
		t.Fatal(err)
	}
	if _, err := to.seal(q); err != nil {
		t.Fatalf("a released PIN is not released on: %v", err)
	}
	to.w.clock.Advance(DefaultPINIdle)
	_, err = to.seal(q)
	wantRefusal(t, "Seal after the idle time", err, connect.CodeFailedPrecondition, reasonLocked)
}

func TestOnlyAPINHeldForTheSessionIsSealedAndSealDoesNotExtendIt(t *testing.T) {
	from, to, _ := pair(t)
	q, err := to.begin()
	if err != nil {
		t.Fatal(err)
	}
	from.w.clock.Advance(DefaultPINIdle - time.Minute)
	if _, err := from.seal(q); err != nil {
		t.Fatal(err)
	}
	from.w.clock.Advance(2 * time.Minute)
	_, err = from.seal(q)
	wantRefusal(t, "Seal after the idle time", err, connect.CodeFailedPrecondition, reasonLocked)

	if err := from.doUnlock(pivtest.DefaultPIN, keyv1alpha1.PinHold_PIN_HOLD_OPERATION); err != nil {
		t.Fatal(err)
	}
	asked := len(from.asked)
	_, err = from.seal(q)
	wantRefusal(t, "Seal of a PIN for one operation", err, connect.CodeFailedPrecondition, reasonLocked)
	if len(from.asked) != asked {
		t.Error("the host was asked about a PIN that is not released")
	}
	_, err = from.begin()
	wantRefusal(t, "Begin with a PIN for one operation", err, connect.CodeFailedPrecondition, "unlocked")
}

func TestAPINDroppedAfterTheChecksIsNotSealed(t *testing.T) {
	from, to, _ := pair(t)
	q, err := to.begin()
	if err != nil {
		t.Fatal(err)
	}
	from.allow = func(releaser.ReleaseRequest) error { return from.s.Unlocker().Lock(context.Background()) }
	_, err = from.seal(q)
	wantRefusal(t, "Seal", err, connect.CodeFailedPrecondition, reasonLocked)
}

func TestARequestReplacedWhileItsAnswerIsCheckedIsNotFinished(t *testing.T) {
	from, to, peers := pair(t)
	a := exchange(t, from, to)
	peers.hook = func() {
		if _, err := to.begin(); err != nil {
			t.Errorf("Begin: %v", err)
		}
	}
	wantRefusal(t, "Finish", to.finish(a), connect.CodeFailedPrecondition, "one_time_key")
	if !to.status(t).GetLocked() {
		t.Fatal("unlocked")
	}
}

func TestACardPulledOutDropsTheOpenRequest(t *testing.T) {
	from, to, _ := pair(t)
	a := exchange(t, from, to)
	to.w.bus.cut.arm(0, false)
	to.status(t) // the driver meets the card that is gone
	to.w.bus.cut.disarm()
	to.w.bus.cut.Insert()
	wantRefusal(t, "Finish", to.finish(a), connect.CodeFailedPrecondition, "one_time_key")
}

func TestAReleasedPINThatTheCardRefusesStopsTheReleaseUntilAPersonUnlocks(t *testing.T) {
	peers := &peerList{keys: map[string]*ecdsa.PublicKey{}}
	from := newBoard(t, nodeOne, peers, pivtest.Options{})
	to := newBoard(t, nodeTwo, peers, pivtest.Options{PIN: "654321"})
	if err := from.doUnlock(pivtest.DefaultPIN, keyv1alpha1.PinHold_PIN_HOLD_SESSION); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, "Finish", to.finish(exchange(t, from, to)), connect.CodePermissionDenied, reasonPIN)
	_, err := to.begin()
	wantRefusal(t, "Begin after it", err, connect.CodeFailedPrecondition, "pin_refused")

	// Another driver on the same state directory knows it too.
	if err := to.s.Close(); err != nil {
		t.Fatal(err)
	}
	to.serveBoard(t)
	_, err = to.begin()
	wantRefusal(t, "Begin after a restart", err, connect.CodeFailedPrecondition, "pin_refused")

	if err := to.doUnlock("654321", keyv1alpha1.PinHold_PIN_HOLD_OPERATION); err != nil {
		t.Fatal(err)
	}
	if _, err := to.unlock.Lock(context.Background(), connect.NewRequest(&keyv1alpha1.LockRequest{})); err != nil {
		t.Fatal(err)
	}
	if _, err := to.begin(); err != nil {
		t.Fatalf("Begin after a person unlocked: %v", err)
	}
}

func TestAReleasedPINWithAnUnknownOutcomeStopsTheRelease(t *testing.T) {
	from, to, _ := pair(t)
	a := exchange(t, from, to)
	verifies := 0
	to.w.bus.cut.Arm(func(ins byte) bool {
		if ins == 0x20 {
			verifies++
		}
		return verifies == 2 // the first reads the counter, the second carries the PIN
	}, true)
	wantRefusal(t, "Finish", to.finish(a), connect.CodeUnavailable, reasonCard)
	to.w.bus.cut.disarm()
	to.w.bus.cut.Insert()
	_, err := to.begin()
	wantRefusal(t, "Begin after it", err, connect.CodeFailedPrecondition, "pin_refused")
}

func TestAReleasedPINIsNotSentWithOneTryLeft(t *testing.T) {
	from, to, _ := pair(t)
	a := exchange(t, from, to)
	for range 2 {
		_ = to.doUnlock("wrong-1", keyv1alpha1.PinHold_PIN_HOLD_OPERATION)
	}
	before := countINS(to.card.card, 0x20)
	wantRefusal(t, "Finish", to.finish(a), connect.CodeFailedPrecondition, reasonRetries)
	if n := countINS(to.card.card, 0x20) - before; n > 1 {
		t.Errorf("%d VERIFY commands: a PIN was sent", n)
	}
	// No try was spent, so nothing stops the release.
	if _, err := to.begin(); err != nil {
		t.Fatal(err)
	}
}

func TestAStopThatCannotBeSavedEndsTheDriver(t *testing.T) {
	peers := &peerList{keys: map[string]*ecdsa.PublicKey{}}
	from := newBoard(t, nodeOne, peers, pivtest.Options{})
	to := newBoard(t, nodeTwo, peers, pivtest.Options{PIN: "654321"})
	if err := from.doUnlock(pivtest.DefaultPIN, keyv1alpha1.PinHold_PIN_HOLD_SESSION); err != nil {
		t.Fatal(err)
	}
	a := exchange(t, from, to)
	if err := os.RemoveAll(to.opts.StateDir); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, "Finish", to.finish(a), connect.CodePermissionDenied, reasonPIN)
	_, err := to.begin()
	wantRefusal(t, "Begin", err, connect.CodeUnavailable, reasonCard)
	wantRefusal(t, "Sign", to.sign("sig", ES384), connect.CodeUnavailable, reasonCard)
}

func TestTheKeyPortDoesNotUseThePINReleaseKey(t *testing.T) {
	from, _, _ := pair(t)
	wantRefusal(t, "Sign", from.sign("pin-release", ES384), connect.CodeInvalidArgument, reasonPurpose)
	_, err := from.key.Ecdh(context.Background(), connect.NewRequest(&keyv1alpha1.EcdhRequest{Purpose: "pin-release"}))
	wantRefusal(t, "Ecdh", err, connect.CodeFailedPrecondition, reasonAlgorithm)
}
