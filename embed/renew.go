package embed

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// The pauses of [Service.Renew]. It looks at its pass once a renewPause at least, or once a CheckEvery when that is shorter, and
// never more often than once a renewPauseLeast. After a check that did not pass, the pause to the next try starts there and
// doubles up to CheckEvery.
const (
	renewPause      = time.Minute
	renewPauseLeast = time.Second
)

// Renew runs the check of the space ahead of time, so that no call waits for it while a pass is good: once at the start, then
// when three quarters of CheckEvery have passed since the last pass, and soon after a pass was lost. After a check that failed
// or could not run, the pause to the next try doubles from a minute up to CheckEvery, and is never shorter than what the server
// asks for. It returns when ctx ends. A host that wants it runs it beside its server and waits for it at stop; [New] starts
// nothing. Only the check of the texts is renewed: that of the pictures runs in front of a call, as it does with no Renew.
//
// Calls still wait for a check at the start and after a failed one. None waits for a renewal: a call goes through on a pass
// that is still good, and one that needs a check of its own stops the renewal at work and checks as it does with no Renew. The
// renewal is a check like the one in front of a call: a server that fails it is denied at once, and one that cannot be asked
// makes no pass last longer. It takes none of the places of the calls, runs one check at a time, bounded by the wall time.
//
// It sends the reference texts while nobody calls, which a hosted server may bill; the usage is in no answer. A process that is
// frozen between calls has no timer to rely on: there the check in front of a call is what holds.
func (s *Service) Renew(ctx context.Context) {
	of := s.texts
	if len(of.want) == 0 { // nothing to check with
		<-ctx.Done()
		return
	}
	short := max(min(renewPause, s.c.CheckEvery), renewPauseLeast)
	longest := max(s.c.CheckEvery, short)
	var (
		seen  uint64
		pause time.Duration // after a check that did not pass; 0 after a pass
		until time.Time     // no try before this
	)
	for ctx.Err() == nil {
		if n := of.state.passCount(); n != seen { // a pass, also one that a call made
			seen, pause, until = n, 0, time.Time{}
		}
		wait := max(of.state.due(), time.Until(until))
		if wait == 0 {
			if reason, retryAfter, ran := s.renew(ctx); ran && reason != "" {
				switch {
				case pause == 0:
					pause = short
				case pause < longest-pause:
					pause *= 2
				default:
					pause = longest
				}
				until = time.Now().Add(max(pause, retryAfter))
			}
			if wait = max(of.state.due(), time.Until(until)); wait == 0 {
				wait = short // it was not run, or what it passed is lost already
			}
		}
		// Looked at once a short pause at least, so that a pass that a failed call lost is soon renewed.
		select {
		case <-ctx.Done():
		case <-time.After(max(min(wait, short), renewPauseLeast)):
		}
	}
}

// renew runs the check of the texts once, unless a check in front of a call has just done it or a call wants to.
// ran is false then, and for a check that was given up: there is no verdict. reason is "" for a pass, retryAfter what the
// server asked for.
func (s *Service) renew(ctx context.Context) (reason string, retryAfter time.Duration, ran bool) {
	of := s.texts
	select {
	case of.turn <- struct{}{}:
		defer func() { <-of.turn }()
	case <-ctx.Done():
		return "", 0, false
	}
	if ctx.Err() != nil || of.state.due() > 0 {
		return "", 0, false
	}
	// Given up by the stop of the program, or by a call that needs the check.
	given, stop := context.WithCancel(ctx)
	defer stop()
	if !of.yield.begin(stop) {
		return "", 0, false
	}
	defer of.yield.end()
	bounded, cancel := context.WithTimeout(given, time.Duration(s.c.Limits.GetWallMs())*time.Millisecond) //nolint:gosec // at most a day
	defer cancel()
	call := &tally{s: s, dropped: given.Err}
	if reason = s.run(bounded, call, of); reason == "" {
		s.c.Logger.LogAttrs(ctx, slog.LevelInfo, "embed: the space check passed ahead of time", slog.String("space", s.space))
	}
	return reason, call.retryAfter, given.Err() == nil
}

// yield makes a renewal make way for a call that needs a check of its own, so that no call waits behind one: with no pass that is
// good, a call does what it does with no Renew.
type yield struct {
	mu    sync.Mutex
	calls int                // the calls that want the turn or hold it
	stop  context.CancelFunc // of the renewal at work
}

// call is said before a call waits for the turn; done after it gave the turn back.
func (y *yield) call() (done func()) {
	y.mu.Lock()
	defer y.mu.Unlock()
	y.calls++
	if y.stop != nil {
		y.stop()
	}
	return func() {
		y.mu.Lock()
		defer y.mu.Unlock()
		y.calls--
	}
}

// begin is said by a renewal that holds the turn. False: a call wants it.
func (y *yield) begin(stop context.CancelFunc) bool {
	y.mu.Lock()
	defer y.mu.Unlock()
	if y.calls > 0 {
		return false
	}
	y.stop = stop
	return true
}

func (y *yield) end() {
	y.mu.Lock()
	defer y.mu.Unlock()
	y.stop = nil
}
