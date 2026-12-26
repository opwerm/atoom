package embed_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/embed"
	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
	"atoom.id/model"
)

// server is a backend whose next answers a test sets.
type server struct {
	mu   sync.Mutex
	got  [][]string
	does func(ctx context.Context, texts []string) (embed.Output, error)
}

func (s *server) Embed(ctx context.Context, texts []string) (embed.Output, error) {
	s.mu.Lock()
	s.got = append(s.got, slices.Clone(texts))
	does := s.does
	s.mu.Unlock()
	return does(ctx, texts)
}

func (s *server) set(f func(context.Context, []string) (embed.Output, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.does, s.got = f, nil
}

func (s *server) calls() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.got
}

func count(n uint64) *uint64 { return &n }

// gives answers every text with the vector, and counts 5 tokens in a request.
func gives(v ...float32) func(context.Context, []string) (embed.Output, error) {
	return func(_ context.Context, texts []string) (embed.Output, error) {
		out := embed.Output{Usage: model.Usage{InputTokens: count(5), OutputTokens: count(0)}}
		for range texts {
			out.Items = append(out.Items, embed.Embedding{Vector: slices.Clone(v)})
		}
		return out, nil
	}
}

// fails refuses the whole request, as a client does that sent it.
func fails(reason string) func(context.Context, []string) (embed.Output, error) {
	return func(context.Context, []string) (embed.Output, error) {
		return embed.Output{}, model.Refuse(reason, &model.Attempt{Usage: model.Usage{InputTokens: count(1), OutputTokens: count(0)}})
	}
}

// config has a model of two dimensions and one reference text, whose vector is (1, 0).
func config(s embed.Backend, logs *bytes.Buffer) embed.Config {
	c := embed.Config{
		Backend: s, Model: embed.Model{Name: "m", Dimensions: 2, QuestionPrefix: "q: ", DocumentPrefix: "d: "},
		Engine: model.Engine{Name: "e", Version: "1", Model: "m", Service: "local"}, Build: "b",
		Data:      model.DataFlow{Reach: model.ReachMachine},
		Price:     &model.Price{Currency: "EUR", InputPerMillionMicros: 1_000_000},
		Reference: []embed.Reference{{Text: "reference", Vector: []float32{3, 0}}},
	}
	if logs != nil {
		c.Logger = slog.New(slog.NewTextHandler(logs, nil))
	}
	return c
}

func service(t *testing.T, c embed.Config) *embed.Service {
	t.Helper()
	s, err := embed.New(c)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func ask(ctx context.Context, s *embed.Service, role embedv1alpha1.Role, texts ...string) (*embedv1alpha1.EmbedResponse, error) {
	res, err := s.Embed(ctx, connect.NewRequest(&embedv1alpha1.EmbedRequest{
		Texts: texts, Role: role, AllowedReach: embedv1alpha1.Reach_REACH_MACHINE,
	}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func documents(t *testing.T, s *embed.Service, texts ...string) (*embedv1alpha1.EmbedResponse, error) {
	t.Helper()
	return ask(t.Context(), s, embedv1alpha1.Role_ROLE_DOCUMENT, texts...)
}

func check(s *embed.Service) embedv1alpha1.SpaceCheck {
	res, _ := s.Capabilities(context.Background(), nil)
	return res.Msg.GetSpaceCheck()
}

const (
	checked   = embedv1alpha1.SpaceCheck_SPACE_CHECK_CHECKED
	unchecked = embedv1alpha1.SpaceCheck_SPACE_CHECK_UNCHECKED
	failed    = embedv1alpha1.SpaceCheck_SPACE_CHECK_FAILED
)

// outcome is the reason of a call, "ok" for an answer, and whether it has an attempt.
func outcome(err error) (string, bool) {
	if err == nil {
		return "ok", false
	}
	_, reason := embed.Classify(err)
	_, attempt := embed.AttemptOf(err)
	return reason, attempt
}

func want(t *testing.T, what string, err error, reason string, attempt bool) {
	t.Helper()
	if got, a := outcome(err); got != reason || a != attempt {
		t.Errorf("%s: %q (attempt %v), want %q (%v): %v", what, got, a, reason, attempt, err)
	}
}

func TestTheSpaceIsCheckedOnceAndAfterTheServerWasAway(t *testing.T) {
	b := &server{does: gives(1, 0)}
	s := service(t, config(b, nil))
	if check(s) != unchecked {
		t.Fatalf("before a call: %v", check(s))
	}
	res, err := documents(t, s, "one")
	want(t, "the first call", err, "ok", false)
	// The reference text goes as it is, a text of the host with the prefix of its role; both requests are counted.
	if got := b.calls(); len(got) != 2 || got[0][0] != "reference" || got[1][0] != "d: one" || check(s) != checked {
		t.Fatalf("sent %q, %v", got, check(s))
	}
	if u := res.GetUsage(); u.GetInputTokens() != 10 || u.GetCostMicros() != 10 {
		t.Errorf("usage %v", u)
	}
	b.set(gives(1, 0))
	_, err = ask(t.Context(), s, embedv1alpha1.Role_ROLE_QUESTION, "two")
	want(t, "the second call", err, "ok", false)
	if got := b.calls(); len(got) != 1 || got[0][0] != "q: two" {
		t.Errorf("sent %q", got)
	}
	for _, reason := range []string{embed.ReasonEngine, embed.ReasonKilled} {
		b.set(fails(reason))
		_, err = documents(t, s, "three")
		want(t, "a failing server", err, reason, true)
		if check(s) != unchecked {
			t.Errorf("after %s: %v", reason, check(s))
		}
		b.set(gives(1, 0))
		_, err = documents(t, s, "three")
		want(t, "the server is back", err, "ok", false)
		if len(b.calls()) != 2 || check(s) != checked {
			t.Errorf("not checked again: %q", b.calls())
		}
	}
}

func TestAFailedCheckDeniesEveryCallUntilOnePasses(t *testing.T) {
	for why, answer := range map[string]func(context.Context, []string) (embed.Output, error){
		"similarity": gives(0.8, 0.6),
		"dimensions": gives(1, 0, 0),
		"no vector":  gives(0, 0),
		"refused": func(context.Context, []string) (embed.Output, error) {
			return embed.Output{Items: []embed.Embedding{{Refused: embed.ReasonUnfit}}}, nil
		},
	} {
		var logs bytes.Buffer
		b := &server{does: answer}
		s := service(t, config(b, &logs))
		for _, text := range []string{"one", ""} {
			_, err := documents(t, s, text)
			want(t, why, err, embed.ReasonDenied, true)
		}
		if check(s) != failed || len(b.calls()) != 2 {
			t.Errorf("%s: %v, %d requests: the check runs at each call and no text is sent", why, check(s), len(b.calls()))
		}
		if !strings.Contains(logs.String(), "not the model of this space") || strings.Contains(logs.String(), "one") {
			t.Errorf("%s: the log %s", why, logs.String())
		}
		// A server that is away after a failed check is denied still: waiting repairs nothing.
		b.set(fails(embed.ReasonEngine))
		_, err := documents(t, s, "one")
		want(t, why+", then away", err, embed.ReasonDenied, true)
		b.set(gives(1, 0))
		_, err = documents(t, s, "one")
		want(t, why+", then repaired", err, "ok", false)
		if check(s) != checked {
			t.Errorf("%s: %v after the repair", why, check(s))
		}
	}
}

func TestACheckThatCannotRunIsNoFailure(t *testing.T) {
	for _, reason := range []string{embed.ReasonEngine, embed.ReasonKilled, embed.ReasonQuota} {
		b := &server{does: fails(reason)}
		s := service(t, config(b, nil))
		_, err := documents(t, s, "one")
		want(t, reason, err, reason, true)
		if check(s) != unchecked || len(b.calls()) != 1 {
			t.Errorf("%s: %v, %d requests", reason, check(s), len(b.calls()))
		}
	}
	// A reference text that the server fails on says nothing about the model.
	b := &server{does: func(context.Context, []string) (embed.Output, error) {
		return embed.Output{Items: []embed.Embedding{{Refused: embed.ReasonKilled}}}, nil
	}}
	s := service(t, config(b, nil))
	_, err := documents(t, s, "one")
	want(t, "killed reference", err, embed.ReasonKilled, true)
	if check(s) != unchecked {
		t.Errorf("%v", check(s))
	}
}

func TestAWrongNumberOfDimensionsIsAWrongModel(t *testing.T) {
	// Without reference vectors nothing can check again, so the space is not marked.
	c := config(&server{does: gives(1, 0, 0)}, &bytes.Buffer{})
	c.Reference = nil
	s := service(t, c)
	_, err := documents(t, s, "one", "two")
	want(t, "no reference", err, embed.ReasonDenied, true)
	if check(s) != unchecked {
		t.Errorf("%v", check(s))
	}
	b := &server{does: gives(1, 0)}
	s = service(t, config(b, &bytes.Buffer{}))
	_, err = documents(t, s, "one")
	want(t, "a good server", err, "ok", false)
	b.set(gives(1))
	_, err = documents(t, s, "one")
	want(t, "another model", err, embed.ReasonDenied, true)
	if check(s) != failed {
		t.Errorf("%v", check(s))
	}
}

func TestVectorsAreMadeOfLengthOne(t *testing.T) {
	inf, nan := float32(math.Inf(1)), float32(math.NaN())
	b := &server{does: func(context.Context, []string) (embed.Output, error) {
		return embed.Output{Items: []embed.Embedding{
			{Vector: []float32{3, 4}}, {Vector: []float32{0, 0}}, {Vector: []float32{inf, 0}}, {Vector: []float32{nan, 1}},
			{Refused: embed.ReasonDeclined}, {Refused: "a message of the server"}, {},
		}}, nil
	}}
	c := config(b, nil)
	c.Reference = nil
	res, err := documents(t, service(t, c), "a", "b", "c", "d", "e", "f", "g")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range res.GetItems() {
		got = append(got, it.GetRefused())
	}
	if !slices.Equal(got, []string{"", "unfit", "unfit", "unfit", "declined", "killed", "killed"}) {
		t.Errorf("refused %q", got)
	}
	if v := res.GetItems()[0].GetVector().GetValues(); !slices.Equal(v, []float32{0.6, 0.8}) {
		t.Errorf("%v", v)
	}
	// No count of tokens was given, so none and no cost is made up.
	if u := res.GetUsage(); u.InputTokens != nil || u.CostMicros != nil {
		t.Errorf("usage %v", u)
	}
}

// counter is a server that counts the bytes as tokens, and fails on the word "bad".
type counter struct {
	*server
	away, dies bool   // dies: away for every text but "bad"
	broken     string // the reason every count fails with
}

func (c counter) Tokens(_ context.Context, text string) (uint64, error) {
	switch {
	case c.broken != "":
		return 0, model.Refuse(c.broken, nil)
	case c.away || c.dies && !strings.Contains(text, "bad"):
		return 0, model.Refuse(model.ReasonEngine, nil)
	case strings.Contains(text, "bad"):
		return 0, model.Refuse(model.ReasonKilled, nil)
	}
	return uint64(len(text)), nil
}

func TestTokensAreCountedWithThePrefix(t *testing.T) {
	b := &server{does: gives(1, 0)}
	c := config(counter{server: b}, nil)
	c.Reference, c.Limits = nil, embed.DefaultLimits()
	c.Limits.TextTokens = 8
	res, err := documents(t, service(t, c), "12345", "123456", "bad", "ok")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range res.GetItems() {
		got = append(got, it.GetRefused())
	}
	if !slices.Equal(got, []string{"", "bound", "killed", ""}) || !slices.Equal(b.calls()[0], []string{"d: 12345", "d: ok"}) {
		t.Errorf("refused %q, sent %q", got, b.calls())
	}
	c.Backend = counter{server: b, away: true}
	_, err = documents(t, service(t, c), "one")
	want(t, "a counter that is away", err, embed.ReasonEngine, false)
	// A server that is gone after it failed on a text fails the call as killed, not each of the other texts.
	c.Backend = counter{server: b, dies: true}
	_, err = documents(t, service(t, c), "bad", "one")
	want(t, "a counter that dies", err, embed.ReasonKilled, false)
}

// A count that fails for every text fails the call: no text is blamed before a count of "a" works.
func TestABrokenTokenizerFailsTheCall(t *testing.T) {
	for broken, reason := range map[string]string{
		model.ReasonKilled: embed.ReasonKilled, model.ReasonEngine: embed.ReasonEngine, model.ReasonDenied: embed.ReasonDenied,
	} {
		b := &server{does: gives(1, 0)}
		c := config(counter{server: b, broken: broken}, nil)
		c.Reference, c.Limits = nil, embed.DefaultLimits()
		c.Limits.TextTokens = 100
		res, err := documents(t, service(t, c), "one", "two")
		want(t, broken, err, reason, false)
		if res != nil || len(b.calls()) != 0 {
			t.Errorf("%s: %v, sent %q", broken, res, b.calls())
		}
	}
}

// probes counts with a function, and keeps the texts it was asked to count.
type probes struct {
	*server
	asked *[]string
	does  func(nth int, text string) error
}

func (p probes) Tokens(_ context.Context, text string) (uint64, error) {
	*p.asked = append(*p.asked, text)
	return 1, p.does(len(*p.asked), text)
}

// One count of "a" for each killed text, and what it says: the call fails with its reason where that says more.
func TestTheProbeOfAKilledCount(t *testing.T) {
	killed, gone := model.Refuse(model.ReasonKilled, nil), model.Refuse(model.ReasonEngine, nil)
	for name, tc := range map[string]struct {
		does  func(nth int, text string) error
		want  string
		asked []string
	}{
		"a text alone": {func(_ int, text string) error {
			if text == "d: bad" {
				return killed
			}
			return nil
		}, "ok", []string{"d: one", "d: bad", "a", "d: bad", "a", "d: two"}},
		"the probe has a quota": {func(_ int, text string) error {
			switch text {
			case "d: bad":
				return killed
			case "a":
				return model.Refuse(model.ReasonQuota, nil)
			}
			return nil
		}, embed.ReasonQuota, []string{"d: one", "d: bad", "a"}},
		// The probe passed, so the server that is gone later was not stopped by the text.
		"gone after a good probe": {func(_ int, text string) error {
			switch text {
			case "d: bad":
				return killed
			case "d: two":
				return gone
			}
			return nil
		}, embed.ReasonEngine, []string{"d: one", "d: bad", "a", "d: bad", "a", "d: two"}},
		"dies on a text": {func(nth int, _ string) error {
			switch {
			case nth == 2:
				return killed
			case nth > 2:
				return gone
			}
			return nil
		}, embed.ReasonKilled, []string{"d: one", "d: bad", "a"}},
	} {
		var asked []string
		c := config(probes{server: &server{does: gives(1, 0)}, asked: &asked, does: tc.does}, nil)
		c.Reference, c.Limits = nil, embed.DefaultLimits()
		c.Limits.TextTokens = 100
		res, err := documents(t, service(t, c), "one", "bad", "bad", "two")
		if got, _ := outcome(err); got != tc.want || !slices.Equal(asked, tc.asked) {
			t.Errorf("%s: %q, asked %q", name, got, asked)
		}
		if tc.want != "ok" {
			if res != nil {
				t.Errorf("%s: a part of an answer", name)
			}
			continue
		}
		var got []string
		for _, it := range res.GetItems() {
			got = append(got, it.GetRefused())
		}
		if !slices.Equal(got, []string{"", "killed", "killed", ""}) {
			t.Errorf("%s: refused %q", name, got)
		}
	}
}

func TestTheReasonsOfAFailedCall(t *testing.T) {
	// late answers after the wall time, with what a client says of it.
	late := func(err error) func(context.Context, []string) (embed.Output, error) {
		return func(ctx context.Context, _ []string) (embed.Output, error) {
			<-ctx.Done()
			return embed.Output{}, err
		}
	}
	for name, tc := range map[string]struct {
		does    func(context.Context, []string) (embed.Output, error)
		reason  string
		attempt bool
	}{
		"away": {func(context.Context, []string) (embed.Output, error) {
			return embed.Output{}, model.Refuse("engine", nil)
		}, "engine", false},
		"an error with no reason":    {func(context.Context, []string) (embed.Output, error) { return embed.Output{}, errors.New("secret") }, "killed", false},
		"a word of another kind":     {fails("busy"), "killed", true},
		"refused account":            {fails("denied"), "denied", true},
		"too few items":              {func(context.Context, []string) (embed.Output, error) { return embed.Output{}, nil }, "killed", true},
		"nothing sent in the time":   {late(model.Refuse("engine", nil)), "engine", false},
		"the client says it is slow": {late(model.Refuse("slow", &model.Attempt{})), "slow", true},
		"a plain error at the end":   {late(context.DeadlineExceeded), "engine", false},
	} {
		c := config(&server{does: tc.does}, nil)
		c.Reference, c.Limits = nil, embed.DefaultLimits()
		c.Limits.WallMs = 100
		_, err := documents(t, service(t, c), "text of the host")
		want(t, name, err, tc.reason, tc.attempt)
		if err != nil && (strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "host")) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Once the check was sent, the time that ran out is the call's.
	b := &server{}
	b.does = func(ctx context.Context, texts []string) (embed.Output, error) {
		if texts[0] == "reference" {
			return gives(1, 0)(ctx, texts)
		}
		return late(model.Refuse("engine", nil))(ctx, texts)
	}
	c := config(b, nil)
	c.Limits = embed.DefaultLimits()
	c.Limits.WallMs = 100
	_, err := documents(t, service(t, c), "one")
	want(t, "after the check", err, embed.ReasonSlow, true)
}

func TestAQuotaSaysHowLongToWait(t *testing.T) {
	b := &server{does: func(context.Context, []string) (embed.Output, error) {
		return embed.Output{}, model.Refuse(model.ReasonQuota, &model.Attempt{RetryAfter: 2 * time.Second})
	}}
	_, err := documents(t, service(t, config(b, nil)), "one")
	a, ok := embed.AttemptOf(err)
	if !ok || a.GetRetryAfterMs() != 2000 || a.GetBuild() != "b/"+embed.SpaceName(config(b, nil).Model) || a.GetEngine().GetName() != "e" {
		t.Errorf("%v: attempt %v", err, a)
	}
}

func TestSettingsThatNoDriverMayStartWith(t *testing.T) {
	good := config(&server{}, nil)
	for name, change := range map[string]func(*embed.Config){
		"no backend":             func(c *embed.Config) { c.Backend = nil },
		"no dimensions":          func(c *embed.Config) { c.Model.Dimensions = 0 },
		"no build":               func(c *embed.Config) { c.Build = "" },
		"no engine version":      func(c *embed.Config) { c.Engine.Version = "" },
		"no reach":               func(c *embed.Config) { c.Data.Reach = 0 },
		"no limits":              func(c *embed.Config) { c.Limits = &embedv1alpha1.Limits{} },
		"tokens with no counter": func(c *embed.Config) { c.Limits = embed.DefaultLimits(); c.Limits.TextTokens = 1 },
		"calls over one message": func(c *embed.Config) { c.Limits = embed.DefaultLimits(); c.Limits.CallBytes = embed.MaxCallBytes + 1 },
		"answers over one message": func(c *embed.Config) {
			c.Model.Dimensions = 4096
			c.Limits = embed.DefaultLimits()
			c.Limits.Texts = 512
		},
		"a reference of other size": func(c *embed.Config) { c.Reference = []embed.Reference{{Text: "t", Vector: []float32{1}}} },
		"a reference of zeros":      func(c *embed.Config) { c.Reference = []embed.Reference{{Text: "t", Vector: []float32{0, 0}}} },
		"a similarity over 1":       func(c *embed.Config) { c.Similarity = 2 },
	} {
		c := good
		change(&c)
		if _, err := embed.New(c); err == nil {
			t.Errorf("%s: a service", name)
		}
	}
}
