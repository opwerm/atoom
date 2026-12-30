package service

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	"atoom.id/common/refusal"
	"atoom.id/socket"
)

const (
	// maxBusy is how often one call is sent again to a service that says "too many".
	maxBusy = 5
	// maxNamedWait is the longest wait that a service may name; a longer one ends the call.
	maxNamedWait = time.Minute
	// firstBusyWait is the first wait when the answer names no time; each next one is twice as long.
	firstBusyWait = 500 * time.Millisecond
	// silentAfter is how long a connection that says nothing is left before it is asked with a ping, and, with TLS, how long the
	// answer to the ping is waited for. A try that waited as long (or a whole try, when that is shorter) and then ran out of time or
	// lost its connection says that its address is silent.
	silentAfter = 500 * time.Millisecond
)

// kind is what an answer of the service, or the lack of one, means for the call.
type kind int

const (
	// kindAway: no connection, no answer in the time of a try, or an answer that says "not now". The next address is asked.
	kindAway kind = iota + 1
	// kindLocked: the service was reached and says that it is locked or has no keys yet. The next address is asked.
	kindLocked
	// kindBusy: too many calls. The same address is asked again after a wait.
	kindBusy
	// kindOpen: the value does not open. Final.
	kindOpen
	// kindDenied: the service refuses the caller or the right. Final.
	kindDenied
	// kindSetting: the service refuses the request: a purpose, a scope or a call it does not have, or the token file. Final.
	kindSetting
	// kindBroken: an answer that is not one of the contract. Final.
	kindBroken
	// kindCaller: the caller's own context ended.
	kindCaller
)

// callError is a failed call to the service. It holds no text of the other side: a kind, a word and a code.
type callError struct {
	kind kind
	// cause is a word for the journal: "unreachable", "tls", "timeout", "locked", "not_ready", "busy", "refused", "answer".
	cause string
	code  connect.Code // of the service's answer or the transport
	// reason is the reason of the service's refusal when it is a word, else "".
	reason string
	// after is when a busy service may be asked again, from now; 0 when it is not known.
	after time.Duration
	// silent says that the try waited long enough to say it (silentAfter) and ran out of time or lost its connection.
	silent bool
	// reset says that the other side gave up the one request with an internal error, as a server does that fails on what it was sent.
	reset bool
	// about is the most that the answer of an address may be about; at is that address's place in the list, or -1.
	about reach
	at    int
}

// reach is what an answer may be about, and so which other parts of a gathered call may get another one.
type reach int

const (
	// reachCall: the service, or the call as a whole. No part of it is answered otherwise.
	reachCall reach = iota
	// reachKey: one data key. The items of another key may open.
	reachKey
	// reachItem: perhaps one item. The others may open.
	reachItem
)

func (e *callError) Error() string {
	s := "the call failed: " + e.cause + " (" + e.code.String()
	if e.reason != "" {
		s += ", " + e.reason
	}
	return s + ")"
}

func (e *callError) Is(target error) bool {
	// What a new try may cure: TLS is not among them, since a CA file or a name that is wrong stays wrong.
	return target == ErrUnavailable && (e.kind == kindLocked || e.kind == kindBusy || e.kind == kindAway && e.cause != "tls")
}

// reachOf says what the answer may be about.
func (e *callError) reachOf() reach {
	switch {
	case e.kind == kindLocked || e.kind == kindBusy || e.kind == kindCaller || e.code == connect.CodeUnauthenticated:
		return reachCall
	// The service says no more than that it cannot serve now.
	case e.code == connect.CodeUnavailable && e.reason == "":
		return reachCall
	case e.reset:
		return reachItem
	case e.cause == "timeout" || e.cause == "tls" || e.cause == "unreachable" || e.cause == "token_file":
		return reachCall
	}
	switch {
	// The service is starting, has no policy or cannot write its records.
	case e.code == connect.CodeUnavailable && (e.reason == "starting" || e.reason == "policy" || e.reason == "record"):
		return reachCall
	// What the service needs to open a data key that it does not hold: the wrap for it, the store, the root or the list of
	// recipients. A key that it holds still opens, and each other key is asked for under its own name. A key that was dropped while
	// it was opened, and a root that is another one, are judged for each key too.
	case e.reason == "store",
		e.code == connect.CodeUnavailable && (e.reason == "wrap" || e.reason == "stale" || e.reason == "denied" ||
			e.reason == "root" || e.reason == "recipients"),
		e.code == connect.CodeFailedPrecondition && (e.reason == "blob" || e.reason == "root"):
		return reachKey
	}
	return reachItem
}

// errAnswer is an answer that does not have what the call asked for.
var errAnswer = &callError{kind: kindBroken, cause: "answer", code: connect.CodeInternal, about: reachItem, at: -1}

// callerError is the error of a caller whose context ended with err.
func callerError(err error) *callError {
	e := &callError{kind: kindCaller, cause: "caller", code: connect.CodeDeadlineExceeded}
	if errors.Is(err, context.Canceled) {
		e.code = connect.CodeCanceled
	}
	return e
}

// busyError is the error of a caller that has not the time to wait for a service that may be asked again in after.
func busyError(after time.Duration) *callError {
	return &callError{kind: kindBusy, cause: "busy", code: connect.CodeResourceExhausted, after: after}
}

// word says whether a reason is a word of a closed list; what the other side sends in its place is not repeated.
func word(reason string) string {
	if len(reason) > 32 {
		return ""
	}
	for _, c := range reason {
		if c != '_' && (c < 'a' || c > 'z') {
			return ""
		}
	}
	return reason
}

// refuses says whether a code is a refusal of the request or of the caller.
func refuses(code connect.Code) bool {
	switch code {
	case connect.CodePermissionDenied, connect.CodeUnauthenticated, connect.CodeInvalidArgument, connect.CodeFailedPrecondition,
		connect.CodeNotFound, connect.CodeUnimplemented:
		return true
	}
	return false
}

// overReadLimit says whether the words are those of a read limit: of connect-go, or of http.MaxBytesReader, which the listener of
// package socket puts before it. A test holds both to what the libraries really answer.
func overReadLimit(err error) bool {
	s := err.Error()
	return strings.Contains(s, "larger than configured max") || strings.Contains(s, "http.MaxBytesReader limit")
}

// classify says what the error of one try means. ctx is the caller's and tctx the try's. A refusal that arrived is a refusal, also when
// a time ran out meanwhile.
func classify(ctx, tctx context.Context, err error, st *status) *callError {
	code := connect.CodeOf(err)
	e := &callError{code: code}
	wire := connect.IsWireError(err)
	if wire {
		if r, ok := refusal.Reason(err); ok {
			e.reason = word(r)
		}
	}
	refused := wire && refuses(code)
	set := func(k kind, cause string) *callError { e.kind, e.cause = k, cause; return e }
	switch {
	case ctx.Err() != nil && !refused:
		return callerError(ctx.Err())
	// What a server says of a request over its read limit has the code and the HTTP status of "too many", and no wait cures it.
	// An answer that names a time is one of "too many", whatever its words.
	case wire && code == connect.CodeResourceExhausted && e.reason == "" && !st.named && overReadLimit(err):
		return set(kindSetting, "too_large")
	case st.tooMany, wire && code == connect.CodeResourceExhausted:
		return set(kindBusy, "busy")
	case errors.Is(err, socket.ErrTokenFile):
		return set(kindSetting, "token_file")
	// A service may say that it is locked with any code.
	case e.reason == "locked":
		return set(kindLocked, "locked")
	case tctx.Err() != nil && !refused:
		return set(kindAway, "timeout")
	case !wire && isTLS(err):
		return set(kindAway, "tls")
	case !wire && code == connect.CodeInvalidArgument:
		// What Connect says of an answer that it cannot read.
		return set(kindBroken, "answer")
	case !wire && (code == connect.CodeInternal || code == connect.CodeUnimplemented):
		// A stream that was reset, and the 404 of something that is not the service.
		return set(kindAway, "unreachable")
	}
	switch code {
	case connect.CodeUnavailable:
		if e.reason == "key" || e.reason == "keys" {
			return set(kindLocked, "locked")
		}
		if wire {
			return set(kindAway, "not_ready")
		}
		return set(kindAway, "unreachable")
	case connect.CodeDeadlineExceeded:
		return set(kindAway, "timeout")
	case connect.CodeCanceled:
		// The caller's context is alive: the other side gave the call up.
		return set(kindAway, "unreachable")
	case connect.CodeUnknown:
		if !wire {
			return set(kindAway, "unreachable")
		}
	case connect.CodePermissionDenied:
		if e.reason == "open" {
			return set(kindOpen, "refused")
		}
		return set(kindDenied, "refused")
	case connect.CodeUnauthenticated:
		return set(kindDenied, "refused")
	case connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodeNotFound, connect.CodeUnimplemented:
		return set(kindSetting, "refused")
	}
	return set(kindBroken, "answer")
}

// sleep waits for d, or until ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// slot is one of the calls that may be out, of one caller: held or not.
type slot struct {
	s    *Service
	held bool
	jobs []*openJob // all opens of the gathered call that uses the slot, or nil
}

// take holds a slot, within ctx.
func (t *slot) take(ctx context.Context) *callError {
	if t.held {
		return nil
	}
	select {
	case t.s.slots <- struct{}{}:
		t.held = true
		return nil
	case <-ctx.Done():
		return callerError(ctx.Err())
	}
}

func (t *slot) free() {
	if t.held {
		<-t.s.slots
		t.held = false
	}
}

// waitTurn waits until the address may be asked, holding no slot while it waits, and then holds one. A caller whose deadline lies
// before that time is told at once, also one that waits in the queue or in this gathered call.
func (s *Service) waitTurn(ctx context.Context, sl *slot, b *backend) *callError {
	var waited time.Time
	for {
		if ctx.Err() != nil {
			return callerError(ctx.Err())
		}
		until := b.heldUntil()
		if left := until.Sub(s.now()); left > 0 && until.After(waited) {
			// A random quarter more, so that the callers that were held together do not come back together.
			wait := left + rand.N(left/4+time.Millisecond) //nolint:gosec // jitter, not a secret
			s.turnAway(b, sl.jobs)
			if deadline, ok := ctx.Deadline(); ok {
				if deadline.Before(until) {
					return busyError(left)
				}
				wait = min(wait, left+deadline.Sub(until)/2)
			}
			sl.free()
			if s.sleep(ctx, wait) != nil {
				return callerError(ctx.Err())
			}
			waited = until
			continue
		}
		if err := sl.take(ctx); err != nil {
			return err
		}
		// The service may have named a new time while this caller waited for the slot.
		if !b.heldUntil().After(until) {
			return nil
		}
	}
}

// rank orders what several addresses said, for the answer of the call: "locked" says more than "not reached", and a cause that a new
// try may cure more than a certificate that is not right.
func rank(e *callError) int {
	switch {
	case e.kind == kindLocked:
		return 3
	case e.cause != "tls":
		return 2
	}
	return 1
}

// use makes the address at n the one in use.
func (s *Service) use(n int) {
	s.mu.Lock()
	s.current = n % len(s.backends)
	s.mu.Unlock()
}

// leave moves the address in use on from n, when it is still the one in use.
func (s *Service) leave(n int) {
	s.mu.Lock()
	if s.current == n {
		s.current = (n + 1) % len(s.backends)
	}
	s.mu.Unlock()
}

// ask runs one call against the addresses, from the one at from, or from the one in use when from is below 0: the next is asked when an
// address is away or locked, and an answer that refuses is final. The error is a *callError.
func ask[T any](ctx context.Context, s *Service, sl *slot, from int, do func(context.Context, sealv1alpha1connect.SealServiceClient) (T, error)) (T, error) {
	var zero T
	if from < 0 {
		s.mu.Lock()
		from = s.current
		s.mu.Unlock()
	}
	var worst *callError
	var done once
	// stay: the first address was passed over after a try too short to say that it is silent, so the address in use stays.
	stay, about, at := false, reachCall, -1
	for i := range s.backends {
		n := (from + i) % len(s.backends)
		out, err := askOne(ctx, s, sl, s.backends[n], i == len(s.backends)-1, &done, do)
		if err == nil {
			if !stay {
				s.use(n)
			}
			return out, nil
		}
		if r := err.reachOf(); r > about {
			about, at = r, n
		}
		// A silent address is left, also when this caller gets no answer of another one.
		switch {
		case err.silent:
			s.leave(n)
		case i == 0 && err.cause == "timeout":
			stay = true
		}
		if err.kind != kindAway && err.kind != kindLocked {
			if !stay && (err.kind == kindOpen || err.kind == kindDenied || err.kind == kindSetting) {
				s.use(n)
			}
			worst = err
			break
		}
		if len(s.backends) > 1 {
			s.log().Warn("an address of the key service cannot serve", "address", n, "cause", err.cause, "code", err.code.String())
		}
		if worst == nil || rank(err) > rank(worst) {
			worst = err
		}
	}
	out := *worst
	out.about, out.at = about, at
	return zero, &out
}

// once is what a call does at most one time, and whether it has sent.
type once struct {
	sent  bool // a request has gone out: each further one is counted as sent again
	lost  bool // a lost connection has been answered with a second try
	token bool // a refused sign-in has been answered with a second try, with another token
}

// askOne asks one address, and asks it again after a wait while it says "too many" and the caller has the time. A try of the last
// address may take all the time the caller has left, and a try of any other three quarters of it.
//
// A try whose connection was lost is sent once more, on a new connection and within the same time, unless done says that this call
// has done so; a time that the service has named meanwhile is waited for first. So is, once in a call, a try that the service refused
// as unauthenticated when the token file holds another token than the one that was sent. Every call that the driver makes may arrive twice:
// Seal gives another envelope that is as good, and the one that was lost is used by nobody; Open and Capabilities change nothing.
// Nothing is left behind but what the service counts and writes of any call: one more in its limits, one more seal of the data key, a
// line in its journal.
func askOne[T any](ctx context.Context, s *Service, sl *slot, b *backend, last bool, done *once, do func(context.Context, sealv1alpha1connect.SealServiceClient) (T, error)) (T, *callError) {
	var zero T
	backoff := firstBusyWait
	for try := 0; ; try++ {
		if err := s.waitTurn(ctx, sl, b); err != nil {
			return zero, err
		}
		limit := s.tryTimeout
		if deadline, ok := ctx.Deadline(); ok {
			rest := time.Until(deadline)
			if !last {
				rest = rest / 4 * 3
			}
			limit = min(limit, rest)
		}
		st := &status{again: done.sent}
		done.sent = true
		tctx, cancel := context.WithTimeout(st.watch(ctx), limit)
		start := time.Now()
		out, err := do(tctx, b.client)
		var ce *callError
		if err != nil {
			ce = classify(ctx, tctx, err, st)
			if !done.lost && st.lost(ce, err) && s.waitTurn(tctx, sl, b) == nil {
				done.lost, st.connected, st.again = true, false, true
				if out, err = do(tctx, b.client); err != nil {
					ce = classify(ctx, tctx, err, st)
				}
			}
			// The token may have ended between two reads of its file, which is renewed from outside.
			if err != nil && !done.token && ce.code == connect.CodeUnauthenticated && s.token.renewed(st.sent, time.Now()) &&
				s.waitTurn(tctx, sl, b) == nil {
				done.token, *st = true, status{again: true}
				if out, err = do(tctx, b.client); err != nil {
					ce = classify(ctx, tctx, err, st)
				}
			}
		}
		cancel()
		if err == nil {
			return out, nil
		}
		// Silence is a try that ran out of time, also when it was the caller who stopped waiting, or a lost connection. An answer of
		// anything, a 502 of what stands in between included, is not, however long it took.
		timeout := ce.cause == "timeout" || ce.kind == kindCaller && !st.answered && !connect.IsWireError(err)
		ce.silent = !st.tooMany && (timeout || st.lost(ce, err)) && time.Since(start) >= min(silentAfter, s.tryTimeout)
		ce.reset = !connect.IsWireError(err) && strings.Contains(err.Error(), "stream error:") && strings.Contains(err.Error(), "INTERNAL_ERROR")
		if ce.kind != kindBusy {
			return zero, ce
		}
		named := st.retryAfter
		wait := named
		if wait == 0 {
			wait, backoff = backoff, 2*backoff
		}
		ce.after = min(wait, maxNamedWait)
		until := s.now().Add(ce.after)
		// One line for a wait, not one for each call that was told to wait.
		if b.hold(until, s.now()) {
			s.log().Warn("the key service says too many", "address", slices.Index(s.backends, b), "wait", ce.after)
		}
		if named > 0 {
			b.name(until)
		}
		if try == maxBusy || named > maxNamedWait {
			ce.after = wait
			return zero, ce
		}
	}
}
