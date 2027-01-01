// Package service is the key-service key driver of atoom: the root layer of the key port, atoom.key.v1alpha1, over a remote service
// that offers the seal contract, atoom.seal.v1alpha1 (record 0083, way A). The Go module is atoom.id/key/service.
//
// The library is the Connect handler and the logic behind it: New takes the addresses, the sign-in and the host's declaration and
// returns a Service that a program mounts in-process, on a server of its own (Handler), or on a server that the host provides (Run). The
// program is cmd/service. Of the block that serves the contract the driver requires the generated client alone.
//
// What it maps. Encrypt is Seal and Decrypt is Open, with the five fields of the encryption context as the address. GenerateDataKey and
// GenerateDataKeyPairWithoutPlaintext make the key in this process and Seal it. A blob is the service's envelope. The data key that seals
// lives in the service and never comes here; the key material that is sealed or opened passes through this process.
//
// What it does not offer, and says so. The service has no signing and no wrapping key behind this contract's two calls, so a declaration
// takes ROOT purposes only, Capabilities lists ROOT only, and Sign, Ecdh and PublicKey are refused.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"sync"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/codec"
	keyv1alpha1connect "atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/purpose"
)

// The defaults of Options.
const (
	// DefaultMaxCalls is the most calls to the service at once: under the 10 that a service may allow each caller.
	DefaultMaxCalls = 8
	// DefaultTryTimeout is the longest one call to one address may take before the next address is asked.
	DefaultTryTimeout = 5 * time.Second
	// DefaultMaxBatch is the most opens that are gathered into one call.
	DefaultMaxBatch = 16
)

// ErrUnavailable is wrapped by the error of Check and of Run when no address could serve: none was reached, or each that was said it
// is locked, not ready or asked too much. A host may try again. Every other error is a wrong setting or a missing right, which a new
// try does not mend.
var ErrUnavailable = errors.New("service: the key service is away")

var (
	// servicePurposePattern is a purpose name of the seal block.
	servicePurposePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$`)
	// scopePattern is a scope of the seal block.
	scopePattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
)

// Target is where the blobs of one root purpose are sealed in the service.
type Target struct {
	// Purpose is the seal purpose of the service; empty is Options.SealPurpose.
	Purpose string `json:"purpose,omitempty"`
	// Scope is the scope of that purpose, which names the data key; empty is Options.ScopePrefix and the root's name.
	Scope string `json:"scope,omitempty"`
}

// Options are what the driver needs.
type Options struct {
	// Addresses are the addresses of the one service, asked in this order: "host:port" or "https://host:port" with TLS, and without
	// TLS only "http://IP:port" of a loopback address or "unix:/path". Required, and each once.
	Addresses []string
	// ServerName is the name the server's certificate must carry when it is not the host of the address.
	ServerName string
	// CAFile is the PEM file of the authorities of the server's certificate. Required with TLS. It is read again when it changes.
	CAFile string
	// TokenFile is the file of a bearer token, read again at each call.
	TokenFile string
	// CertFile and KeyFile are the client's certificate and key, read again when they change. TLS only.
	CertFile, KeyFile string

	// SealPurpose is the seal purpose of the service for every root that names none of its own. Required unless Targets names one for
	// each.
	SealPurpose string
	// ScopePrefix is put before a root's name to make its scope.
	ScopePrefix string
	// Targets give a root a seal purpose or a scope of its own. Only a declared purpose may be named, and no two purposes share a
	// purpose and scope.
	Targets map[string]Target
	// Purposes are the purposes the host declares (key/purpose). Required, and each a ROOT.
	Purposes []purpose.Declaration
	// Proofs names, for a root that decrypts and does not encrypt, the file of a blob that Proof made of the same root. Check opens it,
	// which shows that the service, its data key and the settings are the ones the blob was made with.
	Proofs map[string]string

	// MaxCalls is the most calls to the service at once; 0 is DefaultMaxCalls.
	MaxCalls int
	// MaxBatch is the most opens that are gathered into one call, 1 to 64; 0 is DefaultMaxBatch. Open is all or none: an item that
	// is refused costs the others of its call more calls, about twice the number of times the call can be halved.
	MaxBatch int
	// TryTimeout is the longest one call to one address may take; 0 is DefaultTryTimeout. A caller with a deadline and several
	// addresses gives every try but that of the last address at most three quarters of the time it has left.
	TryTimeout time.Duration
	// Caller names the caller of a call for the journal line of a refusal; none when nil. The host knows its callers.
	Caller func(context.Context) string
	// Logger receives every line the driver writes. nil means slog.Default(), read at each line. No line of the driver holds a
	// token, a value, an address or a path: an address is named by its number in the list, from 0. Package socket, which holds the
	// TLS connections, writes to slog.Default() when a CA file or a client certificate cannot be read again, with the file's path.
	Logger *slog.Logger
}

// Host is what a program that runs the driver provides.
type Host struct {
	// Serve serves the handler of the key-store service on the host's own listener until ctx ends, and returns nil when it ends so.
	Serve func(ctx context.Context, path string, h http.Handler) error
	// HandlerOptions are the Connect options of the handler: the read limit, the interceptors of the host.
	HandlerOptions []connect.HandlerOption
}

// Service implements the key-store port over a service of the seal contract.
type Service struct {
	keyv1alpha1connect.UnimplementedKeyStoreServiceHandler
	purposes *purpose.Set
	targets  map[string]Target // by purpose, both members set
	proofs   map[string]string
	caller   func(context.Context) string
	logger   *slog.Logger
	signIn   string // how the driver signs in, for the error of a check

	backends   []*backend
	maxBatch   int
	tryTimeout time.Duration
	slots      chan struct{} // one for each call that may be out
	sleep      func(context.Context, time.Duration) error
	clock      func() time.Time // the time that the waits after "too many" are counted by; a test has its own, else nil
	token      tokenLook
	calls      *tally // what was sent, for the log

	// mu guards the three below. It is never held across a call.
	mu      sync.Mutex
	current int        // the address in use
	pending []*openJob // the opens that wait for a slot
	drains  int        // the goroutines that send what waits, at most cap(slots)
}

// New returns the service. It reads the CA file and the client certificate and calls nothing: Check, or the first call, does.
func New(opts Options) (*Service, error) {
	set, err := purpose.New(opts.Purposes)
	if err != nil {
		return nil, err
	}
	for _, d := range set.List() {
		if d.Algorithm != purpose.ROOT {
			return nil, fmt.Errorf("service: the purpose %q is not a ROOT, and a key service of this kind has no signing and no wrapping key: keep it on another driver", d.Name)
		}
	}
	targets, err := targetsOf(set, opts)
	if err != nil {
		return nil, err
	}
	for name := range opts.Proofs {
		d, ok := set.Lookup(name)
		if !ok || !d.Allows(purpose.Decrypt) || maySeal(d) {
			return nil, fmt.Errorf("service: Options.Proofs names %q, which is not a root that decrypts and does not encrypt", name)
		}
	}
	if opts.MaxCalls < 0 || opts.TryTimeout < 0 {
		return nil, errors.New("service: the most calls and the time of a try are not negative")
	}
	if opts.MaxBatch < 0 || opts.MaxBatch > maxItems {
		return nil, errors.New("service: a gathered call holds 1 to 64 opens")
	}
	if opts.MaxBatch == 0 {
		opts.MaxBatch = DefaultMaxBatch
	}
	if opts.MaxCalls == 0 {
		opts.MaxCalls = DefaultMaxCalls
	}
	if opts.TryTimeout == 0 {
		opts.TryTimeout = DefaultTryTimeout
	}
	calls := &tally{now: time.Now}
	backends, err := dial(opts, calls)
	if err != nil {
		return nil, err
	}
	s := &Service{
		purposes: set, targets: targets, proofs: opts.Proofs, caller: opts.Caller, logger: opts.Logger,
		signIn: signInOf(opts), backends: backends, maxBatch: opts.MaxBatch, tryTimeout: opts.TryTimeout,
		slots: make(chan struct{}, opts.MaxCalls), sleep: sleep, token: tokenLook{file: opts.TokenFile}, calls: calls,
	}
	calls.logger = s.log
	return s, nil
}

// targetsOf is the seal purpose and scope of each declared root.
func targetsOf(set *purpose.Set, opts Options) (map[string]Target, error) {
	for name := range opts.Targets {
		if _, ok := set.Lookup(name); !ok {
			return nil, fmt.Errorf("service: Options.Targets names %q, which the host did not declare", name)
		}
	}
	out := make(map[string]Target, set.Len())
	used := map[Target]bool{}
	for _, d := range set.List() {
		t := opts.Targets[d.Name]
		if t.Purpose == "" {
			t.Purpose = opts.SealPurpose
		}
		if t.Scope == "" {
			t.Scope = opts.ScopePrefix + d.Name
		}
		if !servicePurposePattern.MatchString(t.Purpose) {
			return nil, fmt.Errorf("service: the purpose %q has no seal purpose of the service, or one that is not a purpose name", d.Name)
		}
		if t.Scope == "-" || !scopePattern.MatchString(t.Scope) {
			return nil, fmt.Errorf("service: the purpose %q has a scope that is not 1 to 128 of letters, digits, '.', '_' and '-'", d.Name)
		}
		if used[t] {
			return nil, fmt.Errorf("service: the purpose %q shares its seal purpose and scope with another", d.Name)
		}
		used[t] = true
		out[d.Name] = t
	}
	return out, nil
}

// Handler returns the Connect handler of the key-store service, to mount on a server or an in-memory transport.
func (s *Service) Handler(opts ...connect.HandlerOption) (string, http.Handler) {
	return keyv1alpha1connect.NewKeyStoreServiceHandler(s, codec.CoreHandlerOptions(opts...)...)
}

// Run checks the roots and serves the key-store port on the host's server until ctx ends.
func Run(ctx context.Context, opts Options, host Host) error {
	if host.Serve == nil {
		return errors.New("service: the host has no Serve")
	}
	svc, err := New(opts)
	if err != nil {
		return err
	}
	defer svc.Close()
	if err := svc.Check(ctx); err != nil {
		return err
	}
	svc.log().Info("key-service driver starting", "purposes", svc.purposes.Names())
	path, h := svc.Handler(host.HandlerOptions...)
	return host.Serve(ctx, path, h)
}

// Close writes the count of the calls that is open and closes the idle connections to the service.
func (s *Service) Close() {
	s.calls.flush()
	for _, b := range s.backends {
		b.close()
	}
}

// log is the logger of the driver: the host's Options.Logger, or slog.Default() read now when the host gave none.
func (s *Service) log() *slog.Logger {
	if s.logger != nil {
		return s.logger
	}
	return slog.Default()
}

// BringsKeyMaterial says whether the declaration lets a call carry key material in the clear through the process that runs the driver: a
// ROOT purpose that allows decrypt or encrypt. A process that runs such a declaration hardens itself before it makes the driver (records
// 0049 and 0055).
func BringsKeyMaterial(decls []purpose.Declaration) bool {
	for _, d := range decls {
		if d.Algorithm == purpose.ROOT && (d.Allows(purpose.Decrypt) || maySeal(d)) {
			return true
		}
	}
	return false
}

// maySeal says whether the declaration lets the driver seal under the root: encrypt, or data_key, whose data keys it seals.
func maySeal(d purpose.Declaration) bool {
	return d.Allows(purpose.Encrypt) || d.Allows(purpose.DataKey)
}
