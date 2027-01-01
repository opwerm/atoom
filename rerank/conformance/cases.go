package conformance

import (
	"context"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/common/codec"
	"atoom.id/common/refusal"
	"atoom.id/rerank"
	rerankv1alpha1 "atoom.id/rerank/gen/atoom/rerank/v1alpha1"
)

const failedCase = "a_failed_score_check_denies_every_call"

var cases = []testCase{
	{"capabilities_are_set", capabilities},
	{"scores_have_the_form", scoreForm},
	{"the_right_text_is_above_the_wrong_one", rightAboveWrong},
	{"a_shuffle_of_the_candidates_gives_the_same_scores", shuffled},
	{"a_candidate_alone_scores_as_among_others", alone},
	{"an_empty_candidate_is_broken_in_its_score", emptyCandidate},
	{"a_candidate_over_a_limit_is_bound_in_its_score", longCandidate},
	{"a_question_over_a_limit_refuses_the_call", longQuestion},
	{"a_call_over_a_limit_is_bound", overLimits},
	{"a_wrong_request_is_schema", wrongRequest},
	{"a_wider_reach_than_allowed_is_refused", widerReach},
	{"a_call_over_the_places_is_busy", busy},
	{"a_call_that_is_given_up_leaves_the_driver_working", givenUp},
	{"a_refusal_holds_nothing_of_the_request", nothingEchoed},
	{failedCase, deniedAfterFailure},
}

// triple is a very plain question with a text that answers it and one that is about something else.
type triple struct{ question, right, wrong string }

var triples = []triple{
	{"What colour is a ripe banana?", "A ripe banana has a yellow colour.", "The train to the city leaves at nine in the morning."},
	{"When does the shop open on Monday?", "On Monday the shop does open at eight in the morning.",
		"The cat likes to sleep on the warm windowsill."},
	{"How do I boil an egg?", "To boil an egg, put it in hot water for a few minutes.", "The old bridge over the river is made of stone."},
}

// tooShort is the time under which the kit cannot tell whether two calls ran at once.
const tooShort = 100 * time.Millisecond

// overlap is how long after the first call a second one is sent, to find the first at work.
const overlap = 30 * time.Millisecond

// How far two scores of one pair may be apart: a share of the spread of the scores of the answer, and no less than a floor. No
// range of a score is promised, so a fixed number would not do.
const (
	sameShare = 0.01
	sameFloor = 1e-3
)

type response = rerankv1alpha1.RerankResponse

// request is a good call.
func (r *run) request(question string, candidates ...string) *rerankv1alpha1.RerankRequest {
	return &rerankv1alpha1.RerankRequest{
		Question: question, Candidates: candidates, AllowedReach: r.caps.GetData().GetReach(),
		AllowedRegions: r.caps.GetData().GetRegions(),
	}
}

// once sends a request, once.
func (r *run) once(ctx context.Context, req *rerankv1alpha1.RerankRequest) (*response, error) {
	ctx, cancel := context.WithTimeout(ctx, r.o.CallTimeout)
	defer cancel()
	res, err := r.client.Rerank(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// send tries again while the driver says busy.
func (r *run) send(req *rerankv1alpha1.RerankRequest) (*response, error) {
	end := time.Now().Add(r.o.BusyWait)
	for {
		res, err := r.once(r.ctx, req)
		if _, reason := rerank.Classify(err); err == nil || reason != rerank.ReasonBusy || time.Now().After(end) {
			return res, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// answer is the answer to a good call: one score for each candidate.
func (r *run) answer(req *rerankv1alpha1.RerankRequest) *response {
	res, err := r.send(req)
	if err != nil {
		r.fatalf("a good call: %v", err)
	}
	if len(res.GetScores()) != len(req.GetCandidates()) {
		r.fatalf("%d scores for %d candidates", len(res.GetScores()), len(req.GetCandidates()))
	}
	return res
}

// scores are the scores of good candidates.
func (r *run) scores(question string, candidates ...string) []float64 {
	var out []float64
	for i, s := range r.answer(r.request(question, candidates...)).GetScores() {
		if _, ok := s.GetResult().(*rerankv1alpha1.Score_Score); !ok {
			r.fatalf("candidate %d, a good text, is refused with %q", i, s.GetRefused())
		}
		out = append(out, float64(s.GetScore()))
	}
	return out
}

// tolerance of two scores of one pair, from the scores of an answer of several candidates.
func tolerance(answer []float64) float64 {
	return max(sameFloor, sameShare*(slices.Max(answer)-slices.Min(answer)))
}

// refused holds an error to its reason and code. With none, nothing of the request may have been sent to a model, so it has no
// attempt.
func (r *run) refused(what string, err error, reason string) {
	r.reason(what, err, reason)
	if _, ok := rerank.AttemptOf(err); ok {
		r.errorf("%s: an attempt, though nothing may have been sent to a model", what)
	}
}

func (r *run) reason(what string, err error, reason string) {
	codes := map[string]connect.Code{
		rerank.ReasonSchema: connect.CodeInvalidArgument, rerank.ReasonBusy: connect.CodeResourceExhausted,
		rerank.ReasonBound: connect.CodeFailedPrecondition, rerank.ReasonReach: connect.CodeFailedPrecondition,
	}
	_, got := rerank.Classify(err)
	switch {
	case err == nil:
		r.errorf("%s: answered, not refused with %s", what, reason)
	case got != reason || connect.CodeOf(err) != codes[reason]:
		r.errorf("%s: %v, want %s", what, err, reason)
	}
}

func capabilities(r *run) {
	c := r.caps
	e := c.GetEngine()
	if e.GetName() == "" || e.GetVersion() == "" || e.GetModel() == "" || e.GetService() == "" {
		r.errorf("engine %v: name, version, model and service are set", e)
	}
	if c.GetBuild() == "" {
		r.errorf("build is set")
	}
	if reach := c.GetData().GetReach(); reach < rerankv1alpha1.Reach_REACH_MACHINE || reach > rerankv1alpha1.Reach_REACH_HOSTED {
		r.errorf("reach %v", reach)
	}
	l := c.GetLimits()
	if l.GetCandidates() == 0 || l.GetQuestionBytes() == 0 || l.GetPairBytes() <= l.GetQuestionBytes() || l.GetCallBytes() == 0 ||
		l.GetWallMs() == 0 || l.GetConcurrency() == 0 {
		r.errorf("limits %v: each but pair_tokens is set, and a pair is longer than a question", l)
	}
	switch check := c.GetScoreCheck(); {
	case check == rerankv1alpha1.ScoreCheck_SCORE_CHECK_UNSPECIFIED:
		r.errorf("no score_check")
	case check == rerankv1alpha1.ScoreCheck_SCORE_CHECK_FAILED && !r.o.FailedCheck:
		r.errorf("the score check failed: the server does not order plain texts right")
	}
}

func scoreForm(r *run) {
	res := r.answer(r.request(triples[0].question, triples[0].right, triples[0].wrong))
	for i, s := range res.GetScores() {
		v := float64(s.GetScore())
		if _, ok := s.GetResult().(*rerankv1alpha1.Score_Score); !ok || math.IsNaN(v) || math.IsInf(v, 0) {
			r.errorf("score %d: %v, want a finite number", i, s)
		}
	}
	if res.GetBuild() != r.caps.GetBuild() {
		r.errorf("build %q is not that of Capabilities", res.GetBuild())
	}
	if !proto.Equal(res.GetEngine(), r.caps.GetEngine()) {
		r.errorf("engine %v", res.GetEngine())
	}
	if res.GetUsage() == nil {
		r.errorf("no usage")
	}
}

// The wrong text goes first, so that an answer that only counts down is not right by luck.
func rightAboveWrong(r *run) {
	for _, t := range triples {
		if s := r.scores(t.question, t.wrong, t.right); !(s[1] > s[0]) {
			r.errorf("%q: the text that answers it scores %g, another %g", t.question, s[1], s[0])
		}
	}
}

// some are candidates of one question, far and near.
func some() (string, []string) {
	return triples[0].question, []string{triples[0].right, triples[0].wrong, triples[1].wrong, "A banana grows on a tall plant."}
}

func shuffled(r *run) {
	question, candidates := some()
	first := r.scores(question, candidates...)
	near := tolerance(first)
	for _, at := range [][]int{{2, 0, 3, 1}, {3, 2, 1, 0}} {
		batch := make([]string, len(at))
		for k, i := range at {
			batch[k] = candidates[i]
		}
		for k, s := range r.scores(question, batch...) {
			if math.Abs(s-first[at[k]]) > near {
				r.errorf("order %v: candidate %d scores %g, and %g in the first order", at, at[k], s, first[at[k]])
			}
		}
	}
}

func alone(r *run) {
	question, candidates := some()
	among := r.scores(question, candidates...)
	near := tolerance(among)
	for i, c := range candidates {
		if s := r.scores(question, c)[0]; math.Abs(s-among[i]) > near {
			r.errorf("candidate %d scores %g alone and %g among others", i, s, among[i])
		}
	}
}

// inItsScore holds a call of a bad candidate between two good ones: the bad one is refused in its place, the others are scored.
func (r *run) inItsScore(what, bad, reason string) {
	t := triples[0]
	got := r.answer(r.request(t.question, t.wrong, bad, t.right)).GetScores()
	if _, scored := got[1].GetResult().(*rerankv1alpha1.Score_Score); scored || got[1].GetRefused() != reason {
		r.errorf("%s: %v, want refused %s", what, got[1], reason)
	}
	for _, i := range []int{0, 2} {
		if _, scored := got[i].GetResult().(*rerankv1alpha1.Score_Score); !scored {
			r.errorf("%s: a good candidate beside it is refused with %q", what, got[i].GetRefused())
		}
	}
	if !(got[2].GetScore() > got[0].GetScore()) {
		r.errorf("%s: the good candidates beside it are not in their order", what)
	}
}

func emptyCandidate(r *run) {
	r.inItsScore("an empty candidate", "", rerank.ReasonBroken)
	if got := r.answer(r.request(triples[0].question, "")).GetScores()[0].GetRefused(); got != rerank.ReasonBroken {
		r.errorf("an empty candidate alone: refused %q", got)
	}
}

func longCandidate(r *run) {
	l := r.caps.GetLimits()
	q := uint64(len(triples[0].question))
	beside := uint64(len(triples[0].right) + len(triples[0].wrong))
	if l.GetPairBytes()+beside+1 > l.GetCallBytes() {
		r.skipf("no candidate over pair_bytes fits call_bytes")
	}
	r.inItsScore("a candidate over pair_bytes", strings.Repeat("x", int(l.GetPairBytes()-q)+1), rerank.ReasonBound) //nolint:gosec // below call_bytes
	// Words of about one token each: n of them are more than the pair may hold.
	if n := uint64(l.GetPairTokens()); n > 0 && q+2*(n+1) <= l.GetPairBytes() && q+2*(n+1)+beside <= l.GetCallBytes() {
		r.inItsScore("a candidate over pair_tokens", strings.Repeat("a ", int(n)+1), rerank.ReasonBound) //nolint:gosec // below pair_bytes
	}
}

func longQuestion(r *run) {
	l := r.caps.GetLimits()
	if l.GetQuestionBytes()+2 > l.GetCallBytes() {
		r.skipf("no question over question_bytes fits call_bytes")
	}
	_, err := r.send(r.request(strings.Repeat("x", int(l.GetQuestionBytes())+1), "a")) //nolint:gosec // below call_bytes
	r.refused("a question over question_bytes", err, rerank.ReasonBound)
	// A question that leaves no room for any candidate: the server's tokens are counted, so an attempt may be there.
	if n := uint64(l.GetPairTokens()); n > 0 && 2*(n+1) <= l.GetQuestionBytes() {
		_, err := r.send(r.request(strings.Repeat("a ", int(n)+1), "a", "another candidate")) //nolint:gosec // below question_bytes
		r.reason("a question over pair_tokens", err, rerank.ReasonBound)
	}
}

func overLimits(r *run) {
	l := r.caps.GetLimits()
	many := slices.Repeat([]string{"t"}, int(l.GetCandidates()))
	r.answer(r.request("a question", many...))
	_, err := r.send(r.request("a question", append(many, "t")...))
	r.refused("one candidate over candidates", err, rerank.ReasonBound)
	_, err = r.send(r.request("q", strings.Repeat("x", int(l.GetCallBytes())))) //nolint:gosec // at most 3 MiB
	r.refused("a byte over call_bytes", err, rerank.ReasonBound)
}

func wrongRequest(r *run) {
	for what, change := range map[string]func(*rerankv1alpha1.RerankRequest){
		"no question":   func(q *rerankv1alpha1.RerankRequest) { q.Question = "" },
		"no candidates": func(q *rerankv1alpha1.RerankRequest) { q.Candidates = nil },
		"no reach":      func(q *rerankv1alpha1.RerankRequest) { q.AllowedReach = 0 },
	} {
		req := r.request("a question", "a candidate")
		change(req)
		_, err := r.send(req)
		r.refused(what, err, rerank.ReasonSchema)
	}

	// A number that the enum does not declare is an unknown name: the server refuses it before the driver sees it.
	req := r.request("a question", "a candidate")
	req.AllowedReach = 7
	_, err := r.send(req)
	if reason, _ := refusal.Reason(err); reason != codec.ReasonUnknownName || connect.CodeOf(err) != connect.CodeInvalidArgument {
		r.errorf("unknown reach: %v, want %s", err, codec.ReasonUnknownName)
	}
}

func widerReach(r *run) {
	reach := r.caps.GetData().GetReach()
	if reach == rerankv1alpha1.Reach_REACH_MACHINE {
		r.skipf("the driver's reach is the machine: no call allows less")
	}
	req := r.request("a question", "a candidate")
	req.AllowedReach = reach - 1
	_, err := r.send(req)
	r.refused("a narrower allowed_reach", err, rerank.ReasonReach)
	if reach == rerankv1alpha1.Reach_REACH_HOSTED {
		req = r.request("a question", "a candidate")
		req.AllowedRegions = []string{"nowhere-1"}
		_, err = r.send(req)
		r.refused("other allowed_regions", err, rerank.ReasonReach)
	}
}

// bulk is a call of as many candidates as the driver takes.
func (r *run) bulk() *rerankv1alpha1.RerankRequest {
	l := r.caps.GetLimits()
	n := int(l.GetCandidates())
	size := int(min(64, l.GetPairBytes()-1, (l.GetCallBytes()-1)/uint64(n))) //nolint:gosec // at most 64
	return r.request("b", slices.Repeat([]string{strings.Repeat("b", max(size, 1))}, n)...)
}

// later is a call that runs beside others.
type later struct {
	err  error
	took time.Duration
}

func (r *run) start(wg *sync.WaitGroup, req *rerankv1alpha1.RerankRequest) *later {
	c := &later{}
	wg.Add(1)
	go func() {
		defer wg.Done()
		start := time.Now()
		_, c.err = r.once(r.ctx, req)
		c.took = time.Since(start)
	}()
	return c
}

// busy takes every place at once and sends one call more.
func busy(r *run) {
	n := int(r.caps.GetLimits().GetConcurrency())
	if n > 8 {
		r.skipf("%d places: the case takes at most 8", n)
	}
	end := time.Now().Add(r.o.BusyWait)
	for {
		var wg sync.WaitGroup
		var held []*later
		for range n {
			held = append(held, r.start(&wg, r.bulk()))
		}
		time.Sleep(overlap)
		extra := r.start(&wg, r.bulk())
		wg.Wait()
		var bad error
		shortest := time.Duration(math.MaxInt64)
		for _, c := range held {
			shortest = min(shortest, c.took)
			if c.err != nil {
				bad = c.err
			}
		}
		if bad != nil {
			// A place may still be taken by a call of an earlier case.
			if _, reason := rerank.Classify(bad); reason == rerank.ReasonBusy && time.Now().Before(end) {
				continue
			}
			r.errorf("a call within the places: %v", bad)
			return
		}
		switch _, reason := rerank.Classify(extra.err); {
		case reason == rerank.ReasonBusy:
			r.refused("one call more", extra.err, rerank.ReasonBusy)
		case extra.err != nil:
			r.errorf("one call more: %v", extra.err)
		case shortest < tooShort:
			r.skipf("the calls took %v: too short to take every place", shortest)
		default:
			r.errorf("one call more than the places is answered")
		}
		return
	}
}

func givenUp(r *run) {
	for range min(r.caps.GetLimits().GetConcurrency(), 8) + 1 {
		ctx, cancel := context.WithTimeout(r.ctx, overlap)
		_, _ = r.once(ctx, r.bulk())
		cancel()
	}
	r.answer(r.request("a question", "a candidate"))
}

func nothingEchoed(r *run) {
	const secret = "s3cret-mark-91"
	l := r.caps.GetLimits()
	noReach := r.request(secret, secret)
	noReach.AllowedReach = rerankv1alpha1.Reach_REACH_UNSPECIFIED
	for what, req := range map[string]*rerankv1alpha1.RerankRequest{
		"no reach":            noReach,
		"no candidates":       r.request(secret),
		"too many candidates": r.request(secret, slices.Repeat([]string{secret}, int(l.GetCandidates())+1)...),
		"too many bytes":      r.request(secret, secret+strings.Repeat("x", int(l.GetCallBytes()))),     //nolint:gosec // at most 3 MiB
		"a long question":     r.request(secret+strings.Repeat("x", int(l.GetQuestionBytes())), secret), //nolint:gosec // at most 3 MiB
	} {
		_, err := r.send(req)
		if err == nil {
			r.errorf("%s: answered", what)
		} else if strings.Contains(err.Error(), secret) {
			r.errorf("%s: the refusal repeats the request", what)
		}
	}
	long := secret + strings.Repeat("x", int(min(l.GetPairBytes(), l.GetCallBytes()-uint64(2*len(secret))))) //nolint:gosec // at most 3 MiB
	if res, err := r.send(r.request(secret, long)); err == nil {
		for _, s := range res.GetScores() {
			if strings.Contains(s.GetRefused(), secret) {
				r.errorf("a refused candidate is repeated")
			}
		}
	} else if strings.Contains(err.Error(), secret) {
		r.errorf("a long candidate: the refusal repeats it")
	}
}

func deniedAfterFailure(r *run) {
	if !r.o.FailedCheck {
		r.skipf("the driver was not started with a check that fails")
	}
	if got := r.caps.GetScoreCheck(); got != rerankv1alpha1.ScoreCheck_SCORE_CHECK_FAILED {
		r.errorf("score_check %v after a call, want failed", got)
	}
	// Every call, and again: also one of which nothing would be sent.
	for _, c := range []string{"a candidate", "a candidate", ""} {
		_, err := r.send(r.request("a question", c))
		if _, reason := rerank.Classify(err); reason != rerank.ReasonDenied || connect.CodeOf(err) != connect.CodePermissionDenied {
			r.errorf("a call after a failed check: %v, want denied", err)
		}
		// The plain texts went to the server before the denial.
		if _, ok := rerank.AttemptOf(err); err != nil && !ok {
			r.errorf("a denial after a failed check has no attempt")
		}
	}
	if after, err := r.capabilities(); err != nil || after.GetScoreCheck() != rerankv1alpha1.ScoreCheck_SCORE_CHECK_FAILED {
		r.errorf("score_check does not stay failed: %v", err)
	}
}
