package start

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// checkTime is what the check of Ready has for one probe.
const checkTime = 2 * time.Second

// Live answers 200 to a GET or a HEAD: the process answers. The program chooses the path it is mounted at.
func Live() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if probe(w, r) {
			answer(w, http.StatusOK, "ok\n")
		}
	})
}

// Ready answers 200 when check returns nil, else 503. check has 2 seconds, by the context it is given, which it must heed; it is not
// ended by a prober that goes away. A nil check is always ready.
//
// The answer never says why. The log does: one line for the first probe and one for each change after it, with the text of the error
// of check, which therefore holds nothing that may not be logged. check is called for every probe, also by several at once.
func Ready(check func(context.Context) error, log *slog.Logger) http.Handler {
	r := &readiness{check: check, log: log}
	return http.HandlerFunc(r.serve)
}

// readiness is the state of one Ready handler: what the log was last told.
type readiness struct {
	check func(context.Context) error
	log   *slog.Logger

	mu      sync.Mutex
	begun   uint64  // probes that began
	seen    uint64  // the newest probe whose result was looked at
	logged  bool    // a change was noted
	ready   bool    // what the last one said
	lines   []error // the changes not yet written, in their order; nil is "ready"
	writing bool    // a probe is writing them
}

func (s *readiness) serve(w http.ResponseWriter, r *http.Request) {
	if !probe(w, r) {
		return
	}
	s.mu.Lock()
	s.begun++
	number := s.begun
	s.mu.Unlock()

	var err error
	if s.check != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), checkTime)
		defer cancel()
		err = s.check(ctx)
	}
	s.note(number, err)
	if err != nil {
		answer(w, http.StatusServiceUnavailable, "not ready\n")
		return
	}
	answer(w, http.StatusOK, "ok\n")
}

// note logs the result of a probe when it changes what the log said. A result that arrives after that of a later probe is old, and
// says nothing: else a slow check would log a change that did not happen.
//
// No lock is held while a line is written, so a log that is slow does not hold up the probes. The order of the lines is kept by one
// writer at a time: the probe that finds none writes what there is, also what others add meanwhile.
func (s *readiness) note(number uint64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if number < s.seen {
		return
	}
	s.seen = number
	if s.logged && s.ready == (err == nil) {
		return
	}
	s.logged, s.ready = true, err == nil
	s.lines = append(s.lines, err)
	if s.writing {
		return
	}
	s.writing = true
	for len(s.lines) > 0 {
		next := s.lines[0]
		s.lines = s.lines[1:]
		s.mu.Unlock()
		s.write(next)
		s.mu.Lock()
	}
	s.writing = false
}

// write writes the line of one change.
func (s *readiness) write(err error) {
	if err != nil {
		logger(s.log).Warn("not ready", "error", err.Error())
		return
	}
	logger(s.log).Info("ready")
}

// probe says whether the request is one that a health path takes, and answers it when it is not.
func probe(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	w.Header().Set("Allow", "GET, HEAD")
	answer(w, http.StatusMethodNotAllowed, "method not allowed\n")
	return false
}

// answer writes a health answer that nobody between keeps. For a HEAD the server leaves the body out.
func answer(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body) // a prober that went away is not told
}
