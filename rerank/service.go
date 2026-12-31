package rerank

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/common/codec"
	"atoom.id/model"
	rerankv1alpha1 "atoom.id/rerank/gen/atoom/rerank/v1alpha1"
	"atoom.id/rerank/gen/atoom/rerank/v1alpha1/rerankv1alpha1connect"
)

// The most a driver may be started with: a request stays below one message of [model.ReadMaxBytes] on the binary wire.
const (
	MaxCandidates = 1024
	MaxCallBytes  = 3 << 20
)

// DefaultCheckEvery is how long a passed check is good: a server replaced while no call failed is noticed after at most this.
const DefaultCheckEvery = 10 * time.Minute

// DefaultLimits are the limits of a driver whose host sets none: one small model on a small machine at home.
func DefaultLimits() *rerankv1alpha1.Limits {
	return &rerankv1alpha1.Limits{
		Candidates: 50, QuestionBytes: 8 << 10, PairBytes: 32 << 10, CallBytes: 1 << 20, WallMs: 300_000, Concurrency: 2,
	}
}

// Backend asks the model server for a driver. It keeps the rules of the client: reach, no redirect, no proxy, no server message in
// an error. The server must be started with cutting of long texts off.
type Backend interface {
	// Rerank gives one [Score] for each candidate, in the order of the candidates. It scores each pair alone, so it may send a
	// call in several requests. An error is made with [model.Refuse] and is a call that failed as a whole.
	Rerank(ctx context.Context, question string, candidates []string) (Output, error)
}

// TokenCounter is a [Backend] whose server can count the tokens of a pair. It is needed when Limits.pair_tokens is set.
type TokenCounter interface {
	// PairTokens is the number of tokens the model reads for the question with the candidate. An error is made with
	// [model.Refuse].
	PairTokens(ctx context.Context, question, candidate string) (uint64, error)
}

// Output is what a [Backend] got.
type Output struct {
	Scores []Score
	Usage  model.Usage // of every request together; the service sets the cost
}

// Score is what the server gave for one candidate: its score as it came, or a reason why it has none.
type Score struct {
	Value   float32
	Refused string // "", or bound, broken, declined, unfit or killed
}

// Check is a very plain question with candidates of which one, beyond doubt, answers it.
//
// Scores that mean nothing pass a check of n candidates once in n times. Several checks over the same candidates, each with another
// answer, also find a server that looks at the candidate or its place and not at the question.
type Check struct {
	Question string
	// Candidates are at least two. The one at Answer must score higher than every other.
	Candidates []string
	Answer     int
}

// Config is what a driver makes a [Service] of.
type Config struct {
	Backend Backend
	// Engine is what Capabilities and every answer say: name, version, model and service.
	Engine model.Engine
	// Build changes with the model, the server, its version, the quantisation and the driver's own rules.
	Build string
	Data  model.DataFlow
	Price *model.Price
	// Limits are the limits in force; nil is [DefaultLimits].
	Limits *rerankv1alpha1.Limits
	// Checks are the questions the server is checked with; none: the check stays unchecked.
	Checks []Check
	// CheckEvery is how long a passed check is good: the next call after it checks again, unless [Service.Renew] has renewed it
	// ahead of time. 0 is [DefaultCheckEvery].
	CheckEvery time.Duration
	// Logger gets a line when a check fails or cannot run. Never a text or a score. Nil is slog.Default().
	Logger *slog.Logger
}

// Service serves the port over a [Backend].
type Service struct {
	rerankv1alpha1connect.UnimplementedRerankServiceHandler
	c        Config
	gate     *model.Gate
	state    scoreState
	checking chan struct{} // lets one call at a time run the check
	yield    yield         // stops a renewal that a call would wait for
}

var _ rerankv1alpha1connect.RerankServiceHandler = (*Service)(nil)

// New makes the service of a driver, and refuses settings that no driver may start with.
func New(c Config) (*Service, error) {
	if c.Limits == nil {
		c.Limits = DefaultLimits()
	}
	c.Limits = proto.CloneOf(c.Limits)
	if c.CheckEvery == 0 {
		c.CheckEvery = DefaultCheckEvery
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.Price != nil {
		price := *c.Price
		c.Price = &price
	}
	c.Data.Regions = slices.Clone(c.Data.Regions)
	l := c.Limits
	_, counts := c.Backend.(TokenCounter)
	switch {
	case c.Backend == nil:
		return nil, errors.New("rerank: no backend")
	case c.Engine.Name == "" || c.Engine.Version == "" || c.Engine.Model == "" || c.Engine.Service == "" || c.Build == "":
		return nil, errors.New("rerank: the engine has a name, version, model and service, and there is a build")
	case l.GetCandidates() == 0 || l.GetCandidates() > MaxCandidates:
		return nil, fmt.Errorf("rerank: candidates is 1 to %d", MaxCandidates)
	case l.GetCallBytes() == 0 || l.GetCallBytes() > MaxCallBytes:
		return nil, fmt.Errorf("rerank: call_bytes is 1 to %d", MaxCallBytes)
	case l.GetQuestionBytes() == 0 || l.GetPairBytes() <= l.GetQuestionBytes():
		return nil, errors.New("rerank: question_bytes is set and pair_bytes is above it")
	case l.GetPairTokens() > 0 && !counts:
		return nil, errors.New("rerank: pair_tokens needs a backend that counts tokens")
	case c.CheckEvery < 0:
		return nil, errors.New("rerank: the time a check is good for is not negative")
	}
	c.Checks = slices.Clone(c.Checks)
	for i, k := range c.Checks {
		if !text(k.Question) || len(k.Candidates) < 2 || k.Answer < 0 || k.Answer >= len(k.Candidates) ||
			slices.ContainsFunc(k.Candidates, func(s string) bool { return !text(s) }) {
			return nil, fmt.Errorf("rerank: check %d has no question, not two candidates, or no answer among them", i)
		}
		c.Checks[i].Candidates = slices.Clone(k.Candidates)
	}
	s := &Service{c: c, checking: make(chan struct{}, 1)}
	s.state.now, s.state.every = time.Now, c.CheckEvery
	// The gate of a model call holds the reach, the places and the wall time. It needs limits of a task that this port has not.
	gate, err := model.NewGate(model.GateConfig{
		Reach: c.Data.Reach, Regions: c.Data.Regions,
		Limits: model.Limits{TextBytes: 1, OutputTokens: 1, AnswerBytes: 1, WallMs: l.GetWallMs(), Concurrency: l.GetConcurrency()},
	})
	if err != nil {
		return nil, err
	}
	s.gate = gate
	return s, nil
}

// text says that a text can be sent: not empty, and UTF-8.
func text(s string) bool { return s != "" && utf8.ValidString(s) }

// NewHandler returns the path and the handler of a service: the Connect handler with the codecs that echo nothing, behind the bounds
// of the upload, reading at most model.ReadMaxBytes of a message.
func NewHandler(svc rerankv1alpha1connect.RerankServiceHandler, upload model.Upload, opts ...connect.HandlerOption) (string, http.Handler) {
	options := append([]connect.HandlerOption{connect.WithReadMaxBytes(model.ReadMaxBytes)}, opts...)
	path, h := rerankv1alpha1connect.NewRerankServiceHandler(svc, codec.HandlerOptions(options...)...)
	return path, model.LimitUpload(upload, rerankv1alpha1connect.RerankServiceRerankProcedure, h)
}

// Handler is [NewHandler] of the service, for a server or socket.InProcess.
func (s *Service) Handler() (string, http.Handler) { return NewHandler(s, model.Upload{}) }

// Capabilities says what the driver takes.
func (s *Service) Capabilities(context.Context, *connect.Request[rerankv1alpha1.CapabilitiesRequest]) (*connect.Response[rerankv1alpha1.CapabilitiesResponse], error) {
	return connect.NewResponse(&rerankv1alpha1.CapabilitiesResponse{
		Engine: engineProto(s.c.Engine), Build: s.c.Build, ScoreCheck: s.state.scoreCheck(), Limits: proto.CloneOf(s.c.Limits),
		Data: &rerankv1alpha1.DataFlow{
			Reach: rerankv1alpha1.Reach(s.c.Data.Reach), Destination: s.c.Data.Destination, Regions: slices.Clone(s.c.Data.Regions), //nolint:gosec // 1 to 3
		},
		Price: priceProto(s.c.Price),
	}), nil
}

// noChunks is the stream of a call that is one message.
type noChunks struct{}

func (noChunks) Receive() bool         { return false }
func (noChunks) Chunk() ([]byte, bool) { return nil, false }
func (noChunks) Err() error            { return nil }

// Rerank takes one call: is it a request, is it within the limits of a call, may it travel there, is there a place.
func (s *Service) Rerank(ctx context.Context, r *connect.Request[rerankv1alpha1.RerankRequest]) (*connect.Response[rerankv1alpha1.RerankResponse], error) {
	req := r.Msg
	question, candidates, reach := req.GetQuestion(), req.GetCandidates(), req.GetAllowedReach()
	switch {
	case !text(question):
		return nil, refuse(connect.CodeInvalidArgument, ReasonSchema, "question")
	case len(candidates) == 0:
		return nil, refuse(connect.CodeInvalidArgument, ReasonSchema, "candidates")
	case reach < rerankv1alpha1.Reach_REACH_MACHINE || reach > rerankv1alpha1.Reach_REACH_HOSTED:
		return nil, refuse(connect.CodeInvalidArgument, ReasonSchema, "allowed_reach")
	case uint64(len(question)) > s.c.Limits.GetQuestionBytes():
		return nil, refuse(connect.CodeFailedPrecondition, ReasonBound, "question")
	}
	bytes := uint64(len(question))
	for _, c := range candidates {
		bytes += uint64(len(c))
	}
	if uint64(len(candidates)) > uint64(s.c.Limits.GetCandidates()) || bytes > s.c.Limits.GetCallBytes() {
		return nil, refuse(connect.CodeFailedPrecondition, ReasonBound, "candidates")
	}
	task := &model.Task{
		Version: "rerank", Inputs: []model.Input{{Text: "."}}, MaxOutputTokens: 1,
		AllowedReach: model.Reach(reach), AllowedRegions: req.GetAllowedRegions(),
	}
	res, err := model.Do(ctx, s.gate, task, noChunks{}, func(ctx context.Context, _ *model.Question) (*rerankv1alpha1.RerankResponse, error) {
		return s.answer(ctx, question, candidates)
	})
	if err != nil {
		return nil, outward(err)
	}
	return connect.NewResponse(res), nil
}

func refused(reason string) *rerankv1alpha1.Score {
	return &rerankv1alpha1.Score{Result: &rerankv1alpha1.Score_Refused{Refused: reason}}
}

// answer makes the scores of a call. Score i belongs to candidate i. Its error is made with model.Refuse.
func (s *Service) answer(ctx context.Context, question string, candidates []string) (*rerankv1alpha1.RerankResponse, error) {
	scores := make([]*rerankv1alpha1.Score, len(candidates))
	var at []int      // the indexes of the candidates that are sent
	var send []string // and the candidates
	for i, c := range candidates {
		switch {
		case !text(c):
			scores[i] = refused(ReasonBroken)
		case uint64(len(question)+len(c)) > s.c.Limits.GetPairBytes():
			scores[i] = refused(ReasonBound) // never cut and never split: the host does that
		default:
			at, send = append(at, i), append(send, c)
		}
	}
	call := &tally{s: s}
	since := s.state.awayCount()
	if len(send) > 0 {
		if reason := s.check(ctx, call); reason != "" {
			return nil, call.refusal(reason)
		}
	}
	at, send, reason := s.count(ctx, call, question, scores, at, send)
	if reason == "" && len(send) > 0 {
		reason = s.ask(ctx, call, question, scores, at, send)
	}
	// The server was lost or found wrong while this call was at work: its scores may be another model's. One more check, no loop.
	// After a failed check this denies a call with nothing to send too.
	if reason == "" && s.state.doubtful(since) {
		reason = s.check(ctx, call)
	}
	if reason != "" {
		return nil, call.refusal(reason)
	}
	return &rerankv1alpha1.RerankResponse{
		Scores: scores, Engine: engineProto(s.c.Engine), Build: s.c.Build, Usage: usageProto(call.total()),
	}, nil
}

// probe is a candidate that any tokenizer can count.
const probe = "a"

// count refuses the candidates over pair_tokens, or that the server cannot count, in their scores. It returns those left to send,
// or the reason why the call failed: bound when the question alone is too long. A driver with no limit of tokens sends all.
func (s *Service) count(ctx context.Context, call *tally, question string, scores []*rerankv1alpha1.Score, at []int, send []string) ([]int, []string, string) {
	limit := uint64(s.c.Limits.GetPairTokens())
	if limit == 0 {
		return at, send, ""
	}
	counter := s.c.Backend.(TokenCounter) // New saw to it that it is one
	n := 0
	alone := false // the question was counted with the probe
	for k, candidate := range send {
		tokens, err := counter.PairTokens(ctx, question, candidate)
		switch {
		case err != nil:
			_, said := model.Classify(err)
			reason := call.failed(ctx, err)
			onePair := reason == ReasonKilled || reason == ReasonBound || reason == ReasonDeclined || reason == ReasonUnfit
			// A server that is away is not one candidate's fault, also after one that was.
			if said == ReasonEngine || !onePair {
				return nil, nil, reason
			}
			// A server that fails on every count must not refuse every candidate: before one is blamed, a count that is known to be
			// good. If that fails, the call does.
			if reason == ReasonKilled {
				if _, bad := counter.PairTokens(ctx, question, probe); bad != nil {
					return nil, nil, call.failed(ctx, bad)
				}
				call.killed = false // the server is there: what comes later is not this candidate's doing
			}
			scores[at[k]] = refused(reason)
			continue
		case tokens > limit:
			// The question is counted with each candidate: before the first is blamed, whether the question alone is too long.
			if n == 0 && !alone {
				alone = true
				q, err := counter.PairTokens(ctx, question, probe)
				if err != nil {
					return nil, nil, call.failed(ctx, err)
				}
				call.sent = true
				if q > limit {
					return nil, nil, ReasonBound
				}
			}
			scores[at[k]] = refused(ReasonBound)
		default:
			at[n], send[n] = at[k], candidate
			n++
		}
		call.sent = true
	}
	return at[:n], send[:n], ""
}

func finite(v float32) bool { return !math.IsNaN(float64(v)) && !math.IsInf(float64(v), 0) }

// ask sends the candidates and fills their scores. It returns "" or the reason why the call failed.
func (s *Service) ask(ctx context.Context, call *tally, question string, scores []*rerankv1alpha1.Score, at []int, send []string) string {
	out, reason := call.rerank(ctx, question, send)
	if reason != "" {
		return reason
	}
	if len(out.Scores) != len(send) {
		s.state.lost()
		return ReasonKilled
	}
	for k, got := range out.Scores {
		switch {
		case got.Refused != "":
			scores[at[k]] = refused(itemReason(got.Refused))
		case !finite(got.Value):
			scores[at[k]] = refused(ReasonUnfit)
		default:
			scores[at[k]] = &rerankv1alpha1.Score{Result: &rerankv1alpha1.Score_Score{Score: got.Value}}
		}
		if scores[at[k]].GetRefused() == ReasonKilled {
			s.state.lost()
		}
	}
	return ""
}

// check holds the server to the order of the plain questions, unless a pass is still good. It returns "" or the reason why the call
// failed. After a failed check the reason is denied until one passes: waiting repairs nothing.
func (s *Service) check(ctx context.Context, call *tally) string {
	if len(s.c.Checks) == 0 || s.state.good() {
		return ""
	}
	defer s.yield.call()() // a renewal at work makes way
	select {
	case s.checking <- struct{}{}:
		defer func() { <-s.checking }()
	case <-ctx.Done():
		return ReasonEngine
	}
	if s.state.good() { // another call ran it while this one waited
		return ""
	}
	return s.run(ctx, call)
}

// run runs the check, for a caller that holds its turn. It returns "" for a pass, or the reason a call gets. A check that was given up is
// not judged and not logged: it says nothing of the server.
func (s *Service) run(ctx context.Context, call *tally) string {
	start := s.state.start()
	why, reason := s.plain(ctx, call)
	if call.isDropped() {
		return ReasonEngine
	}
	switch {
	case why != "":
		s.state.fail()
		s.say(ctx, slog.LevelError, "rerank: the server does not order plain texts right: calls are denied", slog.String("failed", why))
		return ReasonDenied
	case reason != "": // the check could not run
		s.say(ctx, slog.LevelWarn, "rerank: the score check could not run", slog.String("reason", reason))
		if s.state.isFailed() {
			return ReasonDenied
		}
		return reason
	}
	if !s.state.pass(start) {
		return ReasonDenied
	}
	return ""
}

// plain sends the questions of the check. It says why the check failed, or the reason why it could not be judged, or neither.
func (s *Service) plain(ctx context.Context, call *tally) (why, reason string) {
	for _, c := range s.c.Checks {
		out, failed := call.rerank(ctx, c.Question, c.Candidates)
		if call.isDropped() {
			return "", ReasonEngine // whatever the backend gave, it is not judged
		}
		switch failed {
		case "":
		case ReasonBound, ReasonDeclined, ReasonUnfit:
			// The texts are fixed and good: a server that will not take them is not set up for the model.
			return "the plain texts were refused: " + failed, ""
		case ReasonSlow:
			return "", ReasonEngine // no text of the call is to blame
		default:
			return "", failed
		}
		why, unjudged := s.compare(out.Scores, c)
		if why != "" {
			return why, ""
		}
		if unjudged != "" {
			reason = unjudged // another question may still show a wrong model
		}
	}
	return "", reason
}

// compare judges the scores of one question.
func (s *Service) compare(got []Score, c Check) (why, reason string) {
	if len(got) != len(c.Candidates) {
		s.state.lost()
		return "", ReasonKilled
	}
	answer := got[c.Answer]
	for i, g := range got {
		switch {
		case g.Refused == ReasonKilled:
			s.state.lost()
			reason = ReasonKilled
		case g.Refused != "":
			return "a plain text was refused", ""
		case !finite(g.Value):
			return "no usable score", ""
		case i != c.Answer && answer.Refused == "" && g.Value >= answer.Value:
			return "order", ""
		}
	}
	return "", reason
}

// say logs a line about the check when it differs from the last one, so that a server that stays away or wrong does not fill the log.
// The value is a word of this package, never one of the server.
func (s *Service) say(ctx context.Context, level slog.Level, msg string, a slog.Attr) {
	if s.state.news(msg + a.Value.String()) {
		s.c.Logger.LogAttrs(ctx, level, msg, slog.String("build", s.c.Build), a) //nolint:sloglint // every caller gives a constant sentence of this package
	}
}

// tally is what one call sent to the server and what that cost.
type tally struct {
	s      *Service
	sent   bool
	killed bool
	// Sums of the counts; lacks say that a request had none.
	input, output           uint64
	counted                 bool
	lacksInput, lacksOutput bool
	retryAfter              time.Duration
	// dropped, when set, says by an error that the program or a call gave this check up: a request that fails then says nothing
	// of the server.
	dropped func() error
}

func (t *tally) isDropped() bool { return t.dropped != nil && t.dropped() != nil }

func (t *tally) add(u model.Usage) {
	t.counted = true
	if u.InputTokens == nil {
		t.lacksInput = true
	} else {
		t.input += *u.InputTokens
	}
	if u.OutputTokens == nil {
		t.lacksOutput = true
	} else {
		t.output += *u.OutputTokens
	}
}

func (t *tally) total() model.Usage {
	var u model.Usage
	if t.counted && !t.lacksInput {
		u.InputTokens = &t.input
	}
	if t.counted && !t.lacksOutput {
		u.OutputTokens = &t.output
	}
	model.SetCost(&u, t.s.c.Price)
	return u
}

// rerank asks the backend once. It returns "" or the reason why the whole request failed.
func (t *tally) rerank(ctx context.Context, question string, candidates []string) (Output, string) {
	out, err := t.s.c.Backend.Rerank(ctx, question, slices.Clone(candidates))
	if err != nil {
		return Output{}, t.failed(ctx, err)
	}
	t.sent = true
	t.add(out.Usage)
	return out, ""
}

// failed sorts an error of the backend and notes what it says about the server.
func (t *tally) failed(ctx context.Context, err error) string {
	reason := t.sort(ctx, err)
	// Down, broken or hung: whatever answers next may be another server.
	if (reason == ReasonEngine || reason == ReasonKilled || reason == ReasonSlow) && !t.isDropped() {
		t.s.state.lost()
	}
	return reason
}

// sort is the reason an error of the backend gives the call.
func (t *tally) sort(ctx context.Context, err error) string {
	_, reason := model.Classify(err)
	if a, ok := model.AttemptOf(err); ok {
		t.sent = true
		t.add(a.Usage)
		t.retryAfter = max(t.retryAfter, a.RetryAfter)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) && (reason == "" || reason == ReasonEngine) {
		// Once something of the call was sent, the time it took is the call's; before that, the server cannot work now.
		if t.sent {
			return ReasonSlow
		}
		return ReasonEngine
	}
	switch {
	case reason == "":
		reason = ReasonKilled
	case reason == ReasonEngine && t.killed:
		reason = ReasonKilled // what failed first may be what stopped the server
	}
	t.killed = t.killed || reason == ReasonKilled
	return reason
}

// refusal is the error of the call, with an Attempt when something of it was sent.
func (t *tally) refusal(reason string) error {
	var attempt *model.Attempt
	if t.sent {
		attempt = &model.Attempt{Engine: t.s.c.Engine, Build: t.s.c.Build, Usage: t.total(), RetryAfter: t.retryAfter}
	}
	return model.Refuse(reason, attempt)
}

func engineProto(e model.Engine) *rerankv1alpha1.Engine {
	return &rerankv1alpha1.Engine{Name: e.Name, Version: e.Version, Model: e.Model, Service: e.Service}
}

func usageProto(u model.Usage) *rerankv1alpha1.Usage {
	return &rerankv1alpha1.Usage{
		InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, ReasoningTokens: u.ReasoningTokens, CostMicros: u.CostMicros,
		Currency: u.Currency,
	}
}

func priceProto(p *model.Price) *rerankv1alpha1.Price {
	if p == nil {
		return nil
	}
	return &rerankv1alpha1.Price{
		Currency: p.Currency, InputPerMillionMicros: p.InputPerMillionMicros, OutputPerMillionMicros: p.OutputPerMillionMicros,
	}
}
