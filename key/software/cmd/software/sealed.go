package main

import (
	"context"
	"crypto"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"

	"connectrpc.com/connect"

	"atoom.id/common/codec"
	"atoom.id/common/refusal"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/purpose"
	"atoom.id/key/sealed"
	"atoom.id/key/software"
	atoomsocket "atoom.id/socket"
)

// The sealed keys of record 0092: serve --settings, seal-key and seal-root-version. The library atoom.id/key/sealed does the calls
// to the key service and the waiting.

// serveSealed serves the key port over the sealed keys of the settings file. The socket is there at once and answers every call
// unavailable, reason keys, until the keys are open. A refusal, or the longest wait of the settings, ends it with status 1; a stop signal
// ends it with status 0, waiting or serving.
func serveSealed(ctx context.Context, cfg atoomsocket.Config, decls []purpose.Declaration, settings string, stderr io.Writer) int {
	opener, err := sealed.New(sealed.Options{Settings: settings, Purposes: decls, Identify: software.Identify})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "software serve:", err)
		return 1
	}
	bound, err := atoomsocket.Listen(cfg)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "software:", err)
		return 1
	}
	path, waiting := keyv1alpha1connect.NewKeyStoreServiceHandler(keyv1alpha1connect.UnimplementedKeyStoreServiceHandler{},
		codec.CoreHandlerOptions(connect.WithInterceptors(connect.UnaryInterceptorFunc(noKeysYet)))...)
	h := &replaceable{}
	h.set(waiting)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var failed error
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc, err := openService(ctx, opener, decls)
		if err != nil {
			if ctx.Err() == nil {
				failed = err
				cancel()
			}
			return
		}
		slog.Info("software key driver starting", "purposes", svc.Present())
		_, opened := svc.Handler()
		h.set(opened)
	}()
	err = bound.Serve(ctx, path, h)
	cancel()
	<-done
	if failed != nil {
		_, _ = fmt.Fprintln(stderr, "software:", failed)
		return 1
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "software:", err)
		return 1
	}
	return 0
}

// openService opens the keys and makes the driver over them. The octets are cleared once the driver has its own.
func openService(ctx context.Context, opener *sealed.Opener, decls []purpose.Declaration) (*software.Service, error) {
	keys, err := opener.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer keys.Clear()
	opts := software.Options{Purposes: decls, Keys: map[string]software.Key{}}
	for name, k := range keys {
		opts.Keys[name] = software.Key{Octets: k.Octets, KeyID: k.KeyID, RootVersion: k.RootVersion}
	}
	return software.New(opts)
}

// noKeysYet answers every call while the keys are not open: unavailable, reason keys, the word the network listener uses for keys that
// are not there yet.
func noKeysYet(connect.UnaryFunc) connect.UnaryFunc {
	return func(context.Context, connect.AnyRequest) (connect.AnyResponse, error) {
		return nil, refusal.New(connect.CodeUnavailable, atoomsocket.ReasonKeys, "")
	}
}

// replaceable is a handler that another takes the place of while it serves.
type replaceable struct{ h atomic.Pointer[http.Handler] }

func (r *replaceable) set(h http.Handler) { r.h.Store(&h) }

func (r *replaceable) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	(*r.h.Load()).ServeHTTP(w, req)
}

// sealKey makes a new key, seals it and writes its sealed file. It prints the public half and the key_id, and never the secret.
func sealKey(args []string, stdout, stderr io.Writer) int {
	const command = "software seal-key"
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	settings := fs.String("settings", "", "the settings file of sealed keys (required)")
	name := fs.String("purpose", "", "the name of the key: an entry of the settings (required)")
	algorithm := fs.String("algorithm", "", "ES256, ES384, RS256, ECDH-P384 or ROOT (required)")
	out := fs.String("out", "", "the sealed file to write, which must not exist, or - for the standard output (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *settings == "" || *name == "" || *algorithm == "" || *out == "" || fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, command+": --settings, --purpose, --algorithm and --out are required")
		return 2
	}
	switch *algorithm {
	case purpose.ES256, purpose.ES384, purpose.RS256, purpose.ECDHP384, purpose.ROOT:
	default:
		_, _ = fmt.Fprintln(stderr, command+": --algorithm: ES256, ES384, RS256, ECDH-P384 or ROOT")
		return 2
	}
	fail := func(err error) int {
		_, _ = fmt.Fprintln(stderr, command+":", err)
		return 1
	}
	if err := absent(*out); err != nil {
		return fail(err)
	}
	sealer, err := sealed.NewSealer(*settings)
	if err != nil {
		return fail(err)
	}
	k, err := software.NewKey(*algorithm)
	if err != nil {
		return fail(err)
	}
	defer clear(k.Octets)
	var public []byte
	if *algorithm != purpose.ROOT {
		if public, err = publicHalf(k.Octets); err != nil {
			return fail(err)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	file, err := sealer.Seal(ctx, *name, *algorithm, k.Octets)
	if err != nil {
		return fail(err)
	}
	info, err := writeSealed(*out, file, stdout, stderr)
	if err != nil {
		return fail(err)
	}
	_, _ = fmt.Fprintf(info, "key_id: %s\n", k.KeyID)
	if *algorithm == purpose.ROOT {
		_, _ = fmt.Fprintf(info, "root version: %d\n", k.RootVersion)
	}
	_, _ = info.Write(public)
	return 0
}

// sealRootVersion opens the root that the settings name, adds a version, and seals the set into a new file. It needs the rights to open
// and to seal, so a person who keeps the keys runs it, never a running program.
func sealRootVersion(args []string, stdout, stderr io.Writer) int {
	const command = "software seal-root-version"
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	settings := fs.String("settings", "", "the settings file of sealed keys (required)")
	name := fs.String("purpose", "", "the name of the root: an entry of the settings (required)")
	out := fs.String("out", "", "the sealed file to write, which must not exist, or - for the standard output (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *settings == "" || *name == "" || *out == "" || fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, command+": --settings, --purpose and --out are required")
		return 2
	}
	fail := func(err error) int {
		_, _ = fmt.Fprintln(stderr, command+":", err)
		return 1
	}
	if err := absent(*out); err != nil {
		return fail(err)
	}
	decl := purpose.Declaration{Name: *name, Algorithm: purpose.ROOT, Operations: []purpose.Operation{purpose.Encrypt, purpose.Decrypt}}
	opener, err := sealed.New(sealed.Options{Settings: *settings, Purposes: []purpose.Declaration{decl}, Identify: software.Identify})
	if err != nil {
		return fail(err)
	}
	sealer, err := sealed.NewSealer(*settings)
	if err != nil {
		return fail(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	keys, err := opener.Open(ctx)
	if err != nil {
		return fail(err)
	}
	defer keys.Clear()
	root := keys[*name]
	next, err := software.NextRootVersion(software.Key{Octets: root.Octets, KeyID: root.KeyID, RootVersion: root.RootVersion})
	if err != nil {
		return fail(err)
	}
	defer clear(next.Octets)
	file, err := sealer.Seal(ctx, *name, purpose.ROOT, next.Octets)
	if err != nil {
		return fail(err)
	}
	info, err := writeSealed(*out, file, stdout, stderr)
	if err != nil {
		return fail(err)
	}
	_, _ = fmt.Fprintf(info, "key_id: %s\nroot version: %d\n", next.KeyID, next.RootVersion)
	return 0
}

// publicHalf is the SPKI of the private key of the PKCS#8 octets, in PEM.
func publicHalf(octets []byte) ([]byte, error) {
	parsed, err := x509.ParsePKCS8PrivateKey(octets)
	if err != nil {
		return nil, errors.New("the new key cannot be read")
	}
	signer, ok := parsed.(interface{ Public() crypto.PublicKey })
	if !ok {
		return nil, errors.New("the new key has no public half")
	}
	spki, err := x509.MarshalPKIXPublicKey(signer.Public())
	if err != nil {
		return nil, errors.New("the public half cannot be written")
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: spki}), nil
}

// errExists is a file that is there already: the old sealed file is the way back.
var errExists = errors.New("--out: the file exists, and a sealed file is never replaced")

// absent says, before any key is made, that --out can be a new file.
func absent(out string) error {
	if out == "-" {
		return nil
	}
	if _, err := os.Lstat(out); err == nil {
		return errExists
	}
	return nil
}

// writeSealed writes the sealed file, which is not secret, to a new file or to stdout, and returns where the lines about the key go:
// stdout, or stderr when stdout holds the sealed value.
func writeSealed(out string, file []byte, stdout, stderr io.Writer) (io.Writer, error) {
	if out == "-" {
		if _, err := stdout.Write(file); err != nil {
			return nil, errors.New("--out: the sealed value cannot be printed")
		}
		return stderr, nil
	}
	f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // the operator's flag; the sealed file is not secret
	if errors.Is(err, os.ErrExist) {
		return nil, errExists
	}
	if err != nil {
		return nil, fmt.Errorf("--out: %w", err)
	}
	_, err = f.Write(file)
	err = errors.Join(err, f.Sync(), f.Close())
	if err != nil {
		_ = os.Remove(out) // the file is this call's own
		return nil, fmt.Errorf("--out: %w", err)
	}
	return stdout, nil
}
