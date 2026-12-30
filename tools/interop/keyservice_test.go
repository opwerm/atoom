package interop

// The root driver atoom.id/key/service against a real seal block, the one that sealedkeys_test.go makes: over key/software and
// store/memory, served over TLS to projected tokens, with rules that give each caller its rights. The test is here because it needs a
// block and two drivers, which key/service may not require.

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	"atoom.id/common/refusal"
	"atoom.id/key/conformance"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/purpose"
	"atoom.id/key/service"
	"atoom.id/socket"
	"atoom.id/socket/sockettest"
)

// serviceDriver is the driver of one process: its own account, with a token for the service.
func serviceDriver(t *testing.T, s *keyService, account string, decls ...purpose.Declaration) (*service.Service, keyv1alpha1connect.KeyStoreServiceClient) {
	t.Helper()
	token := filepath.Join(t.TempDir(), "token")
	sockettest.WriteFile(t, token, []byte(s.issuer.Mint(t, sockettest.Token{Claims: s.issuer.Claims("seal", "ns1", account, time.Now())})))
	svc, err := service.New(service.Options{
		Addresses: []string{s.address}, CAFile: s.ca.File(), TokenFile: token,
		SealPurpose: sealPurpose, ScopePrefix: "site-1.", Purposes: decls, Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	hc, stop := socket.InProcess(svc.Handler())
	t.Cleanup(stop)
	return svc, keyv1alpha1connect.NewKeyStoreServiceClient(hc, "http://key", call.ClientOptions()...)
}

// checked runs the check of the start; the service may still load the keys of its token issuer.
func checked(t *testing.T, svc *service.Service) error {
	t.Helper()
	var err error
	for range 100 {
		if err = svc.Check(t.Context()); !errors.Is(err, service.ErrUnavailable) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return err
}

func keyContext(scope string) *keyv1alpha1.EncryptionContext {
	return &keyv1alpha1.EncryptionContext{Domain: "d", Installation: "i", Scope: scope, Purpose: "p", Generation: 1}
}

func refusedAs(t *testing.T, what string, err error, code connect.Code, reason string) {
	t.Helper()
	got, _ := refusal.Reason(err)
	if connect.CodeOf(err) != code || got != reason {
		t.Errorf("%s: %v (reason %q), want %s %q", what, err, got, code, reason)
	}
}

func TestTheServiceRootPassesTheKitAgainstARealSealBlock(t *testing.T) {
	s := newKeyService(t)
	s.listen(t, 0)
	decls := conformance.RootDeclaration()
	for _, d := range decls {
		s.grant("host", "seal", d.Name, true)
		s.grant("host", "open", d.Name, true)
	}
	svc, c := serviceDriver(t, s, "host", decls...)
	if err := checked(t, svc); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := conformance.Run(t.Context(), c, &out); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
}

func TestTheRightsOfAMinterAndAServerOfTheServiceRoot(t *testing.T) {
	s := newKeyService(t)
	s.listen(t, 0)
	// The minter may seal and not open; the server may open and not seal.
	s.grant("minter", "seal", "pairs", true)
	s.grant("server", "open", "pairs", true)
	minter, mint := serviceDriver(t, s, "minter", purpose.Declaration{Name: "pairs", Algorithm: purpose.ROOT, Operations: []purpose.Operation{purpose.Encrypt}})
	server, serve := serviceDriver(t, s, "server", purpose.Declaration{Name: "pairs", Algorithm: purpose.ROOT, Operations: []purpose.Operation{purpose.Decrypt}})
	if err := checked(t, minter); err != nil {
		t.Fatalf("the check of the minter: %v", err)
	}
	// Without a proof the server asks to open what is not an envelope.
	if err := checked(t, server); err != nil {
		t.Fatalf("the check of the server: %v", err)
	}
	ctx := t.Context()
	pair, err := mint.GenerateDataKeyPairWithoutPlaintext(ctx, connect.NewRequest(&keyv1alpha1.GenerateDataKeyPairWithoutPlaintextRequest{
		Purpose: "pairs", Context: keyContext("s"), Spec: "P-256",
	}))
	if err != nil {
		t.Fatal(err)
	}
	open := func(scope string) error {
		_, err := serve.Decrypt(ctx, connect.NewRequest(&keyv1alpha1.DecryptRequest{Purpose: "pairs", Context: keyContext(scope), Blob: pair.Msg.PrivateBlob}))
		return err
	}
	if err := open("s"); err != nil {
		t.Fatal(err)
	}
	refusedAs(t, "another context", open("t"), connect.CodeInvalidArgument, "blob")

	// The rights of the service count, whatever the declaration says.
	s.grant("server", "open", "pairs", false)
	refusedAs(t, "without the right to open", open("s"), connect.CodePermissionDenied, "denied")
	if err := server.Check(ctx); err == nil || errors.Is(err, service.ErrUnavailable) {
		t.Errorf("the check without the right to open: %v", err)
	}
	s.grant("minter", "seal", "pairs", false)
	_, err = mint.Encrypt(ctx, connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: "pairs", Context: keyContext("s"), Plaintext: []byte("k")}))
	if err == nil {
		t.Error("a minter without the right to seal sealed")
	}
	refusedAs(t, "without the right to seal", err, connect.CodePermissionDenied, "denied")
}

func TestALockedSealBlockIsLockedAndNotAway(t *testing.T) {
	s := newKeyService(t)
	s.listen(t, 0)
	s.grant("host", "seal", "root", true)
	s.grant("host", "open", "root", true)
	svc, c := serviceDriver(t, s, "host", rootDecl)
	if err := checked(t, svc); err != nil {
		t.Fatal(err)
	}
	s.locked.Store(true)
	s.restartBlock(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := c.Encrypt(ctx, connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: "root", Context: keyContext("s"), Plaintext: []byte("k")}))
	refusedAs(t, "encrypt", err, connect.CodeFailedPrecondition, "locked")
	if err := svc.Check(ctx); !errors.Is(err, service.ErrUnavailable) {
		t.Errorf("the check of a locked service: %v", err)
	}
}
