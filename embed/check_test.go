package embed_test

import (
	"bytes"
	"context"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"

	"atoom.id/embed"
	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
	"atoom.id/model"
)

type does = func(context.Context, []string) (embed.Output, error)

const (
	question = embedv1alpha1.Role_ROLE_QUESTION
	document = embedv1alpha1.Role_ROLE_DOCUMENT
)

// items answers with these items, whatever was sent.
func items(e ...embed.Embedding) does {
	return func(context.Context, []string) (embed.Output, error) { return embed.Output{Items: e}, nil }
}

// scripted is a server with one answer for the reference texts and one for each text of a call, which a test may change and hold.
type scripted struct {
	mu        sync.Mutex
	reference does
	text      map[string]does // by what is sent; none: a good vector
	tokens    func(string) (uint64, error)
	checks    int // requests with the reference texts
}

func script() *scripted { return &scripted{reference: gives(1, 0), text: map[string]does{}} }

func (s *scripted) Embed(ctx context.Context, texts []string) (embed.Output, error) {
	s.mu.Lock()
	f := s.text[texts[0]]
	if strings.HasPrefix(texts[0], "reference") {
		f = s.reference
		s.checks++
	}
	s.mu.Unlock()
	if f == nil {
		f = gives(1, 0)
	}
	return f(ctx, texts)
}

func (s *scripted) Tokens(_ context.Context, text string) (uint64, error) {
	s.mu.Lock()
	f := s.tokens
	s.mu.Unlock()
	if f == nil {
		return 1, nil
	}
	return f(text)
}

func (s *scripted) set(text string, f does) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.text[text] = f
}

func (s *scripted) setReference(f does) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reference = f
}

func (s *scripted) checked() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checks
}

// held answers as then does, once release is closed; in is closed when the request arrived. It takes one request.
func held(then does) (f does, in, release chan struct{}) {
	in, release = make(chan struct{}), make(chan struct{})
	return func(ctx context.Context, texts []string) (embed.Output, error) {
		close(in)
		<-release
		return then(ctx, texts)
	}, in, release
}

// call runs beside the test.
func call(s *embed.Service, role embedv1alpha1.Role, text string) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := ask(context.Background(), s, role, text)
		done <- err
	}()
	return done
}

// passed is a service that has passed its check, over a server that a test drives.
func passed(t *testing.T, change func(*embed.Config)) (*embed.Service, *scripted) {
	t.Helper()
	b := script()
	c := config(b, &bytes.Buffer{})
	c.Limits = embed.DefaultLimits()
	c.Limits.TextTokens = 100
	if change != nil {
		change(&c)
	}
	s := service(t, c)
	_, err := documents(t, s, "first")
	want(t, "the first call", err, "ok", false)
	return s, b
}

var wrongServer = gives(0, 1)

func TestAServerThatMayBeAnotherOneIsCheckedAgain(t *testing.T) {
	late := func(reason string) does {
		return func(ctx context.Context, _ []string) (embed.Output, error) {
			<-ctx.Done()
			return embed.Output{}, model.Refuse(reason, &model.Attempt{})
		}
	}
	tokens := func(reason string) func(*scripted) {
		return func(b *scripted) {
			b.tokens = func(text string) (uint64, error) {
				if text == "a" { // the probe of a killed count
					return 1, nil
				}
				return 0, model.Refuse(reason, nil)
			}
		}
	}
	text := func(f does) func(*scripted) { return func(b *scripted) { b.set("d: x", f) } }
	// inCall: the call itself has vectors or items to give, so it checks before it answers.
	for name, tc := range map[string]struct {
		make   func(*scripted)
		reason string
		inCall bool
	}{
		"a request that is engine":          {text(fails(embed.ReasonEngine)), "engine", false},
		"a request that is killed":          {text(fails(embed.ReasonKilled)), "killed", false},
		"a request that the client is slow": {text(late("slow")), "slow", false},
		"a request that ends in engine":     {text(late("engine")), "slow", false},
		"an answer with too many items":     {text(items(embed.Embedding{}, embed.Embedding{})), "killed", false},
		"an answer with no items":           {text(items()), "killed", false},
		"a counter that is away":            {tokens(embed.ReasonEngine), "engine", false},
		"a text the counter fails on":       {tokens(embed.ReasonKilled), "denied", true},
		"an item that is killed":            {text(items(embed.Embedding{Refused: embed.ReasonKilled})), "denied", true},
		"an item with a word of no kind":    {text(items(embed.Embedding{Refused: "what"})), "denied", true},
		"an item with no vector":            {text(items(embed.Embedding{})), "denied", true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, b := passed(t, nil)
				tc.make(b)
				b.setReference(wrongServer)
				before := b.checked()
				_, err := documents(t, s, "x")
				if got, _ := outcome(err); got != tc.reason {
					t.Fatalf("the call: %q, want %q: %v", got, tc.reason, err)
				}
				if tc.inCall {
					if check(s) != failed || b.checked() != before+1 {
						t.Errorf("%v after %d checks", check(s), b.checked()-before)
					}
					return
				}
				if check(s) != unchecked {
					t.Errorf("%v", check(s))
				}
				b.tokens = nil
				_, err = documents(t, s, "next")
				want(t, "the next call", err, embed.ReasonDenied, true)
			})
		})
	}
}

func TestOtherRefusalsLeaveThePassGood(t *testing.T) {
	for _, reason := range []string{embed.ReasonQuota, embed.ReasonDenied, embed.ReasonDeclined, embed.ReasonUnfit, embed.ReasonBound} {
		s, b := passed(t, nil)
		b.set("d: x", fails(reason))
		_, err := documents(t, s, "x")
		want(t, reason, err, reason, true)
		if check(s) != checked {
			t.Errorf("after %s: %v", reason, check(s))
		}
	}
}

// A call is at work while the server is lost: it checks before it answers.
func TestACallAtWorkWhileTheServerIsLost(t *testing.T) {
	for name, tc := range map[string]struct {
		reference does // what the check of the call gets
		reason    string
		attempt   bool
		state     embedv1alpha1.SpaceCheck
	}{
		"the same server":      {gives(1, 0), "ok", false, checked},
		"another model":        {wrongServer, "denied", true, failed},
		"the check cannot run": {fails(embed.ReasonEngine), "engine", true, unchecked},
		"the check is slow":    {fails(embed.ReasonSlow), "engine", true, unchecked},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, b := passed(t, nil)
				f, in, release := held(gives(0, 1))
				b.set("d: long", f)
				long := call(s, document, "long")
				<-in
				b.set("q: q", fails(embed.ReasonEngine))
				_, err := ask(t.Context(), s, question, "q")
				want(t, "the question", err, embed.ReasonEngine, true)
				b.setReference(tc.reference)
				before := b.checked()
				close(release)
				want(t, name, <-long, tc.reason, tc.attempt)
				if b.checked() != before+1 || check(s) != tc.state {
					t.Errorf("%d checks, %v", b.checked()-before, check(s))
				}
			})
		})
	}
}

// Another call finds the server wrong while this one is at work, and no server was seen away since.
func TestACallAtWorkWhenTheCheckFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, b := passed(t, nil)
		f, in, release := held(gives(0, 1))
		b.set("d: long", f)
		long := call(s, document, "long")
		<-in
		b.set("q: q", gives(1)) // another number of dimensions
		_, err := ask(t.Context(), s, question, "q")
		want(t, "the question", err, embed.ReasonDenied, true)
		b.setReference(wrongServer)
		before := b.checked()
		close(release)
		want(t, "the call at work", <-long, embed.ReasonDenied, true)
		if b.checked() != before+1 || check(s) != failed {
			t.Errorf("%d checks, %v", b.checked()-before, check(s))
		}
	})
}

// lost makes a service whose next call runs a check, with a call "d: long" held at the server.
func lost(t *testing.T, long does) (s *embed.Service, b *scripted, done <-chan error, release chan struct{}) {
	t.Helper()
	s, b = passed(t, nil)
	f, in, release := held(long)
	b.set("d: long", f)
	done = call(s, document, "long")
	<-in
	b.set("q: away", fails(embed.ReasonEngine))
	_, err := ask(t.Context(), s, question, "away")
	want(t, "away", err, embed.ReasonEngine, true)
	return s, b, done, release
}

// A pass counts from before the reference texts were sent.
func TestAServerLostWhileTheCheckRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, b, long, die := lost(t, fails(embed.ReasonKilled))
		f, in, release := held(gives(1, 0))
		b.setReference(f)
		x := call(s, question, "x")
		<-in
		close(die)
		want(t, "the call that died", <-long, embed.ReasonKilled, true)
		// The call goes on after this pass, and finds that it is not enough when it has its vectors.
		b.setReference(fails(embed.ReasonEngine))
		close(release)
		want(t, "the call with the check", <-x, embed.ReasonEngine, true)
		if check(s) != unchecked {
			t.Errorf("%v", check(s))
		}
	})
}

func TestAPassDoesNotUndoAFailureFoundWhileItRan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, b, long, answer := lost(t, gives(1))
		f, in, release := held(gives(1, 0))
		b.setReference(f)
		b.set("q: x", func(context.Context, []string) (embed.Output, error) {
			t.Error("a text was sent after a failed check")
			return embed.Output{}, nil
		})
		x := call(s, question, "x")
		<-in
		close(answer)
		synctest.Wait() // the long call has found the server wrong and waits for its own check
		if check(s) != failed {
			t.Fatalf("%v", check(s))
		}
		b.setReference(wrongServer)
		close(release)
		want(t, "the call with the check", <-x, embed.ReasonDenied, true)
		want(t, "the call with another length", <-long, embed.ReasonDenied, true)
		if check(s) != failed {
			t.Errorf("%v", check(s))
		}
	})
}

func TestTwoCallsThatNeedOneMoreCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		reference does
		reason    string
		checks    int
	}{
		"a pass is used by both":    {gives(1, 0), "ok", 1},
		"a failure is run again":    {wrongServer, "denied", 2},
		"so is one that cannot run": {fails(embed.ReasonQuota), "quota", 2},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, b := passed(t, nil)
				one, in1, release1 := held(gives(1, 0))
				two, in2, release2 := held(gives(1, 0))
				b.set("d: one", one)
				b.set("q: two", two)
				c1, c2 := call(s, document, "one"), call(s, question, "two")
				<-in1
				<-in2
				b.set("q: away", fails(embed.ReasonEngine))
				_, err := ask(t.Context(), s, question, "away")
				want(t, "away", err, embed.ReasonEngine, true)
				ref, in, release := held(tc.reference)
				var first sync.Once
				b.setReference(func(ctx context.Context, texts []string) (embed.Output, error) {
					f := tc.reference
					first.Do(func() { f = ref })
					return f(ctx, texts)
				})
				before := b.checked()
				close(release1)
				<-in
				close(release2)
				synctest.Wait() // the second call waits for the check of the first
				if got := b.checked() - before; got != 1 {
					t.Errorf("%d checks at once", got)
				}
				close(release)
				wantBoth := func(c <-chan error) { want(t, name, <-c, tc.reason, tc.reason != "ok") }
				wantBoth(c1)
				wantBoth(c2)
				if got := b.checked() - before; got != tc.checks {
					t.Errorf("%d checks, want %d", got, tc.checks)
				}
			})
		})
	}
}

func TestACallWaitsForACheckAtMostUntilItsDeadline(t *testing.T) {
	wall := func(c *embed.Config) { c.Limits.WallMs = 1000 }
	// Before anything was sent.
	synctest.Test(t, func(t *testing.T) {
		b := script()
		f, in, release := held(gives(1, 0))
		b.setReference(f)
		c := config(b, nil)
		c.Limits = embed.DefaultLimits()
		wall(&c)
		s := service(t, c)
		holder := call(s, document, "one")
		<-in
		_, err := ask(t.Context(), s, question, "two")
		want(t, "a waiting call", err, embed.ReasonEngine, false)
		close(release)
		want(t, "the call with the check", <-holder, "ok", false)
	})
	// With its vectors already: it waits for the check it needs, not for ever.
	synctest.Test(t, func(t *testing.T) {
		s, b, long, answer := lost(t, gives(1, 0))
		f, in, release := held(gives(1, 0))
		b.setReference(f)
		x := call(s, question, "x")
		<-in
		close(answer)
		synctest.Wait()
		time.Sleep(time.Hour) // past the wall time of the service, which is a fake clock here
		want(t, "a call that has its vectors", <-long, embed.ReasonEngine, true)
		close(release)
		want(t, "the call with the check", <-x, "ok", false)
	})
}

func TestAPassGetsOld(t *testing.T) {
	for name, every := range map[string]time.Duration{"the default": 0, "a setting": time.Minute} {
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		b := script()
		c := config(b, &bytes.Buffer{})
		c.CheckEvery = every
		s := service(t, c)
		embed.SetClock(s, func() time.Time { return now })
		if every == 0 {
			every = embed.DefaultCheckEvery
		}
		one := func(what, reason string, checks int) {
			t.Helper()
			_, err := documents(t, s, "one")
			want(t, name+", "+what, err, reason, reason != "ok")
			if b.checked() != checks {
				t.Errorf("%s, %s: %d checks, want %d", name, what, b.checked(), checks)
			}
		}
		one("first", "ok", 1)
		now = now.Add(every)
		one("just in time", "ok", 1)
		now = now.Add(time.Nanosecond)
		one("too old", "ok", 2)
		now = now.Add(24 * time.Hour)
		if check(s) != checked {
			t.Errorf("%s: an old pass is said to be %v", name, check(s))
		}
		b.setReference(wrongServer)
		one("another model", "denied", 3)
	}
	// The time of a pass is that of its start: the server may have changed while it ran.
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	b := script()
	s := service(t, config(b, nil))
	embed.SetClock(s, func() time.Time { return now })
	b.setReference(func(ctx context.Context, texts []string) (embed.Output, error) {
		now = now.Add(time.Hour)
		return gives(1, 0)(ctx, texts)
	})
	for range 2 {
		_, err := documents(t, s, "one")
		want(t, "a slow check", err, "ok", false)
	}
	if b.checked() != 2 {
		t.Errorf("%d checks", b.checked())
	}
}

func TestReferenceTextsThatAreRefused(t *testing.T) {
	item := func(reason string) does { return items(embed.Embedding{Refused: reason}) }
	for name, tc := range map[string]struct {
		does   does
		reason string
		state  embedv1alpha1.SpaceCheck
	}{
		"all bound":      {fails(embed.ReasonBound), "denied", failed},
		"all declined":   {fails(embed.ReasonDeclined), "denied", failed},
		"all unfit":      {fails(embed.ReasonUnfit), "denied", failed},
		"all slow":       {fails(embed.ReasonSlow), "engine", unchecked},
		"all engine":     {fails(embed.ReasonEngine), "engine", unchecked},
		"all killed":     {fails(embed.ReasonKilled), "killed", unchecked},
		"all quota":      {fails(embed.ReasonQuota), "quota", unchecked},
		"all denied":     {fails(embed.ReasonDenied), "denied", unchecked},
		"one bound":      {item(embed.ReasonBound), "denied", failed},
		"one declined":   {item(embed.ReasonDeclined), "denied", failed},
		"one broken":     {item(embed.ReasonBroken), "denied", failed},
		"one killed":     {item(embed.ReasonKilled), "killed", unchecked},
		"no vector":      {items(embed.Embedding{}), "killed", unchecked},
		"too many items": {items(embed.Embedding{Vector: []float32{1, 0}}, embed.Embedding{Vector: []float32{1, 0}}), "killed", unchecked},
		"just near":      {gives(0.9901, float32(math.Sqrt(1-0.9901*0.9901))), "ok", checked},
		"just too far":   {gives(0.9899, float32(math.Sqrt(1-0.9899*0.9899))), "denied", failed},
	} {
		s := service(t, config(&server{does: tc.does}, &bytes.Buffer{}))
		if tc.reason == "ok" {
			// The text of the call gets the same vector.
			_, err := documents(t, s, "one")
			want(t, name, err, "ok", false)
		} else {
			_, err := documents(t, s, "one")
			want(t, name, err, tc.reason, true)
		}
		if check(s) != tc.state {
			t.Errorf("%s: %v, want %v", name, check(s), tc.state)
		}
	}
}

// An old pass is still said to be "checked", until the next check finds that the server may be another one.
func TestABadAnswerToTheCheckUndoesAnOldPass(t *testing.T) {
	for name, f := range map[string]does{
		"a killed item": items(embed.Embedding{Refused: embed.ReasonKilled}),
		"no items":      items(),
	} {
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		b := script()
		s := service(t, config(b, &bytes.Buffer{}))
		embed.SetClock(s, func() time.Time { return now })
		_, err := documents(t, s, "one")
		want(t, name+", first", err, "ok", false)
		now = now.Add(time.Hour)
		b.setReference(f)
		_, err = documents(t, s, "one")
		want(t, name, err, embed.ReasonKilled, true)
		if check(s) != unchecked {
			t.Errorf("%s: %v", name, check(s))
		}
	}
}

func TestAKilledReferenceTextDoesNotHideAWrongOne(t *testing.T) {
	c := config(&server{does: items(embed.Embedding{Refused: embed.ReasonKilled}, embed.Embedding{Vector: []float32{0, 1}})}, &bytes.Buffer{})
	c.Reference = append(c.Reference, embed.Reference{Text: "reference 2", Vector: []float32{1, 0}})
	s := service(t, c)
	_, err := documents(t, s, "one")
	want(t, "killed, then wrong", err, embed.ReasonDenied, true)
	if check(s) != failed {
		t.Errorf("%v", check(s))
	}
}

func TestTheLogHasOneLineForEachChange(t *testing.T) {
	var logs bytes.Buffer
	b := &server{does: fails(embed.ReasonEngine)}
	s := service(t, config(b, &logs))
	lines := func(what string, n int, holds string) {
		t.Helper()
		for range 3 {
			_, _ = documents(t, s, "private text")
		}
		got := strings.Split(strings.TrimSpace(logs.String()), "\n")
		if len(got) != n || !strings.Contains(got[len(got)-1], holds) || !strings.Contains(got[len(got)-1], embed.SpaceName(config(b, nil).Model)) {
			t.Errorf("%s: %d lines, want %d with %q:\n%s", what, len(got), n, holds, logs.String())
		}
		if strings.Contains(logs.String(), "private") || strings.Contains(logs.String(), "[") {
			t.Errorf("%s: a text or a vector in the log: %s", what, logs.String())
		}
	}
	lines("away", 1, "reason=engine")
	b.set(fails(embed.ReasonQuota))
	lines("another reason", 2, "reason=quota")
	b.set(wrongServer)
	lines("wrong", 3, "failed=similarity")
	b.set(fails(embed.ReasonEngine))
	lines("wrong, then away", 4, "reason=engine")
	b.set(gives(1, 0))
	_, err := documents(t, s, "one")
	want(t, "repaired", err, "ok", false)
	b.set(fails(embed.ReasonEngine))
	_, _ = documents(t, s, "one") // the text fails; the next check cannot run, which is news again after a pass
	lines("away after a pass", 5, "reason=engine")
}

func TestWithNoReferenceOnlyTheCallIsDenied(t *testing.T) {
	var logs bytes.Buffer
	c := config(&server{does: gives(1)}, &logs)
	c.Reference = nil
	_, err := documents(t, service(t, c), "one")
	want(t, "another length", err, embed.ReasonDenied, true)
	if !strings.Contains(logs.String(), "only this call is denied") {
		t.Errorf("the log %s", logs.String())
	}
}

func TestSimilarityAndCheckEveryThatAreRefused(t *testing.T) {
	for name, change := range map[string]func(*embed.Config){
		"not a number":   func(c *embed.Config) { c.Similarity = math.NaN() },
		"below zero":     func(c *embed.Config) { c.Similarity = -0.5 },
		"just over one":  func(c *embed.Config) { c.Similarity = 1.0000001 },
		"one":            func(c *embed.Config) { c.Similarity = 1 },
		"negative every": func(c *embed.Config) { c.CheckEvery = -time.Second },
	} {
		c := config(&server{}, nil)
		change(&c)
		if _, err := embed.New(c); err == nil {
			t.Errorf("%s: a service", name)
		}
	}
}

func TestTheBoundsOfASetting(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*embed.Config)
		ok     bool
	}{
		"the most dimensions":      {func(c *embed.Config) { c.Model.Dimensions, c.Limits.Texts = embed.MaxDimensions, 1 }, true},
		"one dimension more":       {func(c *embed.Config) { c.Model.Dimensions, c.Limits.Texts = embed.MaxDimensions+1, 1 }, false},
		"vectors that just fit":    {func(c *embed.Config) { c.Model.Dimensions, c.Limits.Texts = 1020, 768 }, true}, // 768 × 4096 is 3 MiB
		"one vector more":          {func(c *embed.Config) { c.Model.Dimensions, c.Limits.Texts = 1020, 769 }, false},
		"no name of the engine":    {func(c *embed.Config) { c.Engine.Name = "" }, false},
		"no model of the engine":   {func(c *embed.Config) { c.Engine.Model = "" }, false},
		"no service of the engine": {func(c *embed.Config) { c.Engine.Service = "" }, false},
	} {
		c := config(&server{}, nil)
		c.Reference, c.Limits = nil, embed.DefaultLimits()
		tc.change(&c)
		if _, err := embed.New(c); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSettingsAreCopied(t *testing.T) {
	b := &server{does: gives(1, 0)}
	c := config(b, nil)
	c.Limits = embed.DefaultLimits()
	s := service(t, c)
	if !slices.Equal(c.Reference[0].Vector, []float32{3, 0}) {
		t.Errorf("New changed the reference of its caller: %v", c.Reference[0].Vector)
	}
	c.Reference[0].Text, c.Limits.Texts = "changed", 1
	limits := func() *embedv1alpha1.Limits {
		res, _ := s.Capabilities(t.Context(), nil)
		return res.Msg.GetLimits()
	}
	limits().Texts = 2
	if got := limits().GetTexts(); got != embed.DefaultLimits().GetTexts() {
		t.Errorf("texts %d", got)
	}
	_, err := documents(t, s, "one", "two", "three")
	want(t, "over the limits of the caller", err, "ok", false)
	if got := b.calls()[0]; got[0] != "reference" {
		t.Errorf("sent %q", got)
	}
}

func TestWhatTheCounterSaysOfOneText(t *testing.T) {
	for _, reason := range []string{embed.ReasonDeclined, embed.ReasonUnfit, embed.ReasonBound} {
		s, b := passed(t, nil)
		b.tokens = func(text string) (uint64, error) {
			if text == "d: bad" {
				return 0, model.Refuse(reason, nil)
			}
			return 1, nil
		}
		res, err := documents(t, s, "bad", "good")
		if err != nil || res.GetItems()[0].GetRefused() != reason || res.GetItems()[1].GetVector() == nil {
			t.Errorf("%s: %v %v", reason, res.GetItems(), err)
		}
	}
}

func TestACountedTextWasSent(t *testing.T) {
	b := script()
	c := config(b, nil)
	c.Reference, c.Limits = nil, embed.DefaultLimits()
	c.Limits.TextTokens = 8
	b.set("d: one", func(context.Context, []string) (embed.Output, error) {
		return embed.Output{}, model.Refuse(embed.ReasonEngine, nil)
	})
	_, err := documents(t, service(t, c), "one")
	want(t, "away after the count", err, embed.ReasonEngine, true)
}

func TestTheLongestWaitOfACall(t *testing.T) {
	b := script()
	// The longest is neither the first nor the last.
	waits := map[string]time.Duration{"d: one": 2 * time.Second, "d: two": 5 * time.Second}
	b.tokens = func(text string) (uint64, error) {
		if wait, ok := waits[text]; ok {
			return 0, model.Refuse(model.ReasonKilled, &model.Attempt{RetryAfter: wait})
		}
		return 1, nil
	}
	b.set("d: three", func(context.Context, []string) (embed.Output, error) {
		return embed.Output{}, model.Refuse(model.ReasonQuota, &model.Attempt{RetryAfter: 3 * time.Second})
	})
	c := config(b, nil)
	c.Reference, c.Limits = nil, embed.DefaultLimits()
	c.Limits.TextTokens = 8
	_, err := documents(t, service(t, c), "one", "two", "three")
	if a, ok := embed.AttemptOf(err); !ok || a.GetRetryAfterMs() != 5000 {
		t.Errorf("%v: %v", err, a)
	}
}

func TestACountThatIsNotGivenAndAnItemThatIsBroken(t *testing.T) {
	five := uint64(5)
	c := config(&server{does: func(context.Context, []string) (embed.Output, error) {
		return embed.Output{Items: []embed.Embedding{{Refused: embed.ReasonBroken}}, Usage: model.Usage{InputTokens: &five}}, nil
	}}, nil)
	c.Reference = nil
	res, err := documents(t, service(t, c), "one")
	if err != nil {
		t.Fatal(err)
	}
	if u := res.GetUsage(); u.GetInputTokens() != 5 || u.OutputTokens != nil {
		t.Errorf("usage %v", u)
	}
	if got := res.GetItems()[0].GetRefused(); got != embed.ReasonBroken {
		t.Errorf("refused %q", got)
	}
}

func TestARequestOverOneMessageIsNotRead(t *testing.T) {
	_, h := service(t, config(&server{}, nil)).Handler()
	c, stop := serve(h)
	defer stop()
	_, err := c.Embed(t.Context(), connect.NewRequest(&embedv1alpha1.EmbedRequest{
		Texts: []string{strings.Repeat("x", model.ReadMaxBytes)}, Role: document, AllowedReach: embedv1alpha1.Reach_REACH_MACHINE,
	}))
	if _, reason := embed.Classify(err); connect.CodeOf(err) != connect.CodeResourceExhausted || reason != "" {
		t.Errorf("%v", err)
	}
}
