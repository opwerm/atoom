// Package openbao is the OpenBao key driver of atoom: the key port, atoom.key.v1alpha1, served over keys that live in the Transit
// secrets engine of OpenBao and never leave it. The Go module is atoom.id/key/openbao.
//
// The library is the Connect handler and the logic behind it: New takes the address, the sign-in and the host's declaration and returns a
// Service that a program mounts in-process, on a server of its own (Handler), or on a server that the host provides (Run). The program is
// cmd/openbao. The driver speaks OpenBao's HTTP API with the standard library; it takes no client module.
//
// What it maps. A purpose is a name that the host declares (Options.Purposes: its algorithm ES256, ES384, RS256 or ROOT, and the
// operations it allows) and a Transit key, <mount>/<prefix><purpose>, or a name that the host gives for it (Options.KeyNames). Sign is
// Transit sign of a digest that the caller made (prehashed). PublicKey is read from the key. Encrypt and Decrypt are Transit encrypt and
// decrypt with the request's context as associated data, and GenerateDataKey is Transit datakey with the same. A signing key has
// versions: the driver signs with the version that was the newest when it first read the key, so that a rotation takes a restart.
//
// The driver never creates, changes, rotates, exports or deletes a key, and needs no right to. At the start (Check) it holds every
// declared key to its algorithm, and refuses one that may be exported or backed up in plaintext.
//
// What it does not offer, and says so. Transit has no key agreement, so a declaration with ECDH-P384 is refused and Capabilities does not
// list it. A seal block with wrapped data keys needs a key that agrees, so such a host keeps that purpose on another driver
// (atoom.id/key/route); a seal block with data keys under the root needs a root only.
// Transit has no data key pair either: GenerateDataKeyPairWithoutPlaintext makes the pair in this process and encrypts the private key,
// which record 0048 names for a driver without a call of its own. OpenBao cannot attest where a key was born, so Attest and
// VerifyAttestation answer unimplemented.
package openbao

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/codec"
	keyv1alpha1connect "atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/purpose"
)

// The defaults of Options.
const (
	// DefaultMount is the path at which the Transit engine is mounted.
	DefaultMount = "transit"
	// DefaultKeyPrefix is put before a purpose to name its key: atoom-<purpose>.
	DefaultKeyPrefix = "atoom-"
	// DefaultAuthMount is the path of the auth method that takes Options.JWTFile.
	DefaultAuthMount = "kubernetes"
	// DefaultTimeout is the longest one request to OpenBao may take.
	DefaultTimeout = 10 * time.Second
)

var (
	// namePattern is what a Transit key name may hold (OpenBao's GenericNameRegex), and one part of a mount path or a role.
	namePattern = regexp.MustCompile(`^[A-Za-z0-9_]([A-Za-z0-9_.-]*[A-Za-z0-9_])?$`)
	// prefixPattern is what a key prefix may hold: it begins a name.
	prefixPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
)

// Options are what the driver needs.
type Options struct {
	// Address is the address of OpenBao, https://host:port. Plain http is taken for a loopback IP address only. Required.
	Address string
	// CAFile is a PEM file of the certificate authorities that the server's certificate is checked against; empty is the system's.
	CAFile string
	// Mount is the path at which the Transit engine is mounted; empty is DefaultMount.
	Mount string
	// KeyPrefix is put before a purpose to name its Transit key; empty is DefaultKeyPrefix. One engine can hold several installations,
	// each under a prefix of its own.
	KeyPrefix string
	// KeyNames names the Transit key of a purpose and wins over the prefix. Only a declared purpose may be named, and only two ROOT
	// purposes may share a key.
	KeyNames map[string]string
	// Purposes are the purposes the host declares, each with its algorithm and its operations (key/purpose). Required. ECDH-P384 is
	// refused: Transit has no key agreement.
	Purposes []purpose.Declaration

	// TokenFile is the file of an OpenBao token, one line, read again at each request, so that an agent may renew it. Exactly one of
	// TokenFile and JWTFile is set.
	TokenFile string
	// JWTFile is the file of a JSON Web Token with which the driver logs in: the service account token of a Kubernetes pod, or a token of
	// another issuer. Role is required with it.
	JWTFile string
	// Role is the role of the login.
	Role string
	// AuthMount is the path of the auth method of the login, a Kubernetes or a JWT method; empty is DefaultAuthMount.
	AuthMount string

	// Timeout is the longest one request to OpenBao may take; 0 is DefaultTimeout.
	Timeout time.Duration
	// Caller names the caller of a call for the journal line of a refusal; none when nil. The host knows its callers.
	Caller func(context.Context) string
	// Logger receives every line the driver writes. nil means slog.Default(), read at each line; the host decides where the lines go,
	// or that they go nowhere. No line holds a token, a value, an address or a path.
	Logger *slog.Logger
}

// Host is what a program that runs the driver provides.
type Host struct {
	// Serve serves the handler of the key-store service on the host's own listener until ctx ends, and returns nil when it ends so.
	Serve func(ctx context.Context, path string, h http.Handler) error
	// HandlerOptions are the Connect options of the handler: the read limit, the interceptors of the host.
	HandlerOptions []connect.HandlerOption
}

// Service implements the key-store port over OpenBao's Transit engine.
type Service struct {
	keyv1alpha1connect.UnimplementedKeyStoreServiceHandler
	bao      *client
	purposes *purpose.Set
	mount    string
	names    map[string]string // by purpose
	caller   func(context.Context) string
	logger   *slog.Logger

	// mu guards keys and nothing else. It is never held across a request to OpenBao.
	mu   sync.Mutex
	keys map[string]*key // by purpose; what was read once is kept
}

// New returns the service. It reads the CA file and calls nothing: Check, or the first call that needs a key, reads it from OpenBao.
func New(opts Options) (*Service, error) {
	set, err := purpose.New(opts.Purposes)
	if err != nil {
		return nil, err
	}
	for _, d := range set.List() {
		if d.Algorithm == purpose.ECDHP384 {
			return nil, fmt.Errorf("openbao: the purpose %q is ECDH-P384, and Transit has no key agreement: keep it on another driver", d.Name)
		}
	}
	mount := opts.Mount
	if mount == "" {
		mount = DefaultMount
	}
	if !validPath(mount) {
		return nil, errors.New("openbao: the mount is not a path of names")
	}
	names, err := keyNames(set, opts.KeyPrefix, opts.KeyNames)
	if err != nil {
		return nil, err
	}
	bao, err := newClient(opts)
	if err != nil {
		return nil, err
	}
	return &Service{bao: bao, purposes: set, mount: mount, names: names, caller: opts.Caller, logger: opts.Logger, keys: map[string]*key{}}, nil
}

// keyNames is the Transit key of each declared purpose: the host's name for it, or the prefix and the purpose.
func keyNames(set *purpose.Set, prefix string, given map[string]string) (map[string]string, error) {
	if prefix == "" {
		prefix = DefaultKeyPrefix
	}
	if !prefixPattern.MatchString(prefix) || len(prefix) > 128 {
		return nil, errors.New("openbao: the key prefix may hold letters, digits, '_', '-' and '.', and begins with a letter, a digit or '_'")
	}
	for name, k := range given {
		if _, ok := set.Lookup(name); !ok {
			return nil, fmt.Errorf("openbao: Options.KeyNames names %q, which the host did not declare", name)
		}
		if len(k) > 256 || !namePattern.MatchString(k) {
			return nil, fmt.Errorf("openbao: Options.KeyNames gives the purpose %q what is not a key name", name)
		}
	}
	names := make(map[string]string, set.Len())
	used := map[string]string{} // the algorithm of the first purpose of each key
	for _, d := range set.List() {
		k := given[d.Name]
		if k == "" {
			k = prefix + d.Name
		}
		// Two roots may name one key: the root of the pairs and the root of the data keys can be one (record 0099). No other purposes share.
		if first, ok := used[k]; ok && (first != purpose.ROOT || d.Algorithm != purpose.ROOT) {
			return nil, fmt.Errorf("openbao: the purpose %q shares its key with another, which only two ROOT purposes may", d.Name)
		}
		used[k] = d.Algorithm
		names[d.Name] = k
	}
	return names, nil
}

// validPath says whether p is names joined by "/": what may stand in the path of a request as it is.
func validPath(p string) bool {
	for part := range strings.SplitSeq(p, "/") {
		if !namePattern.MatchString(part) {
			return false
		}
	}
	return true
}

// newClient checks the address and the sign-in and returns the client of OpenBao's HTTP API.
func newClient(opts Options) (*client, error) {
	u, err := url.Parse(opts.Address)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" {
		return nil, errors.New("openbao: the address is not https://host:port")
	}
	if ip := net.ParseIP(u.Hostname()); u.Scheme != "https" && (u.Scheme != "http" || ip == nil || !ip.IsLoopback()) {
		return nil, errors.New("openbao: the address is not https; http is taken for a loopback IP address only")
	}
	if (opts.TokenFile == "") == (opts.JWTFile == "") {
		return nil, errors.New("openbao: exactly one of a token file and a JWT file is required")
	}
	c := &client{base: u.Scheme + "://" + u.Host + "/v1/", tokenFile: opts.TokenFile, jwtFile: opts.JWTFile, timeout: opts.Timeout, now: time.Now}
	if c.timeout <= 0 {
		c.timeout = DefaultTimeout
	}
	if opts.JWTFile != "" {
		c.authMount, c.role = opts.AuthMount, opts.Role
		if c.authMount == "" {
			c.authMount = DefaultAuthMount
		}
		if !validPath(c.authMount) || !namePattern.MatchString(c.role) {
			return nil, errors.New("openbao: a login takes a role and the path of an auth method, both names")
		}
	} else if opts.Role != "" || opts.AuthMount != "" {
		return nil, errors.New("openbao: a role and an auth method go with a JWT file, not with a token file")
	}
	transport := &http.Transport{
		// No proxy of the environment: the address is the one that was given, and the requests hold a token and key material.
		Proxy:               nil,
		ForceAttemptHTTP2:   true,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
	}
	if opts.CAFile != "" {
		pem, err := os.ReadFile(opts.CAFile)
		pool := x509.NewCertPool()
		if err != nil || !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("openbao: the CA file holds no certificate that can be read")
		}
		transport.TLSClientConfig.RootCAs = pool
	}
	c.http = &http.Client{
		Transport: transport,
		// A redirect would carry the token to an address that was not given.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return c, nil
}

// Handler returns the Connect handler of the key-store service, to mount on a server or an in-memory transport.
func (s *Service) Handler(opts ...connect.HandlerOption) (string, http.Handler) {
	return keyv1alpha1connect.NewKeyStoreServiceHandler(s, codec.CoreHandlerOptions(opts...)...)
}

// Check reads the key of every declared purpose and holds it to its declaration: it exists, has the type of the algorithm, may not be
// exported or backed up in plaintext, and was made by OpenBao. A program calls it before it serves. It needs the right to read the keys
// and no other.
func (s *Service) Check(ctx context.Context) error {
	for _, d := range s.purposes.List() {
		if _, err := s.load(ctx, d.Name); err != nil {
			return fmt.Errorf("openbao: the key of the purpose %q: %s", d.Name, describe(err))
		}
	}
	return nil
}

// Run checks the keys and serves the key-store port on the host's server until ctx ends.
func Run(ctx context.Context, opts Options, host Host) error {
	if host.Serve == nil {
		return errors.New("openbao: the host has no Serve")
	}
	svc, err := New(opts)
	if err != nil {
		return err
	}
	if err := svc.Check(ctx); err != nil {
		return err
	}
	svc.log().Info("openbao key driver starting", "purposes", svc.purposes.Names())
	path, h := svc.Handler(host.HandlerOptions...)
	return host.Serve(ctx, path, h)
}

// log is the logger of the driver: the host's Options.Logger, or slog.Default() read now when the host gave none.
func (s *Service) log() *slog.Logger {
	if s.logger != nil {
		return s.logger
	}
	return slog.Default()
}

// BringsKeyMaterial says whether the declaration lets a call carry key material in the clear through the process that runs the driver: a
// ROOT purpose that allows decrypt, encrypt or data_key. A signature is not a secret, so a declaration of signing keys only brings none. A process
// that runs such a declaration hardens itself before it makes the driver (records 0049 and 0055).
func BringsKeyMaterial(decls []purpose.Declaration) bool {
	for _, d := range decls {
		if d.Algorithm == purpose.ROOT && (d.Allows(purpose.Decrypt) || d.Allows(purpose.Encrypt) || d.Allows(purpose.DataKey)) {
			return true
		}
	}
	return false
}
