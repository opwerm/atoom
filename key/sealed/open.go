package sealed

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	"atoom.id/key/purpose"
)

// The waiting of record 0092, section 4.
const (
	firstDelay = time.Second
	maxDelay   = 30 * time.Second
	tryTimeout = 30 * time.Second
	logEvery   = 5 * time.Minute
)

// ErrMaxWait is the error of [Opener.Open] when the longest wait of the settings (maxWait) has passed.
var ErrMaxWait = errors.New("sealed: the keys did not open in the longest wait of the settings")

// Options are what an [Opener] needs.
type Options struct {
	// Settings is the path of the settings file (README). Relative paths in it start at its directory.
	Settings string
	// Purposes is the declaration of this process: it gets the keys of these names and no other. Each needs its entry in the settings.
	Purposes []purpose.Declaration
	// Identify says what an opened value is: the key_id of a key of the algorithm in the form of the driver that will hold it, and for a
	// root its newest version. An error means that it is not such a key. For the software driver it is software.Identify of
	// atoom.id/key/software. Required.
	Identify func(algorithm string, octets []byte) (keyID string, rootVersion uint32, err error)
	// Logger receives the lines of the wait; nil is slog.Default().
	Logger *slog.Logger

	clock      clock         // the tests' clock
	tryTimeout time.Duration // the tests' time of one call
}

// Key is one opened key.
type Key struct {
	// Octets is the secret, in the form of the driver that holds it.
	Octets []byte `json:"-"`
	// KeyID is the key_id of the key, the one that the settings expect. Not secret.
	KeyID string
	// RootVersion is the newest version of a root key set, and 0 for every other key.
	RootVersion uint32
}

// Format prints the KeyID, whatever the verb is.
func (k Key) Format(f fmt.State, _ rune) { _, _ = fmt.Fprintf(f, "key %q", k.KeyID) }

// Keys are the opened keys, by the names of the declaration.
type Keys map[string]Key

// Clear overwrites the octets of every key. The host calls it once its driver has its own copy.
func (k Keys) Clear() {
	for _, key := range k {
		clear(key.Octets)
	}
}

// State says how the opening stands, for a health page. A program that is not Open is alive and not ready: a liveness check that
// restarts it gains nothing.
type State struct {
	// Open is true once the keys are open.
	Open bool
	// Since is when the wait began; zero before [Opener.Open].
	Since time.Time
	// Tries is how many calls were made.
	Tries int
	// Code and Reason are of the last call that failed: a Connect code such as "unavailable" and a word such as "keys", "tls" or
	// "token_file". For a value that is not the expected key the Code is empty and the Reason is "form", "key_id" or "root_version".
	Code, Reason string
}

// Opener opens the sealed keys of a process.
type Opener struct {
	o       Options
	names   []string // of the declaration, in the order of the items
	algs    []string
	want    []keySettings
	maxWait time.Duration
	request *sealv1alpha1.OpenRequest
	http    *http.Client
	client  sealv1alpha1connect.SealServiceClient

	mu    sync.Mutex
	state State
}

// New reads the settings file and the sealed files, and checks all that can be checked before the service is asked. It sends nothing.
// Its errors stop a start: they name a setting or a key, never a path or a value.
func New(o Options) (*Opener, error) {
	if o.Identify == nil {
		return nil, errors.New("sealed: Options.Identify is required")
	}
	if o.clock == nil {
		o.clock = systemClock{}
	}
	if o.tryTimeout == 0 {
		o.tryTimeout = tryTimeout
	}
	set, err := purpose.New(o.Purposes)
	if err != nil {
		return nil, err
	}
	declared := set.List()
	if len(declared) == 0 || len(declared) > maxKeys {
		return nil, fmt.Errorf("sealed: %d keys declared: 1 to %d can be opened at a start", len(declared), maxKeys)
	}
	s, err := readSettings(o.Settings)
	if err != nil {
		return nil, err
	}
	p := &Opener{o: o, maxWait: s.maxWait, request: &sealv1alpha1.OpenRequest{}}
	scopes := map[string]string{}
	for _, d := range declared {
		k, ok := s.Keys[d.Name]
		bad := func(what string) (*Opener, error) {
			return nil, fmt.Errorf("sealed: the settings file: key %q: %s", d.Name, what)
		}
		root := d.Algorithm == purpose.ROOT
		switch {
		case !ok:
			return bad("no entry; a missing key is never made")
		case !scopeForm.MatchString(k.Scope):
			return bad("scope: 1 to 128 of A-Z, a-z, 0-9, '.', '_' and '-' are needed")
		case scopes[k.Scope] != "":
			return bad("scope: another key has it, and each key has a scope of its own")
		case k.File == "":
			return bad("file is missing")
		case k.KeyID == "":
			return bad("keyId is missing")
		case root && k.RootVersion == 0:
			return bad("rootVersion is missing")
		case !root && k.RootVersion != 0:
			return bad("rootVersion is for a root only")
		}
		scopes[k.Scope] = d.Name
		v, err := s.sealedFile(d.Name, d.Algorithm)
		if err != nil {
			return nil, err
		}
		p.names, p.algs, p.want = append(p.names, d.Name), append(p.algs, d.Algorithm), append(p.want, k)
		p.request.Items = append(p.request.Items, &sealv1alpha1.OpenItem{Purpose: v.Purpose, Scope: v.Scope, Address: v.Address, Envelope: v.Envelope})
	}
	if n := proto.Size(p.request); n > s.Service.MaxRequestBytes {
		return nil, fmt.Errorf("sealed: the request for %d keys is %d bytes, over service.maxRequestBytes (%d)", len(p.names), n, s.Service.MaxRequestBytes)
	}
	if p.http, p.client, err = dial(s); err != nil {
		return nil, err
	}
	return p, nil
}

// State says how the opening stands. It may be called at any time, from any goroutine.
func (p *Opener) State() State {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state
}

func (p *Opener) set(change func(*State)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change(&p.state)
}

// Open asks the service for all keys in one call and returns them, or none. While the service is away, locked, not ready or does not
// take the token, it waits and asks again, for ever unless the settings set maxWait. It stops with an error when the service refuses,
// when a value is not the key that the settings expect, and when ctx ends. No goroutine or timer of it outlives the call. It is not
// for two goroutines at once.
func (p *Opener) Open(ctx context.Context) (Keys, error) {
	log := p.o.Logger
	if log == nil {
		log = slog.Default()
	}
	clock := p.o.clock
	start := clock.Now()
	p.set(func(s *State) { *s = State{Since: start} })
	defer p.http.CloseIdleConnections()

	var said struct {
		at           time.Time
		code, reason string
		last         connect.Code // of the call before
	}
	delay := firstDelay
	for tries := 1; ; tries++ {
		timeout, cut := p.o.tryTimeout, false
		if p.maxWait > 0 {
			// The last try of a job comes at the end of its longest wait, and gets a second.
			if left := max(p.maxWait-clock.Now().Sub(start), time.Second); left < timeout {
				timeout, cut = left, true
			}
		}
		tctx, cancel := context.WithTimeout(ctx, timeout)
		res, err := p.client.Open(tctx, connect.NewRequest(p.request))
		cancel()
		if err == nil {
			keys, err := p.expected(res.Msg.GetPlaintexts(), tries)
			if err != nil {
				return nil, err
			}
			p.set(func(s *State) { s.Open, s.Tries, s.Code, s.Reason = true, tries, "", "" })
			log.Info("sealed keys: the keys are open", "keys", len(keys), "after", clock.Now().Sub(start).Round(time.Millisecond), "tries", tries)
			return keys, nil
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("sealed: stopped while the keys were not open: %w", ctx.Err())
		}
		code, reason, later := outcome(err)
		if cut && tries > 1 && code == connect.CodeDeadlineExceeded {
			// The longest wait cut the call short: what kept the keys closed is what the call before it said.
			return nil, fmt.Errorf("%w: %d tries, the last answered %s", ErrMaxWait, tries-1, failure(said.last, p.State().Reason))
		}
		p.set(func(s *State) { s.Tries, s.Code, s.Reason = tries, code.String(), reason })
		if !later {
			// The refusal does not say which item failed, so all that were asked for are named.
			return nil, fmt.Errorf("sealed: the key service refuses to open the keys (%s); asked for: %s", failure(code, reason), strings.Join(p.names, ", "))
		}
		said.last = code
		now := clock.Now()
		if tries == 1 || code.String() != said.code || reason != said.reason || now.Sub(said.at) >= logEvery {
			log.Warn("sealed keys: waiting for the key service", "since", start.UTC().Format(time.RFC3339), "tries", tries, "code", code.String(), "reason", reason)
			said.at, said.code, said.reason = now, code.String(), reason
		}
		// Up to a fifth less than the delay, so that programs that started together do not ask together for ever.
		wait := delay - rand.N(delay/5) //nolint:gosec // jitter, not a secret
		if p.maxWait > 0 {
			left := p.maxWait - now.Sub(start)
			if left <= 0 {
				return nil, fmt.Errorf("%w: %d tries, the last %s", ErrMaxWait, tries, failure(code, reason))
			}
			wait = min(wait, left)
		}
		if err := clock.Sleep(ctx, wait); err != nil {
			return nil, fmt.Errorf("sealed: stopped while the keys were not open: %w", err)
		}
		delay = min(2*delay, maxDelay)
	}
}

// expected takes the values of the answer as the keys, when each one is the key that the settings expect, and clears all of them when
// one is not.
func (p *Opener) expected(values [][]byte, tries int) (Keys, error) {
	stop := func(reason, format string, args ...any) (Keys, error) {
		for _, v := range values {
			clear(v)
		}
		p.set(func(s *State) { s.Tries, s.Code, s.Reason = tries, "", reason })
		return nil, fmt.Errorf("sealed: "+format, args...)
	}
	if len(values) != len(p.names) {
		return stop("form", "the service answered with %d values for %d keys", len(values), len(p.names))
	}
	keys := Keys{}
	for i, name := range p.names {
		id, version, err := p.o.Identify(p.algs[i], values[i])
		switch {
		case err != nil:
			// The error of Identify is not repeated: it is the host's, and it had the secret.
			return stop("form", "the value of key %q is not a key of its algorithm in the expected form", name)
		case id != p.want[i].KeyID:
			return stop("key_id", "the value of key %q is another key than the settings expect: its key_id differs", name)
		case version != p.want[i].RootVersion:
			return stop("root_version", "the newest version of key %q is %d, and the settings expect %d", name, version, p.want[i].RootVersion)
		}
		keys[name] = Key{Octets: values[i], KeyID: id, RootVersion: version}
	}
	return keys, nil
}

// clock is the time of the wait, so that the tests do not wait.
type clock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func (systemClock) Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
