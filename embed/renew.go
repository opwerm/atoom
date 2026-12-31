package embed

import (
	"context"
	"log/slog"
	"time"
)

// The pause of [Service.Renew] between two looks at its pass, and so between two tries after a check that failed or could not run:
// a minute, or CheckEvery when that is shorter, and never under a second.
const (
	renewPause      = time.Minute
	renewPauseLeast = time.Second
)

// Renew runs the check of the space ahead of time, so that no call waits for it: once at the start, then when three quarters of
// CheckEvery have passed since the last pass, and soon after a pass was lost or a check failed. It returns when ctx ends. A host
// that wants it runs it beside its server and waits for it at stop; [New] starts nothing. Only the check of the texts is renewed: that of the
// pictures runs in front of a call, as it does with no Renew.
//
// A call goes through on a pass that is still good, without waiting for a renewal that is at work. The renewal is a check like the
// one in front of a call: a server that fails it is denied at once, and one that cannot be asked makes no pass last longer. It
// takes none of the places of the calls, runs one check at a time, and is bounded by the wall time.
//
// It sends the reference texts while nobody calls, which a hosted server may bill; the usage is in no answer. A process that is frozen
// between calls has no timer to rely on: there the check in front of a call is what holds.
func (s *Service) Renew(ctx context.Context) {
	of := s.texts
	if len(of.want) == 0 { // nothing to check with
		<-ctx.Done()
		return
	}
	pause := max(min(renewPause, s.c.CheckEvery), renewPauseLeast)
	for ctx.Err() == nil {
		wait := of.state.due()
		if wait == 0 {
			s.renew(ctx)
			if wait = of.state.due(); wait == 0 {
				wait = pause // it did not pass, or what it passed is lost already
			}
		}
		// Looked at once a pause at least, so that a pass that a failed call lost is soon renewed.
		select {
		case <-ctx.Done():
		case <-time.After(max(min(wait, pause), renewPauseLeast)):
		}
	}
}

// renew runs the check of the texts once, unless a check in front of a call has just done it.
func (s *Service) renew(ctx context.Context) {
	of := s.texts
	select {
	case of.turn <- struct{}{}:
		defer func() { <-of.turn }()
	case <-ctx.Done():
		return
	}
	if ctx.Err() != nil || of.state.due() > 0 {
		return
	}
	bounded, cancel := context.WithTimeout(ctx, time.Duration(s.c.Limits.GetWallMs())*time.Millisecond) //nolint:gosec // at most a day
	defer cancel()
	if s.run(bounded, &tally{s: s}, of, ctx.Err) == "" {
		s.c.Logger.LogAttrs(ctx, slog.LevelInfo, "embed: the space check passed ahead of time", slog.String("space", s.space))
	}
}
