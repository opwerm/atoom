package interop_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"atoom.id/blob/copies"
	"atoom.id/blob/gen/atoom/blob/v1alpha1/blobv1alpha1connect"
	"atoom.id/blob/receiver"
	"atoom.id/socket"
	"atoom.id/socket/sockettest"
	"atoom.id/socket/spiffe"
)

// The library that copies (atoom.id/blob/copies) with the receiver (atoom.id/blob/receiver), record 0089: a sender copies a log to
// the receiver over TLS, the library beside the receiver finds it and sets the second date, and a sender that lost its state is told
// what is there. Neither module may require the other, so the test is here.
func TestALogCopiedToAReceiver(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	root := t.TempDir()
	if err := os.Chmod(root, 0o750); err != nil { //nolint:gosec // the mode the receiver asks for
		t.Fatal(err)
	}
	server, machines := sockettest.NewCA(t, "server CA"), sockettest.NewCA(t, "trust domain CA")
	v, err := spiffe.New(ctx, spiffe.Options{TrustDomain: "home.example", Forms: spiffe.FormHost, BundleFile: machines.File()})
	if err != nil {
		t.Fatal(err)
	}
	r, err := receiver.New(receiver.Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	cert, key := server.ServerFiles(t, "127.0.0.1")
	bound, err := socket.ListenTLS(socket.TLSConfig{Listen: "127.0.0.1:0", CertFile: cert, KeyFile: key, Authenticator: socket.SPIFFEAuthenticator(v), Allow: r.Allow()})
	if err != nil {
		t.Fatal(err)
	}
	path, h := r.Handler()
	done := make(chan error, 1)
	go func() { done <- bound.Serve(ctx, path, h) }()
	defer func() {
		cancel()
		if err := errors.Join(<-done, r.Close()); err != nil {
			t.Error(err)
		}
	}()

	certFile, keyFile := filepath.Join(t.TempDir(), "tls.crt"), filepath.Join(t.TempDir(), "tls.key")
	machines.Issue(t, sockettest.Leaf{URIs: []string{"spiffe://home.example/host/node-1"}, Client: true}).Write(t, certFile, keyFile)
	hc, err := socket.DialTLS(socket.DialConfig{Address: bound.Addr().String(), CAFile: server.File(), CertFile: certFile, KeyFile: keyFile})
	if err != nil {
		t.Fatal(err)
	}
	defer hc.CloseIdleConnections()

	log := t.TempDir()
	line := copies.Line{Name: "audit"}
	for _, f := range []struct{ name, data string }{{"audit/000001", "first group"}, {"audit/000002", "second group"}, {"audit/checkpoint-1", "signed"}} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(log, f.name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(log, f.name), []byte(f.data), 0o600); err != nil {
			t.Fatal(err)
		}
		line.Files = append(line.Files, copies.File{Name: f.name, Size: int64(len(f.data)), SHA256: sha256.Sum256([]byte(f.data))})
	}
	lines := []copies.Line{line}
	copier := func(source string, target copies.Target) *copies.Copier {
		t.Helper()
		c, err := copies.New(copies.Options{
			Source: copies.Dir(source), State: copies.NewMemoryState(), Targets: []copies.Target{target},
			Alert: func(a copies.Alert) { t.Errorf("alert %v", a) },
		})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	to := copies.Target{Name: "house", Word: copies.Home, Store: copies.Receiver(blobv1alpha1connect.NewBlobServiceClient(hc, "https://receiver"))}
	// Twice: the second sender has no state, and the receiver answers that each file is there.
	for range 2 {
		c := copier(log, to)
		if err := c.Copy(ctx, lines); err != nil {
			t.Fatal(err)
		}
		report, err := c.Report(ctx, lines)
		if err != nil || !report.Has("audit", "audit/checkpoint-1", copies.Home) {
			t.Fatalf("%v %+v", err, report.Files)
		}
	}
	disk := filepath.Join(root, "node-1")
	beside := copier(disk, copies.Target{Name: "disk", Word: copies.Home, Store: copies.Dir(disk), LookOnly: true})
	if err := beside.Copy(ctx, lines); err != nil {
		t.Fatal(err)
	}
	report, err := beside.Report(ctx, lines)
	if err != nil || !report.Has("audit", "audit/checkpoint-1", copies.Home) || report.Files[0].Found.IsZero() {
		t.Fatalf("%v %+v", err, report.Files)
	}
}
