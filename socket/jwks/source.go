package jwks

import (
	"context"
	"net/url"
	"sync"
	"time"

	"atoom.id/common/age"
)

// source is the key set of one issuer: fetched in the background, refetched for an unknown kid at most once per floor by one fetch that
// every waiting request shares, and kept for the keep-last-good window when a refresh fails. A request that finds the set older than its
// refresh interval starts the refresh and is answered from the set; one that finds it older than twice the interval waits for the
// refresh, at most dueWait, and a fetch that brought no new set then is tried once more at once. A static source never fetches and never
// goes stale.
//
// Ages are those of package age: the loop's timer and the monotonic clock stand still in a frozen process (AWS Lambda), and the
// requests after it must not be answered from the old set.
type source struct {
	v       *Verifier
	cfg     Issuer
	srcHost string
	static  bool

	mu           sync.Mutex
	keys         map[string][]key // by kid
	fetched      time.Time        // when the keys were fetched (v.now)
	inflight     chan struct{}
	lastKidFetch time.Time
	lastAttempt  time.Time     // when the last fetch started (v.now)
	lastErr      string        // why the last fetch failed; "" after a good one
	next         time.Duration // when the loop fetches again
	every        time.Duration // the refresh interval of the set that is held
	round        chan struct{} // closed when the wait that requests share for a set past twice its interval is over
	gaveUp       time.Time     // when such a wait last ended after staleRetry or more without a new set
	backoff      time.Duration // the pause after the last try for a set past twice its interval; 0 after a good fetch
}

const (
	// dueWait is the longest a request with a usable set waits for a refresh. It is shorter than FetchTimeout.
	dueWait = 2 * time.Second
	// staleRetry is the first pause between two tries while a usable set is older than twice its refresh interval. It doubles after
	// each try that brought no set, up to RetryEvery.
	staleRetry = time.Second
)

func newSource(v *Verifier, cfg Issuer) (*source, error) {
	s := &source{v: v, cfg: cfg, next: RefreshEvery, every: RefreshEvery}
	if len(cfg.StaticKeys) > 0 {
		keys, err := parseKeySet(cfg.StaticKeys)
		if err != nil {
			return nil, errorf("the static keys of issuer %q: %v", cfg.Name, err)
		}
		s.static, s.keys = true, keys
		return s, nil
	}
	src := cfg.JWKSURI
	if src == "" {
		src = cfg.Name
	}
	u, err := url.Parse(src)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		if cfg.JWKSURI == "" {
			return nil, errorf("issuer %q: without a key-set URL the issuer is an https URL (its discovery document)", cfg.Name)
		}
		return nil, errorf("issuer %q: the key-set URL is an https URL", cfg.Name)
	}
	s.srcHost = u.Host
	if cfg.CAFile != "" {
		if _, err := rootsOf(cfg.CAFile); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// ready reports whether the source holds a key set recent enough to verify with.
func (s *source) ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.freshLocked()
}

func (s *source) freshLocked() bool {
	if s.static {
		return true
	}
	return s.keys != nil && age.Of(s.v.o.Now(), s.fetched) <= s.v.o.KeepLastGood
}

// olderLocked reports whether the set that is held was fetched at least d ago. s.mu is held.
func (s *source) olderLocked(d time.Duration) bool {
	return !s.static && age.Of(s.v.o.Now(), s.fetched) >= d
}

// roundLocked returns the wait that a request joins when the set is past twice its refresh interval, or nil when it is not to wait:
// there is no fetch to wait for, or a wait that took staleRetry or more ended without a new set less than RetryEvery ago. A wait that
// failed sooner costs the next requests little, and they wait again. fetch is the fetch in flight. s.mu is held.
func (s *source) roundLocked(fetch chan struct{}) chan struct{} {
	if s.round != nil {
		return s.round
	}
	if fetch == nil || age.Of(s.v.o.Now(), s.gaveUp) < RetryEvery {
		return nil
	}
	round := make(chan struct{})
	s.round = round
	// Only the first try after a good fetch or after a freeze has a second one at once.
	again := s.backoff <= staleRetry
	go func() {
		began := time.Now()
		limit := time.NewTimer(dueWait)
		defer limit.Stop()
		for fetch != nil {
			select {
			case <-limit.C:
				fetch = nil
			case <-fetch:
				s.mu.Lock()
				fetch = nil
				// One more try at once: the fetch failed, as one may on the first use of the network after a freeze, or it began
				// before the freeze and brought a set that is old already. Each fetch makes a new connection.
				if again && s.olderLocked(2*s.every) {
					again = false
					if fetch = s.inflight; fetch == nil {
						fetch = s.startFetchLocked(s.v.ctx)
					}
				}
				s.mu.Unlock()
			}
		}
		s.mu.Lock()
		if s.olderLocked(2*s.every) && time.Since(began) >= staleRetry {
			s.gaveUp = s.v.o.Now()
		}
		s.round = nil
		s.mu.Unlock()
		close(round)
	}()
	return round
}

// fetchIfDueLocked returns the fetch in flight, or starts one when the last attempt is at least RetryEvery old (or there was none), or
// returns nil. While a usable set is older than twice its refresh interval, the pause is staleRetry, doubled after each try up to
// RetryEvery. A good fetch, or no try for twice RetryEvery (a frozen process), starts the pauses anew. s.mu is held.
func (s *source) fetchIfDueLocked() chan struct{} {
	if s.inflight != nil {
		return s.inflight
	}
	since := age.Of(s.v.o.Now(), s.lastAttempt) // a zero lastAttempt is past every pause
	if since >= 2*RetryEvery {
		s.backoff = 0
	}
	stale := s.freshLocked() && s.olderLocked(2*s.every)
	pause := RetryEvery
	if stale {
		pause = max(s.backoff, staleRetry)
	}
	if since < pause {
		return nil
	}
	if stale {
		s.backoff = min(max(2*s.backoff, staleRetry), RetryEvery)
	}
	return s.startFetchLocked(s.v.ctx)
}

// key finds the key of kid and alg. With no key set recent enough it asks for a fetch (one, shared, at most every RetryEvery) and
// waits for it: the fetch has its own time limit. A set that is due for its refresh starts one and is used meanwhile; past twice the
// refresh interval the request waits for it first, at most dueWait, and uses the set that is held if none came, or if ctx ended. With a
// set that is not due and a known kid it makes no network call; an unknown kid is fetched once more, at most once per floor.
func (s *source) key(ctx context.Context, kid string, alg Algorithm) ([]key, error) {
	s.mu.Lock()
	var due chan struct{}
	switch {
	case !s.freshLocked():
		due = s.fetchIfDueLocked()
	case s.olderLocked(s.every):
		fetch := s.fetchIfDueLocked()
		if s.olderLocked(2 * s.every) {
			due = s.roundLocked(fetch)
		}
	}
	for first := true; due != nil; first = false {
		s.mu.Unlock()
		select {
		case <-due:
		case <-ctx.Done(): // the set that is held still answers, when it is recent enough
		}
		s.mu.Lock()
		due = nil
		// A fetch that began before a freeze longer than the window brings a set that is past it already: ask once more.
		if first && ctx.Err() == nil && !s.freshLocked() {
			due = s.fetchIfDueLocked()
		}
	}
	if !s.freshLocked() {
		s.mu.Unlock()
		return nil, ErrKeys
	}
	if ks := s.lookupLocked(kid, alg); ks != nil {
		s.mu.Unlock()
		return ks, nil
	}
	if _, known := s.keys[kid]; known || s.static {
		// The kid is known with another algorithm, or the keys are static: a fetch would not change that.
		s.mu.Unlock()
		return nil, ErrKid
	}
	var wait chan struct{}
	switch {
	case s.inflight != nil:
		wait = s.inflight
	case s.lastKidFetch.IsZero() || s.v.o.Now().Sub(s.lastKidFetch) >= s.v.o.UnknownKidFloor:
		s.lastKidFetch = s.v.o.Now()
		wait = s.startFetchLocked(s.v.ctx)
	}
	s.mu.Unlock()
	if wait == nil {
		return nil, ErrKid
	}
	select {
	case <-wait:
	case <-ctx.Done():
		return nil, ErrKid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.freshLocked() {
		return nil, ErrKeys
	}
	if ks := s.lookupLocked(kid, alg); ks != nil {
		return ks, nil
	}
	return nil, ErrKid
}

func (s *source) lookupLocked(kid string, alg Algorithm) []key {
	var out []key
	for _, k := range s.keys[kid] {
		if k.alg == alg {
			out = append(out, k)
		}
	}
	return out
}

// loop fetches the key set at the start and then at each refresh, until ctx ends.
func (s *source) loop(ctx context.Context) {
	for {
		s.mu.Lock()
		wait := s.inflight
		if wait == nil {
			wait = s.startFetchLocked(ctx)
		}
		s.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return
		}
		s.mu.Lock()
		next := s.next
		s.mu.Unlock()
		t := time.NewTimer(next)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return
		}
	}
}

// startFetchLocked starts one fetch, which every caller shares, and returns the channel closed when it is done. s.mu is held.
func (s *source) startFetchLocked(ctx context.Context) chan struct{} {
	done := make(chan struct{})
	s.inflight = done
	started := s.v.o.Now()
	s.lastAttempt = started
	go func() {
		keys, maxAge, err := s.fetch(ctx)
		s.mu.Lock()
		if err != nil {
			s.lastErr = err.Error()
			s.next = RetryEvery
			s.v.o.Logger.Warn("jwks: the key set was not fetched; the last one is kept", "issuer", s.cfg.Name, "error", err,
				"last_fetched", s.fetched)
		} else {
			// The age of a set counts from when it was asked for: a fetch that was frozen half way does not bring a new one.
			s.keys, s.fetched, s.lastErr = keys, started, ""
			s.next = NextRefresh(maxAge)
			s.every = s.next
			// A set that came after a wait was given up may be old already: the next request waits for a newer one.
			s.gaveUp, s.backoff = time.Time{}, 0
		}
		s.inflight = nil
		s.mu.Unlock()
		close(done)
	}()
	return done
}
