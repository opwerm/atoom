package conformance_test

import (
	"context"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"atoom.id/embed"
	"atoom.id/embed/conformance"
	"atoom.id/embed/conformance/plain"
	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
	"atoom.id/model"
)

// The largest call of documents of the test driver is 32 texts: about 300 ms.
const (
	textDelay    = 10 * time.Millisecond
	slowQuestion = 180 * time.Millisecond
)

// slower is a question that takes time of its own, beside whatever else the driver does.
func slower(inner change, d time.Duration) change {
	return func(ctx context.Context, r *request, next call) (*response, error) {
		if r.Msg.GetRole() == embedv1alpha1.Role_ROLE_QUESTION {
			time.Sleep(d)
		}
		return inner(ctx, r, next)
	}
}

func through(ctx context.Context, r *request, next call) (*response, error) { return next(ctx, r) }

// oneAtATime is a driver that serves one whole call after another: a question waits behind the documents.
func oneAtATime(inner change) change {
	var mu sync.Mutex
	return func(ctx context.Context, r *request, next call) (*response, error) {
		mu.Lock()
		defer mu.Unlock()
		return inner(ctx, r, next)
	}
}

// coldStart makes the first call of each role slow, as where a model is loaded at its first use.
func coldStart(inner change) change {
	var documents, questions sync.Once
	return func(ctx context.Context, r *request, next call) (*response, error) {
		once := &documents
		if r.Msg.GetRole() == embedv1alpha1.Role_ROLE_QUESTION {
			once = &questions
		}
		once.Do(func() { time.Sleep(400 * time.Millisecond) })
		return inner(ctx, r, next)
	}
}

// loaded is a machine that holds every call up by a little, and one question for longer.
func loaded(inner change, stopAt int64) change {
	var questions atomic.Int64
	return func(ctx context.Context, r *request, next call) (*response, error) {
		time.Sleep(rand.N(25 * time.Millisecond)) //nolint:gosec // a test's jitter
		if r.Msg.GetRole() == embedv1alpha1.Role_ROLE_QUESTION && questions.Add(1) == stopAt {
			time.Sleep(300 * time.Millisecond)
		}
		res, err := inner(ctx, r, next)
		time.Sleep(rand.N(25 * time.Millisecond)) //nolint:gosec // a test's jitter
		return res, err
	}
}

// The case about a question and the bulk work, against drivers made for it. Run it with -count to see that it does not answer wrong
// by chance.
func TestAQuestionAndTheBulkWork(t *testing.T) {
	for name, tc := range map[string]struct {
		embed func() change
		piece int
		fails bool
	}{
		"small pieces, in order":         {embed: func() change { return through }},
		"beside, the question slow":      {embed: func() change { return slower(through, slowQuestion) }},
		"beside, a cold start":           {embed: func() change { return coldStart(through) }},
		"beside, a loaded machine":       {embed: func() change { return loaded(through, 3) }},
		"beside, slow on loaded machine": {embed: func() change { return loaded(slower(through, slowQuestion), 3) }},
		"one call at a time":             {embed: func() change { return oneAtATime(through) }, fails: true},
		"one call, the question slow":    {embed: func() change { return oneAtATime(slower(through, slowQuestion)) }, fails: true},
		"one call, a cold start":         {embed: func() change { return coldStart(oneAtATime(through)) }, fails: true},
		"one call, a loaded machine":     {embed: func() change { return loaded(oneAtATime(through), 3) }, fails: true},
		"documents in one piece":         {embed: func() change { return through }, piece: 1000, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := service(t, plain.Config(plain.Options{Delay: textDelay, Piece: tc.piece}))
			c, stop := conformance.InProcess(embed.NewHandler(wrong{right: s, embed: tc.embed()}, model.Upload{}))
			defer stop()
			switch r := conformance.QuestionCase(t.Context(), c); {
			case r.Skipped != "":
				t.Errorf("skipped: %s", r.Skipped)
			case tc.fails && r.Err == nil:
				t.Error("passed, and it holds a question behind the documents")
			case !tc.fails && r.Err != nil:
				t.Error(r.Err)
			}
		})
	}
}
