package notify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"atoom.id/sentence"
)

const (
	maxStateBytes = 64 << 10
	// retryNotice is how soon a notice of the service's own that did not go out is tried again.
	retryNotice = 5 * time.Minute
	tick        = time.Second
)

// state is the small file of the expected timers: the time of the last call of each, as Unix seconds.
type state struct {
	Last map[string]int64 `json:"last"`
}

type timers struct {
	mu    sync.Mutex
	last  map[string]int64     // by "template caller"; only expected ones
	due   map[string]time.Time // when the notice goes out
	every map[string]time.Duration
	anew  int // timers that started at this start, having nothing usable in the file
	dirty bool
	beat  time.Time // the next heartbeat; zero without one

	// Of the notices of the service's own, which go out beside the loop.
	going   map[string]bool   // a notice of this timer is on its way
	episode map[string]uint64 // how often the timer's template came: what a notice learns counts only within one absence
	told    map[string]bool   // the second destination has the notice of this absence
	beating bool              // a heartbeat is on its way
}

func timerKey(template, caller string) string { return template + " " + caller }

// loadTimers reads the state file. A missing or damaged file, or an entry that is missing or in the future, means "start now".
func loadTimers(c *config, now time.Time, log *slog.Logger) *timers {
	t := &timers{last: map[string]int64{}, due: map[string]time.Time{}, every: map[string]time.Duration{},
		going: map[string]bool{}, episode: map[string]uint64{}, told: map[string]bool{}}
	if c.Heartbeat != nil {
		t.beat = now.Add(time.Duration(c.Heartbeat.Every))
	}
	if len(c.Expected) == 0 {
		return t
	}
	kept, err := readState(c.StateFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.LogAttrs(context.Background(), slog.LevelWarn, "notify: the state file cannot be used, its timers start now")
	}
	for _, e := range c.Expected {
		key := timerKey(e.Template, e.Caller)
		last, ok := kept[key]
		if !ok || last <= 0 || last > now.Add(time.Minute).Unix() {
			last, t.dirty = now.Unix(), true
			t.anew++
		}
		t.last[key] = last
		t.every[key] = time.Duration(e.Every)
		t.due[key] = time.Unix(last, 0).Add(time.Duration(e.Every))
	}
	return t
}

func readState(path string) (map[string]int64, error) {
	f, err := os.Open(path) //nolint:gosec // the configured state file
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxStateBytes+1))
	if err != nil {
		return nil, err
	}
	var s state
	if len(b) > maxStateBytes || json.Unmarshal(b, &s) != nil || s.Last == nil {
		return nil, errors.New("notify: the state file is damaged")
	}
	return s.Last, nil
}

// came resets the timer of a template of a caller, when one is expected.
func (t *timers) came(template, caller string, now time.Time) {
	key := timerKey(template, caller)
	t.mu.Lock()
	defer t.mu.Unlock()
	if every, ok := t.every[key]; ok {
		t.last[key], t.due[key], t.dirty = now.Unix(), now.Add(every), true
		t.episode[key]++
		delete(t.told, key)
	}
}

// save writes the state file when it changed: a temporary file beside it, then a rename.
func (t *timers) save(path string) error {
	t.mu.Lock()
	if !t.dirty {
		t.mu.Unlock()
		return nil
	}
	b, err := json.Marshal(state{Last: maps.Clone(t.last)})
	t.dirty = false
	t.mu.Unlock()
	if err == nil {
		err = writeFile(path, b)
	}
	if err != nil {
		t.mu.Lock()
		t.dirty = true
		t.mu.Unlock()
	}
	return err
}

func writeFile(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".notify-state-*") // mode 0600
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }() // after the rename there is nothing to remove
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// Run keeps the timers of the expected templates and the heartbeat until ctx ends. A host that configures neither need not call it.
func (s *Service) Run(ctx context.Context) error {
	if len(s.cfg.Expected) == 0 && s.cfg.Heartbeat == nil {
		<-ctx.Done()
		return nil
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		s.runDue(ctx)
		select {
		case <-ticker.C:
		case <-ctx.Done():
			s.notices.Wait() // the sends end with ctx
			s.saveState()
			return nil
		}
	}
}

func (s *Service) saveState() {
	if len(s.cfg.Expected) == 0 {
		return
	}
	if err := s.timers.save(s.cfg.StateFile); err != nil {
		s.log.LogAttrs(context.Background(), slog.LevelWarn, "notify: the state file cannot be written")
	}
}

// maxNotices is how many notices of missing templates are sent at a time: each may go to two destinations, so at most four sends.
// The heartbeat does not wait for them.
const maxNotices = 2

// runDue starts the notices and the heartbeat that are due, and writes the state file. The sends go on beside it, at most one of
// each timer and [maxNotices] notices at a time, so that a slow provider holds up neither the file nor the heartbeat.
func (s *Service) runDue(ctx context.Context) {
	now := s.now()
	for _, e := range s.cfg.Expected {
		key := timerKey(e.Template, e.Caller)
		s.timers.mu.Lock()
		late := !now.Before(s.timers.due[key]) && !s.timers.going[key]
		if late {
			s.timers.due[key] = now.Add(time.Duration(e.Every))
			s.timers.going[key] = true
		}
		episode, told := s.timers.episode[key], s.timers.told[key]
		s.timers.mu.Unlock()
		if late {
			s.notices.Add(1)
			go s.notice(ctx, e, episode, told)
		}
	}
	if h := s.cfg.Heartbeat; h != nil {
		s.timers.mu.Lock()
		beat := !now.Before(s.timers.beat)
		anew := s.timers.anew
		if beat {
			// The next one is at the fixed interval from the start, also after a pause.
			every := time.Duration(h.Every)
			s.timers.beat = s.started.Add((now.Sub(s.started)/every + 1) * every)
			beat = !s.timers.beating
			s.timers.beating = true
		}
		s.timers.mu.Unlock()
		if beat {
			s.notices.Add(1)
			go func() {
				defer s.notices.Done()
				s.own(ctx, h.Template, h.Destination, map[string]sentence.Value{
					HeartbeatField: {Type: sentence.TypeNumber, Number: int64(anew)},
				}, nil)
				s.timers.mu.Lock()
				s.timers.beating = false
				s.timers.mu.Unlock()
			}()
		}
	}
	s.saveState()
}

// notice sends the notice of an expected template that did not come, and sets the next try when it did not go out. The second
// destination is left out when told says it has the notice of this absence already.
func (s *Service) notice(ctx context.Context, e Expected, episode uint64, told bool) {
	defer s.notices.Done()
	key := timerKey(e.Template, e.Caller)
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
	}
	s.timers.mu.Lock()
	// While it waited for its turn the program may be stopping, or the template may have come.
	stale := ctx.Err() != nil || s.timers.episode[key] != episode
	if stale {
		delete(s.timers.going, key)
	}
	s.timers.mu.Unlock()
	if stale {
		return
	}
	sent := s.own(ctx, e.Notice, e.Destination, nil, func() second {
		if told {
			return second{skip: true}
		}
		return second{done: func(err error) {
			var refused *SendError
			s.timers.mu.Lock()
			defer s.timers.mu.Unlock()
			if !errors.As(err, &refused) && s.timers.episode[key] == episode {
				s.timers.told[key] = true
			}
		}}
	})
	s.timers.mu.Lock()
	defer s.timers.mu.Unlock()
	delete(s.timers.going, key)
	switch {
	case s.timers.episode[key] != episode: // the template came meanwhile: its timer is set
	case sent:
		delete(s.timers.told, key) // the next notice is a new one
	default:
		// From now, not from when it became due: it may have waited long for its turn.
		s.timers.due[key] = s.now().Add(min(time.Duration(e.Every), retryNotice))
	}
}

// own sends a template of the service's own, past the limits of callers. It says whether it went out, or may have. once is that of
// [Service.deliver].
func (s *Service) own(ctx context.Context, name, destination string, values map[string]sentence.Value, once func() second) bool {
	t := s.cfg.templates[name]
	rendered, err := t.c.Values(values)
	outcome := "schema"
	sent := false
	if err == nil {
		text, reason := t.c.Render(t.c.DefaultLocale(), rendered, s.cfg.textLimit)
		outcome = reason
		if reason == "" {
			_, err = s.deliver(ctx, t, s.cfg.Destinations[destination].To, text, once)
			outcome = outcomeOf(err)
			var refused *SendError
			sent = !errors.As(err, &refused)
		}
	}
	s.log.LogAttrs(ctx, slog.LevelInfo, "notify: own", slog.String("template", name), slog.String("destination", destination),
		slog.String("outcome", outcome), slog.String("started_anew", strconv.Itoa(s.timers.anew)))
	return sent
}
