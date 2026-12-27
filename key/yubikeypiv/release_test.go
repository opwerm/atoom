package yubikeypiv_test

import (
	"context"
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
	"atoom.id/key/yubikeypiv"
	"atoom.id/key/yubikeypiv/internal/card/cardtest"
)

// rule is a host's Allow for the tests: it records what it is asked and answers err.
type rule struct {
	mu    sync.Mutex
	asked []yubikeypiv.ReleaseRequest
	err   error
}

func (r *rule) allow(_ context.Context, in yubikeypiv.ReleaseRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, in)
	return r.err
}

func (r *rule) calls() []yubikeypiv.ReleaseRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]yubikeypiv.ReleaseRequest(nil), r.asked...)
}

// releaserWith replaces the releasing driver of a boundary with one that asks the rule, on a card of the same PKI.
func releaserWith(t *testing.T, b *boundary, h *rule) running {
	t.Helper()
	c := cardtest.New()
	c.SerialNo = 33445566
	c.PKI = b.releaser.card
	r := startOpts(t, c, factoryDefaults, self(), yubikeypiv.Options{Purposes: refPurposes(), Node: "node-s", PeerKeys: b.newPeers(), Allow: h.allow})
	ensure(t, r.key, "pin-release", "ES384")
	r.unlock(t, "123456")
	return r
}

// The host's Allow is asked in Seal, after the signature of the request is verified, with what the driver read from the signed
// text. Its no seals nothing and is the reason "refused".
func TestAllowSaysWhatIsSealed(t *testing.T) {
	b := newBoundary(t)
	h := &rule{}
	r := releaserWith(t, b, h)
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
	want := yubikeypiv.ReleaseRequest{Node: lockedNode, ID: in.ID, Time: at, Group: testBoundary}
	got := h.calls()
	if len(got) != 2 || got[1] != want {
		t.Fatalf("Allow was asked %+v, want %+v twice", got, want)
	}
}

// An empty request id is made by the driver, in the same form, with the time of now.
func TestBeginMakesTheIDWhenTheCallerGivesNone(t *testing.T) {
	b := newBoundary(t)
	before := time.Now().Truncate(time.Millisecond)
	res, err := b.locked.rel.Begin(context.Background(), connect.NewRequest(&pinreleasev1alpha1.BeginRequest{}))
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	in, err := neutralDomains.ParseRequest(res.Msg.GetRequestText())
	if err != nil {
		t.Fatal(err)
	}
	at, err := pinrelease.UUIDv7Time(in.ID)
	if err != nil || at.Before(before) || at.After(time.Now()) {
		t.Fatalf("the id %q has the time %v (%v), want now", in.ID, at, err)
	}
	a := seal(t, b, res.Msg.GetRequestText(), res.Msg.GetRequestSignatureDer())
	if err := finish(b.locked, a.GetAnswerText(), a.GetAnswerSignatureDer(), b.plan); err != nil {
		t.Fatalf("Finish: %v", err)
	}
}

// A host that gives the peers' keys and no rule of its own does not start, and one whose release nothing would serve does not run.
func TestTheReleaseDoesNotStartWithoutItsRuleOrItsServer(t *testing.T) {
	b := newBoundary(t)
	c := cardtest.New()
	opts := yubikeypiv.Options{Purposes: refPurposes(), AllowFactoryDefaults: true, Node: "n", Serial: c.SerialNo, Open: c.Opener(), PeerKeys: b.newPeers()}
	if _, err := yubikeypiv.New(opts); !errors.Is(err, yubikeypiv.ErrNoAllow) {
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
