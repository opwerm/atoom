package yubikeypiv_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha512"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	pinreleasev1alpha1 "atoom.id/key/gen/atoom/key/pinrelease/v1alpha1"
	"atoom.id/key/gen/atoom/key/pinrelease/v1alpha1/pinreleasev1alpha1connect"
	"atoom.id/key/pinrelease"
	"atoom.id/key/releaser"
	"atoom.id/key/yubikeypiv"
	"atoom.id/key/yubikeypiv/internal/card/cardtest"
)

// rule is a host's Allow for the tests: it records what it is asked and answers err.
type rule struct {
	mu    sync.Mutex
	asked []releaser.ReleaseRequest
	err   error
}

func (r *rule) allow(_ context.Context, in releaser.ReleaseRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, in)
	return r.err
}

func (r *rule) calls() []releaser.ReleaseRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]releaser.ReleaseRequest(nil), r.asked...)
}

// releaserWith replaces the releasing driver of a boundary with one that asks the rule, on a card of the same PKI.
func releaserWith(t *testing.T, b *boundary, allow func(context.Context, releaser.ReleaseRequest) error) running {
	t.Helper()
	c := cardtest.New()
	c.SerialNo = 33445566
	c.PKI = b.releaser.card
	r := startOpts(t, c, factoryDefaults, self(), yubikeypiv.Options{Purposes: refPurposes(), Node: "node-s", PeerKeys: b.newPeers(), Allow: allow})
	ensure(t, r.key, "pin-release", "ES384")
	r.unlock(t, "123456")
	return r
}

// The host's Allow is asked in Seal, after the signature of the request is verified, with what the driver read from the signed
// text and the digest of that text. Its no seals nothing and is the reason "refused".
func TestAllowSaysWhatIsSealed(t *testing.T) {
	b := newBoundary(t)
	h := &rule{}
	r := releaserWith(t, b, h.allow)
	plan := b.signPlan(t, 2, b.entry(t, lockedNode, b.locked))
	text, sig := begin(t, b.locked)

	// A request that is not verified never reaches the rule.
	_, err := sealPin(r, text, signSoft(t, text), plan)
	wantRefused(t, err, connect.CodeFailedPrecondition, "signature")
	if n := len(h.calls()); n != 0 {
		t.Fatalf("Allow was asked %d times about a request that is not verified", n)
	}

	h.err = errors.New("answered before")
	res, err := sealPin(r, text, sig, plan)
	wantRefused(t, err, connect.CodeFailedPrecondition, "refused")
	if res != nil {
		t.Fatal("a refused release has an answer")
	}

	h.err = nil
	if _, err := sealPin(r, text, sig, plan); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	in, err := neutralDomains.ParseRequest(text)
	if err != nil {
		t.Fatal(err)
	}
	at, err := pinrelease.UUIDv7Time(in.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := releaser.ReleaseRequest{Node: lockedNode, ID: in.ID, Time: at, Group: testBoundary, RequestSHA384: sha512.Sum384(text)}
	got := h.calls()
	if len(got) != 2 || got[1] != want {
		t.Fatalf("Allow was asked %+v, want %+v twice", got, want)
	}
}

// A carrier may ask to Seal the same text again, after a failed write of its own: the driver answers it again. A host that remembers
// the id and the digest of each request it allowed lets that through, and refuses another text under the same id as a replay.
func TestARuleAllowsTheSameTextAgainAndRefusesAnotherUnderItsID(t *testing.T) {
	b := newBoundary(t)
	seen := map[string][sha512.Size384]byte{}
	var mu sync.Mutex
	r := releaserWith(t, b, func(_ context.Context, in releaser.ReleaseRequest) error {
		mu.Lock()
		defer mu.Unlock()
		if d, ok := seen[in.ID]; ok && d != in.RequestSHA384 {
			return errors.New("another text under an id that was answered")
		}
		seen[in.ID] = in.RequestSHA384
		return nil
	})
	// A node whose pin-release key the test holds, so that it can sign two texts with one id.
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	plan := b.signPlan(t, 2, entry{node: "node-x", spki: spki})
	id, err := pinrelease.NewID(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	request := func() ([]byte, []byte) {
		text, err := neutralDomains.RequestText(pinrelease.Request{Boundary: testBoundary, Node: "node-x", ID: id, Ephemeral: newEphemeral(t)})
		if err != nil {
			t.Fatal(err)
		}
		sig, err := ecdsa.SignASN1(rand.Reader, key, pinrelease.Digest(text))
		if err != nil {
			t.Fatal(err)
		}
		return text, sig
	}

	text, sig := request()
	first, err := sealPin(r, text, sig, plan)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	again, err := sealPin(r, text, sig, plan)
	if err != nil {
		t.Fatalf("Seal of the same text again: %v", err)
	}
	if len(first.GetAnswerText()) == 0 || len(again.GetAnswerText()) == 0 {
		t.Fatal("a release without an answer")
	}
	other, otherSig := request()
	_, err = sealPin(r, other, otherSig, plan)
	wantRefused(t, err, connect.CodeFailedPrecondition, "refused")
}

// The driver makes the id of a request, a UUIDv7 with the time of its own clock, and another for each request.
func TestTheDriverMakesTheRequestID(t *testing.T) {
	b := newBoundary(t)
	before := time.Now().Truncate(time.Millisecond)
	parse := func() (pinrelease.Request, []byte, []byte) {
		text, sig := begin(t, b.locked)
		in, err := neutralDomains.ParseRequest(text)
		if err != nil {
			t.Fatal(err)
		}
		return in, text, sig
	}
	one, _, _ := parse()
	two, text, sig := parse()
	at, err := pinrelease.UUIDv7Time(two.ID)
	if err != nil || at.Before(before) || at.After(time.Now()) {
		t.Fatalf("the id %q has the time %v (%v), want now", two.ID, at, err)
	}
	if one.ID == two.ID {
		t.Fatalf("two requests with the id %q", one.ID)
	}
	a := seal(t, b, text, sig)
	if err := finish(b.locked, a.GetAnswerText(), a.GetAnswerSignatureDer(), b.plan); err != nil {
		t.Fatalf("Finish: %v", err)
	}
}

// A host that gives the peers' keys and no rule of its own does not start, and one whose release nothing would serve does not run.
func TestTheReleaseDoesNotStartWithoutItsRuleOrItsServer(t *testing.T) {
	b := newBoundary(t)
	c := cardtest.New()
	opts := yubikeypiv.Options{Purposes: refPurposes(), AllowFactoryDefaults: true, Node: "n", Serial: c.SerialNo, Open: c.Opener(), PeerKeys: b.newPeers()}
	if _, err := yubikeypiv.New(opts); !errors.Is(err, releaser.ErrNoAllow) {
		t.Fatalf("New without Allow: %v, want ErrNoAllow", err)
	}
	opts.Allow = (&rule{}).allow
	host := yubikeypiv.Host{Serve: func(context.Context, string, http.Handler) error { return errors.New("must not serve") }}
	err := yubikeypiv.Run(context.Background(), opts, host, yubikeypiv.AdminConfig{})
	if err == nil || !strings.Contains(err.Error(), "ServeRelease") {
		t.Fatalf("Run without ServeRelease: %v", err)
	}
}

// The two services are apart: the handler of the key port does not serve the release, and a call there is "unimplemented" with no
// Refusal detail, which is how a carrier tells a driver that has no release from one that refuses.
func TestTheKeyPortHandlerDoesNotServeTheRelease(t *testing.T) {
	c := cardtest.New()
	svc, err := yubikeypiv.New(yubikeypiv.Options{Purposes: refPurposes(), AllowFactoryDefaults: true, Serial: c.SerialNo, Open: c.Opener()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	mux := http.NewServeMux()
	mux.Handle(svc.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := pinreleasev1alpha1connect.NewPinReleaseServiceClient(srv.Client(), srv.URL)
	_, err = client.Begin(context.Background(), connect.NewRequest(&pinreleasev1alpha1.BeginRequest{}))
	if connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Fatalf("Begin on the key port: %v, want unimplemented", err)
	}
	if reason, ok := refusal.Reason(err); ok {
		t.Fatalf("Begin on the key port has a Refusal detail: %q", reason)
	}
}
