package interop

import (
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"

	"connectrpc.com/connect"

	pinreleasev1alpha1 "atoom.id/key/gen/atoom/key/pinrelease/v1alpha1"
	"atoom.id/key/gen/atoom/key/pinrelease/v1alpha1/pinreleasev1alpha1connect"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/purpose"
	"atoom.id/key/releaser"
	"atoom.id/key/yubikey"
	"atoom.id/key/yubikey/yubikeytest"
	"atoom.id/key/yubikeypiv"
	"atoom.id/key/yubikeypiv/yubikeypivtest"
)

const group = "group-a"

// list is the host's list of every board's pin-release key.
type list map[string]*ecdsa.PublicKey

func (l list) PeerKey(_ context.Context, node string) (*ecdsa.PublicKey, error) {
	if pub, ok := l[node]; ok {
		return pub, nil
	}
	return nil, releaser.ErrUnlisted
}

func allow(context.Context, releaser.ReleaseRequest) error { return nil }

func purposes() []purpose.Declaration {
	return []purpose.Declaration{{Name: "pin-release", Algorithm: purpose.ES384, Operations: []purpose.Operation{purpose.Sign},
		PINPolicy: purpose.PolicyNever, TouchPolicy: purpose.PolicyNever}}
}

// driver is what both card drivers are to this test.
type driver interface {
	Ensure(context.Context, *connect.Request[keyv1alpha1.EnsureRequest]) (*connect.Response[keyv1alpha1.EnsureResponse], error)
	ReleaseHandler(...connect.HandlerOption) (string, http.Handler)
}

// serve makes the pin-release key of a board, lists it, and serves its release.
func serve(t *testing.T, node string, d driver, peers list) pinreleasev1alpha1connect.PinReleaseServiceClient {
	t.Helper()
	res, err := d.Ensure(context.Background(), connect.NewRequest(&keyv1alpha1.EnsureRequest{Purpose: "pin-release", Algorithm: purpose.ES384}))
	if err != nil {
		t.Fatalf("%s: Ensure: %v", node, err)
	}
	pub, err := x509.ParsePKIXPublicKey(res.Msg.GetSpkiDer())
	if err != nil {
		t.Fatal(err)
	}
	peers[node] = pub.(*ecdsa.PublicKey)
	mux := http.NewServeMux()
	mux.Handle(d.ReleaseHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return pinreleasev1alpha1connect.NewPinReleaseServiceClient(srv.Client(), srv.URL)
}

// pure is a board of key/yubikey.
func pure(t *testing.T, node string, peers list) (*yubikey.Service, pinreleasev1alpha1connect.PinReleaseServiceClient) {
	t.Helper()
	s := yubikeytest.New(t, yubikeytest.Options{Service: &yubikey.Options{Purposes: purposes(), AllowFactoryDefaults: true,
		Group: group, Node: node, PeerKeys: peers, Allow: allow, StateDir: t.TempDir()}}).Service()
	return s, serve(t, node, s, peers)
}

// pcsc is a board of key/yubikeypiv.
func pcsc(t *testing.T, node string, peers list) pinreleasev1alpha1connect.PinReleaseServiceClient {
	t.Helper()
	s, err := yubikeypiv.New(yubikeypivtest.New().Options(yubikeypiv.Options{Purposes: purposes(), Boundary: group, Node: node,
		PeerKeys: peers, Allow: allow, StateDir: t.TempDir()}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return serve(t, node, s, peers)
}

// release carries the PIN of from to to, and then to says that it holds a PIN.
func release(t *testing.T, from, to pinreleasev1alpha1connect.PinReleaseServiceClient) {
	t.Helper()
	ctx := context.Background()
	q, err := to.Begin(ctx, connect.NewRequest(&pinreleasev1alpha1.BeginRequest{}))
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	a, err := from.Seal(ctx, connect.NewRequest(&pinreleasev1alpha1.SealRequest{
		RequestText: q.Msg.GetRequestText(), RequestSignatureDer: q.Msg.GetRequestSignatureDer()}))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if _, err := to.Finish(ctx, connect.NewRequest(&pinreleasev1alpha1.FinishRequest{
		AnswerText: a.Msg.GetAnswerText(), AnswerSignatureDer: a.Msg.GetAnswerSignatureDer()})); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if _, err := to.Begin(ctx, connect.NewRequest(&pinreleasev1alpha1.BeginRequest{})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("Begin after the release: %v", err)
	}
}

// Boards of the two card drivers release to each other, in both directions: the PIN goes from a key/yubikey board to a
// key/yubikeypiv board, and from that one to another key/yubikey board.
func TestTheTwoCardDriversReleaseToEachOther(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the drivers hold the PIN in locked memory, on Linux")
	}
	peers := list{}
	first, firstRelease := pure(t, "node-1", peers)
	secondRelease := pcsc(t, "node-2", peers)
	third, thirdRelease := pure(t, "node-3", peers)
	if err := first.Unlocker().Unlock(context.Background(), []byte(yubikeypivtest.PIN), yubikey.PINHoldSession); err != nil {
		t.Fatal(err)
	}
	release(t, firstRelease, secondRelease)
	release(t, secondRelease, thirdRelease)
	st, err := third.Unlocker().Status(context.Background())
	if err != nil || st.Locked {
		t.Fatalf("the third board: %+v, %v", st, err)
	}
}
