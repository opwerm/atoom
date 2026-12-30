package service_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/purpose"
	"atoom.id/socket/sockettest"
)

// What speaks of the service is not asked in parts: the gathered call is the one call.
func TestAnAnswerAboutTheServiceIsNotAskedInHalves(t *testing.T) {
	for name, poison := range map[string]error{
		"starting": refusal.New(connect.CodeUnavailable, "starting", ""),
		"policy":   refusal.New(connect.CodeUnavailable, "policy", ""),
		"record":   refusal.New(connect.CodeUnavailable, "record", ""),
	} {
		sizes, good, bad := batch(t, poison)
		if good == nil || bad == nil || !slices.Equal(sizes, []int{2}) {
			t.Errorf("%s: %v, %v, calls of %v", name, good, bad, sizes)
		}
	}
}

// What speaks of one key parts a gathered call by key, and not further.
func TestAnAnswerAboutOneKeyPartsTheCallByKey(t *testing.T) {
	for name, poison := range map[string]error{
		"wrap":         refusal.New(connect.CodeUnavailable, "wrap", ""),
		"stale":        refusal.New(connect.CodeUnavailable, "stale", ""),
		"store":        refusal.New(connect.CodeUnavailable, "store", ""),
		"denied":       refusal.New(connect.CodeUnavailable, "denied", ""),
		"root":         refusal.New(connect.CodeUnavailable, "root", ""),
		"recipients":   refusal.New(connect.CodeUnavailable, "recipients", ""),
		"another root": refusal.New(connect.CodeFailedPrecondition, "root", ""),
		"blob":         refusal.New(connect.CodeFailedPrecondition, "blob", ""),
	} {
		t.Run(name, func(t *testing.T) { partedByKey(t, poison) })
	}
}

// partedByKey gathers three opens of one key and three of another, whose key the service answers with poison.
func partedByKey(t *testing.T, poison error) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	decls := []purpose.Declaration{rootDecl("root", purpose.Encrypt, purpose.Decrypt), rootDecl("other", purpose.Encrypt, purpose.Decrypt)}
	o := options(p, decls, s.addr)
	o.MaxCalls = 1
	o.TryTimeout = 30 * time.Second
	svc, c := start(t, o)
	blob, err := encrypt(t.Context(), c, 1, "key")
	if err != nil {
		t.Fatal(err)
	}
	f.setRights(func(op, _, scope string) error {
		if op == "open" && scope == "other" {
			return poison
		}
		return nil
	})
	hold := make(chan struct{})
	f.mu.Lock()
	f.hold = hold
	f.mu.Unlock()
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = decrypt(t.Context(), c, 1, blob) })
	waiting(t, "the first call", func() bool { return f.out.Load() == 1 })
	var good, bad [3]error
	for i := range 3 {
		wg.Go(func() { _, good[i] = decrypt(t.Context(), c, 1, blob) })
		wg.Go(func() {
			_, bad[i] = c.Decrypt(t.Context(), connect.NewRequest(&keyv1alpha1.DecryptRequest{Purpose: "other", Context: ec(1), Blob: blob}))
		})
	}
	waiting(t, "six in the queue", func() bool { return svc.Pending() == 6 })
	close(hold)
	wg.Wait()
	for i := range 3 {
		if good[i] != nil || bad[i] == nil {
			t.Errorf("the good open: %v; the other: %v", good[i], bad[i])
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if sizes := f.batches[1:]; !slices.Equal(sizes, []int{6, 3, 3}) {
		t.Errorf("calls of %v", sizes)
	}
}

// refusing is a fault that refuses, as unauthenticated, every request whose token is not good, and calls then with its token.
func refusing(good string, then func(sent string)) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		sent := r.Header.Get("Authorization")
		if sent == "Bearer "+good {
			return false
		}
		then(sent)
		return answer(connect.CodeUnauthenticated, "token")(w, r)
	}
}

func TestARefusedTokenIsReadAgainAndSentOnceMore(t *testing.T) {
	for _, way := range []string{"TLS", "a UNIX socket"} {
		p := newPKI(t)
		f := newFake()
		var o = options(p, both)
		if way == "TLS" {
			o.Addresses = []string{serve(t, p, f).addr}
		} else {
			o.Addresses = []string{"http://" + loopback(t, f.handler())}
			o.CAFile = ""
		}
		o.TryTimeout = time.Minute // no address is silent here: a loaded machine is not to be taken for one
		_, c := start(t, o)
		sent := func() []string {
			f.mu.Lock()
			defer f.mu.Unlock()
			out := f.tokens
			f.tokens = nil
			return out
		}
		write := func(token string) { sockettest.WriteFile(t, p.token, []byte(token+"\n")) }

		// The file was renewed while the call was on its way.
		f.setFault(refusing("second", func(string) { write("second") }))
		if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
			t.Errorf("%s, a renewed token: %v", way, err)
		}
		if got := sent(); !slices.Equal(got, []string{"Bearer first", "Bearer second"}) {
			t.Errorf("%s, a renewed token: sent %q", way, got)
		}

		// The same token is not sent twice.
		f.setFault(refusing("never", func(string) {}))
		_, err := encrypt(t.Context(), c, 1, "key")
		wantRefusal(t, way+", the same token", err, connect.CodePermissionDenied, "denied")
		if got := sent(); !slices.Equal(got, []string{"Bearer second"}) {
			t.Errorf("%s, the same token: sent %q", way, got)
		}

		// A new token that is refused too is the end: once in a call.
		var n atomic.Int32
		f.setFault(refusing("never", func(string) { write([]string{"third", "fourth", "fifth"}[n.Add(1)-1]) }))
		_, err = encrypt(t.Context(), c, 1, "key")
		wantRefusal(t, way+", another refused token", err, connect.CodePermissionDenied, "denied")
		if got := sent(); !slices.Equal(got, []string{"Bearer second", "Bearer third"}) {
			t.Errorf("%s, another refused token: sent %q", way, got)
		}
	}
}

func TestCallsOfOneMomentWithARefusedToken(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	o := options(p, both, s.addr)
	o.TryTimeout = time.Minute
	_, c := start(t, o)
	const callers = 4
	var here sync.WaitGroup
	here.Add(callers)
	var renew sync.Once
	f.setFault(refusing("second", func(string) {
		here.Done()
		here.Wait() // all of them sent the first token
		renew.Do(func() { sockettest.WriteFile(t, p.token, []byte("second\n")) })
	}))
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := f.calls.Load(); n != 2*callers {
		t.Errorf("%d calls", n)
	}
}

// White space around the token, which the transports send differently, makes no other token.
func TestWhiteSpaceAroundTheTokenMakesNoOtherToken(t *testing.T) {
	for _, way := range []string{"TLS", "a loopback address"} {
		for _, content := range []string{"tok \n", " tok\n", "tok\t\n"} {
			p := newPKI(t)
			f := newFake()
			o := options(p, both)
			if way == "TLS" {
				o.Addresses = []string{serve(t, p, f).addr}
			} else {
				o.Addresses = []string{"http://" + loopback(t, f.handler())}
				o.CAFile = ""
			}
			sockettest.WriteFile(t, p.token, []byte(content))
			o.TryTimeout = time.Minute
			_, c := start(t, o)
			f.setFault(refusing("never", func(string) {}))
			_, err := encrypt(t.Context(), c, 1, "key")
			wantRefusal(t, way, err, connect.CodePermissionDenied, "denied")
			f.mu.Lock()
			if len(f.tokens) != 1 {
				t.Errorf("%s, %q: sent %q", way, content, f.tokens)
			}
			f.mu.Unlock()
		}
	}
}

// A time that is named while one part of a parted call is sent is told at once to the callers of the parts that come later.
func TestANamedTimeIsToldToTheLaterParts(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	o := options(p, both, s.addr)
	o.MaxCalls = 1
	o.TryTimeout = 30 * time.Second
	svc, c := start(t, o)
	blob, err := encrypt(t.Context(), c, 1, "key")
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	svc.SetSleep(func(context.Context, time.Duration) error { <-release; return nil })
	hold := make(chan struct{})
	var n atomic.Int32
	f.setFault(func(w http.ResponseWriter, r *http.Request) bool {
		switch n.Add(1) {
		case 1: // the call that the others gather behind
			<-hold
		case 2: // the gathered call, which is then halved
			return answer(connect.CodePermissionDenied, "open")(w, r)
		case 3: // the first half
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		}
		return false
	})
	var wg sync.WaitGroup
	var patient [2]error
	wg.Go(func() { _, patient[0] = decrypt(t.Context(), c, 1, blob) })
	waiting(t, "the first call", func() bool { return f.out.Load() == 1 })
	wg.Go(func() { _, patient[1] = decrypt(t.Context(), c, 1, blob) })
	waiting(t, "one in the queue", func() bool { return svc.Pending() == 1 })
	short, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	early := make(chan error, 1)
	go func() {
		_, err := decrypt(short, c, 1, blob) // in the second half
		early <- err
	}()
	waiting(t, "two in the queue", func() bool { return svc.Pending() == 2 })
	close(hold)
	select {
	case err := <-early:
		wantRefusal(t, "the short one", err, connect.CodeResourceExhausted, "busy")
	case <-time.After(10 * time.Second):
		t.Error("the short one still waits")
	}
	close(release)
	wg.Wait()
	if patient[0] != nil || patient[1] != nil {
		t.Errorf("those who can wait: %v", patient)
	}
}

// A time that the service names turns away at once the opens that cannot wait for it, in the queue and in the gathered call.
func TestANamedTimeTurnsAwayThoseWhoCannotWait(t *testing.T) {
	for _, header := range []string{"30", "date"} {
		p := newPKI(t)
		f := newFake()
		s := serve(t, p, f)
		o := options(p, both, s.addr)
		o.MaxCalls = 1
		o.MaxBatch = 2
		o.TryTimeout = 30 * time.Second
		svc, c := start(t, o)
		release := make(chan struct{})
		var passed atomic.Bool
		svc.SetSleep(func(context.Context, time.Duration) error {
			<-release
			passed.Store(true)
			return nil
		})
		blob, err := encrypt(t.Context(), c, 1, "key")
		if err != nil {
			t.Fatal(err)
		}
		hold := make(chan struct{})
		var opens atomic.Int32
		f.setFault(func(w http.ResponseWriter, _ *http.Request) bool {
			if opens.Add(1) > 1 || passed.Load() {
				return false
			}
			<-hold
			value := header
			if header == "date" {
				value = time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)
			}
			w.Header().Set("Retry-After", value)
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		})
		var wg sync.WaitGroup
		var patient [2]error
		wg.Go(func() { _, patient[0] = decrypt(t.Context(), c, 1, blob) })
		waiting(t, "the first call", func() bool { return f.out.Load() == 1 })
		short, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		early := make(chan error, 1)
		go func() {
			_, err := decrypt(short, c, 1, blob)
			early <- err
		}()
		waiting(t, "one in the queue", func() bool { return svc.Pending() == 1 })
		wg.Go(func() { _, patient[1] = decrypt(t.Context(), c, 1, blob) })
		waiting(t, "two in the queue", func() bool { return svc.Pending() == 2 })
		close(hold)
		select {
		case err := <-early:
			var ce *connect.Error
			if !errors.As(err, &ce) || ce.Code() != connect.CodeResourceExhausted || ce.Meta().Get("Retry-After") == "" {
				t.Errorf("%s: the short one: %v", header, err)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("%s: the short one still waits", header)
		}
		close(release)
		wg.Wait()
		if patient[0] != nil || patient[1] != nil {
			t.Errorf("%s: those who can wait: %v", header, patient)
		}
	}
}
