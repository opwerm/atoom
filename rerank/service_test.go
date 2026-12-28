package rerank_test

import (
	"bytes"
	"context"
	"log/slog"
	"math"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	"atoom.id/model"
	"atoom.id/rerank"
	rerankv1alpha1 "atoom.id/rerank/gen/atoom/rerank/v1alpha1"
	"atoom.id/rerank/gen/atoom/rerank/v1alpha1/rerankv1alpha1connect"
)

type does = func(ctx context.Context, question string, candidates []string) (rerank.Output, error)

// server is a backend whose answers a test sets: one for the plain question "check", one for every other call.
type server struct {
	mu     sync.Mutex
	check  does
	call   does
	got    [][]string // the question, then the candidates
	tokens func(question, candidate string) (uint64, error)
}

func (s *server) Rerank(ctx context.Context, question string, candidates []string) (rerank.Output, error) {
	s.mu.Lock()
	s.got = append(s.got, append([]string{question}, candidates...))
	f := s.call
	if question == "check" {
		f = s.check
	}
	s.mu.Unlock()
	return f(ctx, question, candidates)
}

func (s *server) PairTokens(_ context.Context, question, candidate string) (uint64, error) {
	s.mu.Lock()
	f := s.tokens
	s.mu.Unlock()
	if f == nil {
		return uint64(len(question) + len(candidate)), nil
	}
	return f(question, candidate)
}

func (s *server) set(check, call does) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if check != nil {
		s.check = check
	}
	if call != nil {
		s.call = call
	}
	s.got = nil
}

func (s *server) calls() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.got
}

func count(n uint64) *uint64 { return &n }

var usage = model.Usage{InputTokens: count(5), OutputTokens: count(0)}

// down scores the candidates in falling order, which passes the check: the first is 1, the next a half, and so on.
func down(_ context.Context, _ string, candidates []string) (rerank.Output, error) {
	out := rerank.Output{Usage: usage}
	for i := range candidates {
		out.Scores = append(out.Scores, rerank.Score{Value: 1 / float32(i+1)})
	}
	return out, nil
}

// gives answers with these scores, whatever was sent.
func gives(s ...rerank.Score) does {
	return func(context.Context, string, []string) (rerank.Output, error) {
		return rerank.Output{Scores: s, Usage: usage}, nil
	}
}

func values(v ...float32) does {
	var s []rerank.Score
	for _, x := range v {
		s = append(s, rerank.Score{Value: x})
	}
	return gives(s...)
}

// fails refuses the whole request, as a client does that sent it.
func fails(reason string) does {
	return func(context.Context, string, []string) (rerank.Output, error) {
		return rerank.Output{}, model.Refuse(reason, &model.Attempt{Usage: model.Usage{InputTokens: count(1), OutputTokens: count(0)}})
	}
}

func newServer() *server { return &server{check: down, call: down} }

func config(s rerank.Backend, logs *bytes.Buffer) rerank.Config {
	c := rerank.Config{
		Backend: s, Engine: model.Engine{Name: "e", Version: "1", Model: "m", Service: "local"}, Build: "b",
		Data:   model.DataFlow{Reach: model.ReachMachine},
		Price:  &model.Price{Currency: "EUR", InputPerMillionMicros: 1_000_000},
		Checks: []rerank.Check{{Question: "check", Candidates: []string{"right", "wrong"}}},
	}
	if logs != nil {
		c.Logger = slog.New(slog.NewTextHandler(logs, nil))
	}
	return c
}

func service(t *testing.T, c rerank.Config) *rerank.Service {
	t.Helper()
	s, err := rerank.New(c)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func ask(ctx context.Context, s *rerank.Service, question string, candidates ...string) (*rerankv1alpha1.RerankResponse, error) {
	res, err := s.Rerank(ctx, connect.NewRequest(&rerankv1alpha1.RerankRequest{
		Question: question, Candidates: candidates, AllowedReach: rerankv1alpha1.Reach_REACH_MACHINE,
	}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func state(s *rerank.Service) rerankv1alpha1.ScoreCheck {
	res, _ := s.Capabilities(context.Background(), nil)
	return res.Msg.GetScoreCheck()
}

const (
	checked   = rerankv1alpha1.ScoreCheck_SCORE_CHECK_CHECKED
	unchecked = rerankv1alpha1.ScoreCheck_SCORE_CHECK_UNCHECKED
	failed    = rerankv1alpha1.ScoreCheck_SCORE_CHECK_FAILED
)

func want(t *testing.T, what string, err error, reason string, attempt bool) {
	t.Helper()
	got := "ok"
	var a bool
	if err != nil {
		_, got = rerank.Classify(err)
		_, a = rerank.AttemptOf(err)
	}
	if got != reason || a != attempt {
		t.Errorf("%s: %q (attempt %v), want %q (%v): %v", what, got, a, reason, attempt, err)
	}
}

// outcomes are the refused words of the scores, "" for a score.
func outcomes(res *rerankv1alpha1.RerankResponse) []string {
	var out []string
	for _, s := range res.GetScores() {
		out = append(out, s.GetRefused())
	}
	return out
}

func TestEachCandidateHasItsScore(t *testing.T) {
	b := newServer()
	c := config(b, nil)
	c.Limits = rerank.DefaultLimits()
	c.Limits.QuestionBytes, c.Limits.PairBytes = 8, 16
	s := service(t, c)
	b.set(nil, gives(rerank.Score{Value: -3}, rerank.Score{Value: float32(math.NaN())}, rerank.Score{Refused: rerank.ReasonBound},
		rerank.Score{Refused: "a word of no kind"}, rerank.Score{Value: float32(math.Inf(1))}, rerank.Score{Value: 7}))
	res, err := ask(t.Context(), s, "question", "one", "", "two", strings.Repeat("x", 9), "three", "\xff", "four", "five", "six")
	if err != nil {
		t.Fatal(err)
	}
	if got := outcomes(res); !slices.Equal(got, []string{"", "broken", "unfit", "bound", "bound", "broken", "killed", "unfit", ""}) {
		t.Errorf("%q", got)
	}
	if res.GetScores()[0].GetScore() != -3 || res.GetScores()[8].GetScore() != 7 || res.GetBuild() != "b" {
		t.Errorf("%v", res)
	}
	// The check, the candidates that could be sent, as they came, and the check once more: a candidate was refused killed, so
	// another server may answer now.
	if got := b.calls(); len(got) != 3 || !slices.Equal(got[0], []string{"check", "right", "wrong"}) ||
		!slices.Equal(got[1], []string{"question", "one", "two", "three", "four", "five", "six"}) || got[2][0] != "check" {
		t.Errorf("sent %q", got)
	}
	// Every request is counted.
	if u := res.GetUsage(); u.GetInputTokens() != 15 || u.GetCostMicros() != 15 || u.GetCurrency() != "EUR" {
		t.Errorf("usage %v", u)
	}
	// A call of which nothing is sent is answered with no request.
	b.set(nil, nil)
	res, err = ask(t.Context(), s, "question", "")
	if err != nil || !slices.Equal(outcomes(res), []string{"broken"}) || len(b.calls()) != 0 {
		t.Errorf("%v %v %q", res, err, b.calls())
	}
	b.set(nil, values(1, 2))
	_, err = ask(t.Context(), s, "question", "one")
	want(t, "too many scores", err, rerank.ReasonKilled, true)
}

func TestARequestThatIsNotTaken(t *testing.T) {
	b := newServer()
	c := config(b, nil)
	c.Limits = rerank.DefaultLimits()
	c.Limits.Candidates, c.Limits.QuestionBytes, c.Limits.PairBytes, c.Limits.CallBytes = 2, 4, 8, 12
	s := service(t, c)
	good := func() *rerankv1alpha1.RerankRequest {
		return &rerankv1alpha1.RerankRequest{Question: "q", Candidates: []string{"c"}, AllowedReach: rerankv1alpha1.Reach_REACH_MACHINE}
	}
	for name, tc := range map[string]struct {
		change        func(*rerankv1alpha1.RerankRequest)
		reason, field string
	}{
		"no question":    {func(r *rerankv1alpha1.RerankRequest) { r.Question = "" }, "schema", "question"},
		"not UTF-8":      {func(r *rerankv1alpha1.RerankRequest) { r.Question = "\xff" }, "schema", "question"},
		"no candidates":  {func(r *rerankv1alpha1.RerankRequest) { r.Candidates = nil }, "schema", "candidates"},
		"no reach":       {func(r *rerankv1alpha1.RerankRequest) { r.AllowedReach = 0 }, "schema", "allowed_reach"},
		"long question":  {func(r *rerankv1alpha1.RerankRequest) { r.Question = "12345" }, "bound", "question"},
		"too many":       {func(r *rerankv1alpha1.RerankRequest) { r.Candidates = []string{"a", "b", "c"} }, "bound", "candidates"},
		"too many bytes": {func(r *rerankv1alpha1.RerankRequest) { r.Candidates = []string{"123456", "123456"} }, "bound", "candidates"},
	} {
		req := good()
		tc.change(req)
		_, err := s.Rerank(t.Context(), connect.NewRequest(req))
		_, reason := rerank.Classify(err)
		var field string
		if cerr, ok := err.(*connect.Error); ok { //nolint:errorlint // the service's own error
			field, _ = refusal.FieldPath(cerr)
		}
		if reason != tc.reason || field != tc.field {
			t.Errorf("%s: %q %q, want %q %q", name, reason, field, tc.reason, tc.field)
		}
	}
	if len(b.calls()) != 0 {
		t.Errorf("sent %q", b.calls())
	}
}

func TestSettingsThatNoDriverStartsWith(t *testing.T) {
	type plain struct{ rerank.Backend }
	for name, change := range map[string]func(*rerank.Config){
		"no backend":                func(c *rerank.Config) { c.Backend = nil },
		"no build":                  func(c *rerank.Config) { c.Build = "" },
		"no model":                  func(c *rerank.Config) { c.Engine.Model = "" },
		"no candidates":             func(c *rerank.Config) { c.Limits.Candidates = 0 },
		"too many candidates":       func(c *rerank.Config) { c.Limits.Candidates = rerank.MaxCandidates + 1 },
		"too many bytes":            func(c *rerank.Config) { c.Limits.CallBytes = rerank.MaxCallBytes + 1 },
		"no question_bytes":         func(c *rerank.Config) { c.Limits.QuestionBytes = 0 },
		"no room beside a question": func(c *rerank.Config) { c.Limits.PairBytes = c.Limits.QuestionBytes },
		"tokens with no counter": func(c *rerank.Config) {
			c.Backend, c.Limits.PairTokens = plain{c.Backend}, 8
		},
		"negative every": func(c *rerank.Config) { c.CheckEvery = -time.Second },
		"a check of one": func(c *rerank.Config) { c.Checks = []rerank.Check{{Question: "q", Candidates: []string{"a"}}} },
		"a check with no question": func(c *rerank.Config) {
			c.Checks = []rerank.Check{{Candidates: []string{"a", "b"}}}
		},
		"a check with no answer": func(c *rerank.Config) {
			c.Checks = []rerank.Check{{Question: "q", Candidates: []string{"a", "b"}, Answer: 2}}
		},
		"a check with an empty text": func(c *rerank.Config) {
			c.Checks = []rerank.Check{{Question: "q", Candidates: []string{"a", ""}}}
		},
	} {
		c := config(newServer(), nil)
		c.Limits = rerank.DefaultLimits()
		change(&c)
		if _, err := rerank.New(c); err == nil {
			t.Errorf("%s: a service", name)
		}
	}
}

func TestSettingsAreCopied(t *testing.T) {
	b := newServer()
	c := config(b, nil)
	c.Limits = rerank.DefaultLimits()
	s := service(t, c)
	c.Limits.Candidates, c.Checks[0].Candidates[0] = 1, "changed"
	if _, err := ask(t.Context(), s, "q", "one", "two"); err != nil {
		t.Fatal(err)
	}
	if got := b.calls()[0]; !slices.Equal(got, []string{"check", "right", "wrong"}) {
		t.Errorf("sent %q", got)
	}
}

func TestTheCheckRunsOnceAndAfterTheServerWasAway(t *testing.T) {
	b := newServer()
	s := service(t, config(b, nil))
	if state(s) != unchecked {
		t.Fatalf("before a call: %v", state(s))
	}
	_, err := ask(t.Context(), s, "q", "one")
	want(t, "the first call", err, "ok", false)
	b.set(nil, nil)
	_, err = ask(t.Context(), s, "q", "two")
	want(t, "the second call", err, "ok", false)
	if len(b.calls()) != 1 || state(s) != checked {
		t.Errorf("%q, %v", b.calls(), state(s))
	}
	for _, reason := range []string{rerank.ReasonEngine, rerank.ReasonKilled, rerank.ReasonSlow} {
		b.set(nil, fails(reason))
		_, err = ask(t.Context(), s, "q", "three")
		want(t, "a failing server", err, reason, true)
		if state(s) != unchecked {
			t.Errorf("after %s: %v", reason, state(s))
		}
		b.set(nil, down)
		_, err = ask(t.Context(), s, "q", "three")
		want(t, "the server is back", err, "ok", false)
		if len(b.calls()) != 2 || state(s) != checked {
			t.Errorf("after %s: not checked again: %q", reason, b.calls())
		}
	}
	// These say nothing about which server answers.
	for _, reason := range []string{rerank.ReasonQuota, rerank.ReasonDenied, rerank.ReasonDeclined, rerank.ReasonUnfit, rerank.ReasonBound} {
		b.set(nil, fails(reason))
		_, err = ask(t.Context(), s, "q", "four")
		want(t, reason, err, reason, true)
		if state(s) != checked {
			t.Errorf("after %s: %v", reason, state(s))
		}
	}
	b.set(nil, gives(rerank.Score{Refused: rerank.ReasonKilled}))
	_, err = ask(t.Context(), s, "q", "five")
	// The call has a killed candidate, so it checks once more before it answers.
	if err != nil || len(b.calls()) != 2 || state(s) != checked {
		t.Errorf("a killed candidate: %v %q %v", err, b.calls(), state(s))
	}
}

func TestAFailedCheckDeniesEveryCallUntilOnePasses(t *testing.T) {
	for why, answer := range map[string]does{
		"the other order": values(0, 1),
		"equal scores":    values(1, 1),
		"not a number":    values(float32(math.NaN()), 0),
		"infinite":        values(float32(math.Inf(1)), 0),
		"a refused text":  gives(rerank.Score{Value: 1}, rerank.Score{Refused: rerank.ReasonBound}),
		"all refused":     fails(rerank.ReasonBound),
		"killed, then wrong": func(ctx context.Context, q string, c []string) (rerank.Output, error) {
			return gives(rerank.Score{Refused: rerank.ReasonKilled}, rerank.Score{Value: float32(math.NaN())})(ctx, q, c)
		},
	} {
		var logs bytes.Buffer
		b := newServer()
		b.check = answer
		s := service(t, config(b, &logs))
		for _, c := range []string{"private-mark", ""} {
			_, err := ask(t.Context(), s, "q", c)
			want(t, why, err, rerank.ReasonDenied, true)
		}
		if state(s) != failed || len(b.calls()) != 2 {
			t.Errorf("%s: %v, %q: the check runs at each call and no candidate is sent", why, state(s), b.calls())
		}
		if !strings.Contains(logs.String(), "does not order plain texts right") || strings.Contains(logs.String(), "private-mark") {
			t.Errorf("%s: the log %s", why, logs.String())
		}
		// A server that is away after a failed check is denied still: waiting repairs nothing.
		b.set(fails(rerank.ReasonEngine), nil)
		_, err := ask(t.Context(), s, "q", "one")
		want(t, why+", then away", err, rerank.ReasonDenied, true)
		b.set(down, nil)
		_, err = ask(t.Context(), s, "q", "one")
		want(t, why+", repaired", err, "ok", false)
		if state(s) != checked {
			t.Errorf("%s: %v", why, state(s))
		}
	}
}

func TestACheckThatCannotRun(t *testing.T) {
	for name, tc := range map[string]struct {
		does   does
		reason string
	}{
		"engine":     {fails(rerank.ReasonEngine), "engine"},
		"slow":       {fails(rerank.ReasonSlow), "engine"},
		"killed":     {fails(rerank.ReasonKilled), "killed"},
		"quota":      {fails(rerank.ReasonQuota), "quota"},
		"denied":     {fails(rerank.ReasonDenied), "denied"},
		"one killed": {gives(rerank.Score{Value: 1}, rerank.Score{Refused: rerank.ReasonKilled}), "killed"},
		"one score":  {values(1), "killed"},
	} {
		b := newServer()
		b.check = tc.does
		s := service(t, config(b, &bytes.Buffer{}))
		_, err := ask(t.Context(), s, "q", "one")
		want(t, name, err, tc.reason, true)
		if state(s) != unchecked || len(b.calls()) != 1 {
			t.Errorf("%s: %v %q", name, state(s), b.calls())
		}
	}
}

func TestWithNoChecksTheStateStaysUnchecked(t *testing.T) {
	b := newServer()
	c := config(b, nil)
	c.Checks = nil
	s := service(t, c)
	_, err := ask(t.Context(), s, "q", "one")
	want(t, "a call", err, "ok", false)
	if state(s) != unchecked || len(b.calls()) != 1 {
		t.Errorf("%v %q", state(s), b.calls())
	}
}

func TestAPassGetsOld(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	b := newServer()
	s := service(t, config(b, &bytes.Buffer{}))
	rerank.SetClock(s, func() time.Time { return now })
	one := func(what, reason string, requests int) {
		t.Helper()
		b.set(nil, nil)
		_, err := ask(t.Context(), s, "q", "one")
		want(t, what, err, reason, reason != "ok")
		if len(b.calls()) != requests {
			t.Errorf("%s: %q", what, b.calls())
		}
	}
	one("first", "ok", 2)
	now = now.Add(rerank.DefaultCheckEvery)
	one("just in time", "ok", 1)
	now = now.Add(time.Nanosecond)
	one("too old", "ok", 2)
	now = now.Add(24 * time.Hour)
	if state(s) != checked {
		t.Errorf("an old pass is said to be %v", state(s))
	}
	b.set(values(0, 1), nil)
	one("another model", "denied", 1)
}

// A call is at work while the server is lost: it checks before it answers.
func TestACallAtWorkWhileTheServerIsLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newServer()
		s := service(t, config(b, &bytes.Buffer{}))
		in, release := make(chan struct{}), make(chan struct{})
		b.set(nil, func(ctx context.Context, q string, c []string) (rerank.Output, error) {
			if q == "away" {
				return fails(rerank.ReasonEngine)(ctx, q, c)
			}
			close(in)
			<-release
			return down(ctx, q, c)
		})
		long := make(chan error, 1)
		go func() {
			_, err := ask(context.Background(), s, "long", "one")
			long <- err
		}()
		<-in
		_, err := ask(t.Context(), s, "away", "one")
		want(t, "the other call", err, rerank.ReasonEngine, true)
		b.set(values(0, 1), nil) // another model answers now
		close(release)
		want(t, "the call at work", <-long, rerank.ReasonDenied, true)
		if state(s) != failed {
			t.Errorf("%v", state(s))
		}
	})
}

func TestTheTokensOfAPair(t *testing.T) {
	// A token is a byte here.
	limited := func(b *server) *rerank.Service {
		c := config(b, &bytes.Buffer{})
		c.Checks = nil
		c.Limits = rerank.DefaultLimits()
		c.Limits.PairTokens = 6
		return service(t, c)
	}
	b := newServer()
	s := limited(b)
	res, err := ask(t.Context(), s, "qqq", "a", "long one", "bb")
	if err != nil || !slices.Equal(outcomes(res), []string{"", "bound", ""}) {
		t.Fatalf("%v %v", res, err)
	}
	if got := b.calls(); !slices.Equal(got[0], []string{"qqq", "a", "bb"}) {
		t.Errorf("sent %q", got)
	}
	// The question alone is over the limit: the call is refused and no candidate is blamed.
	b.set(nil, nil)
	_, err = ask(t.Context(), s, "qqqqqqq", "a", "bb")
	want(t, "a long question", err, rerank.ReasonBound, true)
	if len(b.calls()) != 0 {
		t.Errorf("sent %q", b.calls())
	}

	// A count that fails for one candidate refuses it only if the question with "a" can still be counted.
	for _, broken := range []bool{false, true} {
		b := newServer()
		b.tokens = func(_, c string) (uint64, error) {
			if c == "bad" || broken {
				return 0, model.Refuse(rerank.ReasonKilled, nil)
			}
			return 1, nil
		}
		res, err := ask(t.Context(), limited(b), "q", "bad", "good")
		if broken {
			want(t, "a broken counter", err, rerank.ReasonKilled, false)
		} else if err != nil || !slices.Equal(outcomes(res), []string{"killed", ""}) {
			t.Errorf("a bad candidate: %v %v", res, err)
		}
	}
	b.tokens = func(string, string) (uint64, error) { return 0, model.Refuse(rerank.ReasonEngine, nil) }
	_, err = ask(t.Context(), limited(b), "q", "one")
	want(t, "a counter that is away", err, rerank.ReasonEngine, false)
}

func TestTheDeadlineOfACall(t *testing.T) {
	late := func(ctx context.Context, _ string, _ []string) (rerank.Output, error) {
		<-ctx.Done()
		return rerank.Output{}, model.Refuse(rerank.ReasonEngine, nil)
	}
	for name, tc := range map[string]struct {
		check, call does
		reason      string
		attempt     bool
	}{
		"before anything was sent": {nil, late, "engine", false},
		"after the check":          {down, late, "slow", true},
	} {
		synctest.Test(t, func(t *testing.T) {
			b := newServer()
			b.set(tc.check, tc.call)
			c := config(b, &bytes.Buffer{})
			if tc.check == nil {
				c.Checks = nil
			}
			c.Limits = rerank.DefaultLimits()
			c.Limits.WallMs = 1000
			_, err := ask(t.Context(), service(t, c), "q", "one")
			want(t, name, err, tc.reason, tc.attempt)
		})
	}
}

func TestTheLogHasOneLineForEachChange(t *testing.T) {
	var logs bytes.Buffer
	b := newServer()
	b.check = fails(rerank.ReasonEngine)
	s := service(t, config(b, &logs))
	lines := func(what string, n int, holds string) {
		t.Helper()
		for range 3 {
			_, _ = ask(t.Context(), s, "private question", "private text")
		}
		got := strings.Split(strings.TrimSpace(logs.String()), "\n")
		if len(got) != n || !strings.Contains(got[len(got)-1], holds) {
			t.Errorf("%s: %d lines, want %d with %q:\n%s", what, len(got), n, holds, logs.String())
		}
		if strings.Contains(logs.String(), "private") {
			t.Errorf("%s: a text in the log: %s", what, logs.String())
		}
	}
	lines("away", 1, "reason=engine")
	b.set(fails(rerank.ReasonQuota), nil)
	lines("another reason", 2, "reason=quota")
	b.set(values(0, 1), nil)
	lines("wrong", 3, "failed=order")
}

func TestARequestOverOneMessageIsNotRead(t *testing.T) {
	_, h := service(t, config(newServer(), nil)).Handler()
	srv := httptest.NewServer(h)
	defer srv.Close()
	c := rerankv1alpha1connect.NewRerankServiceClient(srv.Client(), srv.URL)
	_, err := c.Rerank(t.Context(), connect.NewRequest(&rerankv1alpha1.RerankRequest{
		Question: "q", Candidates: []string{strings.Repeat("x", model.ReadMaxBytes)}, AllowedReach: rerankv1alpha1.Reach_REACH_MACHINE,
	}))
	if _, reason := rerank.Classify(err); connect.CodeOf(err) != connect.CodeResourceExhausted || reason != "" {
		t.Errorf("%v", err)
	}
}
