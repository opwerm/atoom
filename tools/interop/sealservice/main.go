// Command sealservice is a key service for a test run, and nothing else: a seal block over key/software and store/memory with new keys,
// which keeps nothing and allows every call. key/service/conformance.sh runs the key kit against its driver with it behind.
//
//	sealservice --dir DIR
//
// It serves on a loopback port over TLS, to the caller that sends the token of DIR/token, and on the UNIX socket DIR/seal, to its own
// uid. It writes DIR/ca.pem, the certificate of the port, and then DIR/address, the port's address, once both serve.
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"flag"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"atoom.id/blocks/seal"
	"atoom.id/common/call"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/software"
	"atoom.id/socket"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
	"atoom.id/store/memory"
)

const path = "/atoom.seal.v1alpha1.SealService/"

// bearer admits the one token of the run.
type bearer []byte

func (b bearer) Authenticate(_ context.Context, h http.Header, _ *tls.ConnectionState) (socket.Workload, error) {
	if subtle.ConstantTimeCompare([]byte(h.Get("Authorization")), append([]byte("Bearer "), b...)) != 1 {
		return socket.Workload{}, errors.New("signature")
	}
	return socket.Workload{Namespace: "test", ServiceAccount: "driver"}, nil
}

func main() {
	dir := flag.String("dir", "", "the directory of the run (required)")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *dir); err != nil {
		log.Fatal("sealservice: ", err)
	}
}

func run(ctx context.Context, dir string) error {
	purposes := []seal.Purpose{{Name: "keys", Use: seal.UseSeal, Code: 1}}
	declared := seal.KeyPurposes("", purposes)
	keys := map[string]software.Key{}
	for _, d := range declared {
		k, err := software.NewKey(d.Algorithm)
		if err != nil {
			return err
		}
		keys[d.Name] = k
	}
	driver, err := software.New(software.Options{Purposes: declared, Keys: keys})
	if err != nil {
		return err
	}
	khc, _ := socket.InProcess(driver.Handler())
	store, err := memory.New(memory.Options{})
	if err != nil {
		return err
	}
	ihc, _ := socket.InProcess(store.Handler())
	block, err := seal.New(ctx, seal.Options{
		Keys:     keyv1alpha1connect.NewKeyStoreServiceClient(khc, "http://key", call.ClientOptions()...),
		Items:    storev1alpha1connect.NewItemServiceClient(ihc, "http://store", call.ClientOptions()...),
		Purposes: purposes, Rules: seal.AllowAll(), Installation: "test", Wraps: seal.WrapsProven,
	})
	if err != nil {
		return err
	}
	defer block.Close()
	_, h := block.Handler()

	token, err := os.ReadFile(filepath.Join(dir, "token")) //nolint:gosec // the run's own directory
	if err != nil {
		return err
	}
	certFile, keyFile := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "server.key")
	if err := selfSigned(certFile, keyFile); err != nil {
		return err
	}
	network, err := socket.ListenTLS(socket.TLSConfig{
		Listen: "127.0.0.1:0", CertFile: certFile, KeyFile: keyFile, Authenticator: bearer(token),
		Allow: socket.AllowCaller(func(socket.Caller, string) string { return "" }),
	})
	if err != nil {
		return err
	}
	local, err := socket.Listen(socket.Config{Socket: filepath.Join(dir, "seal")})
	if err != nil {
		return err
	}
	done := make(chan error, 2)
	go func() { done <- network.Serve(ctx, path, h) }()
	go func() { done <- local.Serve(ctx, path, h) }()
	if err := os.WriteFile(filepath.Join(dir, "address"), []byte(network.Addr().String()), 0o600); err != nil {
		return err
	}
	return errors.Join(<-done, <-done)
}

// selfSigned writes a certificate of 127.0.0.1, signed by its own key, which a client takes as its CA file too.
func selfSigned(certFile, keyFile string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	return errors.Join(
		os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600),
		os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}), 0o600))
}
