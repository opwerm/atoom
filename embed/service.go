package embed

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
	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
	"atoom.id/embed/gen/atoom/embed/v1alpha1/embedv1alpha1connect"
	"atoom.id/model"
	"atoom.id/model/picture"
)

// The most a driver may be started with: a request and an answer each stay below one message of [model.ReadMaxBytes] on the binary
// wire.
const (
	MaxTexts      = 1024
	MaxCallBytes  = 3 << 20
	MaxDimensions = 1 << 14
)

// DefaultSimilarity is the least cosine between a reference vector and the server's for the same text.
const DefaultSimilarity = 0.99

// DefaultCheckEvery is how long a passed check is good: a server replaced while no call failed is noticed after at most this.
const DefaultCheckEvery = 10 * time.Minute

// DefaultLimits are the limits of a driver whose host sets none: one small model on a small machine at home.
func DefaultLimits() *embedv1alpha1.Limits {
	return &embedv1alpha1.Limits{
		Texts: 64, TextBytes: 32 << 10, CallBytes: 1 << 20, WallMs: 300_000, Concurrency: 1, QuestionConcurrency: 2,
	}
}

// Backend asks the model server for a driver. It keeps the rules of the client: reach, no redirect, no proxy, no server message in
// an error. The server must be started with cutting of long texts off.
type Backend interface {
	// Embed gives one [Embedding] for each text, in the order of the texts, which have their prefix already. It sends them in small
	// pieces, one piece at a time, so that a question waits behind one piece at most. An error is made with [model.Refuse] and is a
	// call that failed as a whole.
	Embed(ctx context.Context, texts []string) (Output, error)
}

// TokenCounter is a [Backend] whose server can count tokens. It is needed when Limits.text_tokens is set.
type TokenCounter interface {
	// Tokens is the number of tokens the model reads for text. An error is made with [model.Refuse].
	Tokens(ctx context.Context, text string) (uint64, error)
}

// Output is what a [Backend] got.
type Output struct {
	Items []Embedding
	Usage model.Usage // of every request together; the service sets the cost
	// Restarted says that the server was found started again while the backend asked it: the one that passed the checks may be
	// gone, and they run again.
	Restarted bool
}

// Embedding is what the server gave for one text: its vector as it came, or a reason why it has none.
type Embedding struct {
	Vector  []float32
	Refused string // "", or bound, broken, declined, unfit or killed
}

// Reference is a fixed text of a model and its vector from the model's reference library.
type Reference struct {
	Text   string // sent as it is, with no prefix
	Vector []float32
}

// Config is what a driver makes a [Service] of.
type Config struct {
	Backend Backend
	Model   Model
	// Engine is what Capabilities and every answer say: name, version, model and service.
	Engine model.Engine
	// Build changes with the server, its version, the quantisation and the driver's own rules. The service adds the space.
	Build string
	Data  model.DataFlow
	Price *model.Price
	// Limits are the limits in force; nil is [DefaultLimits].
	Limits *embedv1alpha1.Limits
	// Reference are the texts the server is checked with; none: the space stays unchecked.
	Reference []Reference
	// Similarity is the least cosine of the check, below 1: the cosine of a vector with itself comes out a little under 1. 0 is
	// [DefaultSimilarity].
	Similarity float64
	// PictureReference are the pictures the server is checked with; none: the picture check stays unchecked. Only for a
	// [PictureBackend].
	PictureReference []PictureReference
	// PictureSimilarity is the least cosine of that check, below 1; 0 is [DefaultSimilarity].
	PictureSimilarity float64
	// CheckEvery is how long a passed check is good: the next call after it checks again, unless [Service.Renew] has renewed it
	// ahead of time. 0 is [DefaultCheckEvery].
	CheckEvery time.Duration
	// Logger gets a line when a check fails or cannot run. Never a text or a vector. Nil is slog.Default().
	Logger *slog.Logger
}

// Service serves the port over a [Backend].
type Service struct {
	embedv1alpha1connect.UnimplementedEmbedServiceHandler
	c                    Config
	space                string
	build                string
	documents, questions *model.Gate
	texts, pictures      *checked
	seeing               PictureBackend // nil: the driver takes no pictures
}

// checked is the check of one kind of input against its reference vectors.
type checked struct {
	state      spaceState
	turn       chan struct{} // lets one call at a time run the check
	yield      yield         // stops a renewal that a call would wait for
	want       [][]float32   // the reference vectors, of length 1
	similarity float64
	// ask sends the reference inputs, in the order of want.
	ask func(context.Context, *tally) (Output, string)
	// The lines of the log: the check could not run, it failed, and a wrong length with nothing to check again with.
	cannot, denied, once string
}

func newChecked(similarity float64) *checked {
	return &checked{turn: make(chan struct{}, 1), similarity: similarity}
}

// textCheck is the check of the reference texts.
func (s *Service) textCheck() *checked {
	c := newChecked(s.c.Similarity)
	c.cannot = "embed: the space check could not run"
	c.denied = "embed: the server is not the model of this space: calls are denied"
	c.once = "embed: the server is not the model of this space: only this call is denied"
	texts := make([]string, len(s.c.Reference))
	for i, r := range s.c.Reference {
		texts[i] = r.Text
		c.want = append(c.want, r.Vector)
	}
	c.ask = func(ctx context.Context, call *tally) (Output, string) { return call.embed(ctx, texts) }
	return c
}

// lost says that the server may be another one now: both checks run again.
func (s *Service) lost() {
	s.texts.state.lost()
	s.pictures.state.lost()
}

var _ embedv1alpha1connect.EmbedServiceHandler = (*Service)(nil)

// New makes the service of a driver, and refuses settings that no driver may start with.
func New(c Config) (*Service, error) {
	if c.Limits == nil {
		c.Limits = DefaultLimits()
	}
	c.Limits = proto.CloneOf(c.Limits)
	if c.Similarity == 0 {
		c.Similarity = DefaultSimilarity
	}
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
	l, m := c.Limits, c.Model
	_, counts := c.Backend.(TokenCounter)
	seeing, takes := c.Backend.(PictureBackend)
	switch {
	case c.Backend == nil:
		return nil, errors.New("embed: no backend")
	case m.Name == "" || m.Dimensions == 0 || m.Dimensions > MaxDimensions:
		return nil, fmt.Errorf("embed: a model has a name and 1 to %d dimensions", MaxDimensions)
	case c.Engine.Name == "" || c.Engine.Version == "" || c.Engine.Model == "" || c.Engine.Service == "" || c.Build == "":
		return nil, errors.New("embed: the engine has a name, version, model and service, and there is a build")
	case l.GetTexts() == 0 || l.GetTexts() > MaxTexts:
		return nil, fmt.Errorf("embed: texts is 1 to %d", MaxTexts)
	case uint64(l.GetTexts())*(4*uint64(m.Dimensions)+16) > model.MaxAnswerBytes:
		return nil, errors.New("embed: the vectors of one call do not fit an answer: fewer texts")
	case l.GetTextBytes() == 0 || l.GetCallBytes() == 0 || l.GetCallBytes() > MaxCallBytes:
		return nil, fmt.Errorf("embed: text_bytes is set and call_bytes is 1 to %d", MaxCallBytes)
	case l.GetTextTokens() > 0 && !counts:
		return nil, errors.New("embed: text_tokens needs a backend that counts tokens")
	case math.IsNaN(c.Similarity) || c.Similarity <= 0 || c.Similarity >= 1:
		return nil, errors.New("embed: the similarity is above 0 and below 1")
	case c.CheckEvery < 0:
		return nil, errors.New("embed: the time a check is good for is not negative")
	}
	c.Reference = slices.Clone(c.Reference)
	for i, r := range c.Reference {
		v, ok := unit(r.Vector)
		if r.Text == "" || len(r.Vector) != int(m.Dimensions) || !ok {
			return nil, fmt.Errorf("embed: reference %d has no text, or no vector of the model's dimensions", i)
		}
		c.Reference[i].Vector = v
	}
	if err := c.pictureSetup(takes); err != nil {
		return nil, err
	}
	s := &Service{c: c, space: SpaceName(m), seeing: seeing}
	s.build = c.Build + "/" + s.space
	s.texts, s.pictures = s.textCheck(), s.pictureCheck()
	for _, k := range []*checked{s.texts, s.pictures} {
		k.state.now, k.state.every = time.Now, c.CheckEvery
	}
	// The gate of a model call holds the reach, the places and the wall time. It needs limits of a task that this port has not.
	// Pictures take the places of the documents, so they pass the same gate.
	gate := func(places uint32, pictures bool) (*model.Gate, error) {
		limits := model.Limits{TextBytes: 1, OutputTokens: 1, AnswerBytes: 1, WallMs: l.GetWallMs(), Concurrency: places}
		if pictures {
			limits.Pictures, limits.PictureBytes, limits.PicturePixels = 1, l.GetPictureBytes(), l.GetPicturePixels()
			limits.SendPixelsSide = l.GetSendPixelsSide()
		}
		return model.NewGate(model.GateConfig{Reach: c.Data.Reach, Regions: c.Data.Regions, Pictures: pictures, Limits: limits})
	}
	var err error
	if s.documents, err = gate(l.GetConcurrency(), takes); err != nil {
		return nil, err
	}
	if s.questions, err = gate(l.GetQuestionConcurrency(), false); err != nil {
		return nil, err
	}
	return s, nil
}

// NewHandler returns the path and the handler of a service: the Connect handler with the codecs that echo nothing, behind the bounds
// of the upload, reading at most model.ReadMaxBytes of a message.
func NewHandler(svc embedv1alpha1connect.EmbedServiceHandler, upload model.Upload, opts ...connect.HandlerOption) (string, http.Handler) {
	options := append([]connect.HandlerOption{connect.WithReadMaxBytes(model.ReadMaxBytes)}, opts...)
	path, h := embedv1alpha1connect.NewEmbedServiceHandler(svc, codec.HandlerOptions(options...)...)
	h = model.LimitUpload(upload, embedv1alpha1connect.EmbedServiceEmbedPictureProcedure, h)
	return path, model.LimitUpload(upload, embedv1alpha1connect.EmbedServiceEmbedProcedure, h)
}

// Handler is [NewHandler] of the service, for a server or socket.InProcess.
func (s *Service) Handler() (string, http.Handler) { return NewHandler(s, model.Upload{}) }

// Capabilities says what the driver takes.
func (s *Service) Capabilities(context.Context, *connect.Request[embedv1alpha1.CapabilitiesRequest]) (*connect.Response[embedv1alpha1.CapabilitiesResponse], error) {
	res := &embedv1alpha1.CapabilitiesResponse{
		Engine: engineProto(s.c.Engine), Build: s.build, Space: s.space, Dimensions: s.c.Model.Dimensions,
		SpaceCheck: s.texts.state.spaceCheck(), Limits: proto.CloneOf(s.c.Limits),
		Data: &embedv1alpha1.DataFlow{
			Reach: embedv1alpha1.Reach(s.c.Data.Reach), Destination: s.c.Data.Destination, Regions: slices.Clone(s.c.Data.Regions), //nolint:gosec // 1 to 3
		},
		Price: priceProto(s.c.Price),
	}
	if s.seeing != nil {
		res.PictureTypes, res.PictureCheck = picture.Types(), s.pictures.state.spaceCheck()
	}
	return connect.NewResponse(res), nil
}

// noChunks is the stream of a call that is one message.
type noChunks struct{}

func (noChunks) Receive() bool         { return false }
func (noChunks) Chunk() ([]byte, bool) { return nil, false }
func (noChunks) Err() error            { return nil }

// Embed takes one call: is it a request, is it within the limits of a call, may it travel there, is there a place for its role.
func (s *Service) Embed(ctx context.Context, r *connect.Request[embedv1alpha1.EmbedRequest]) (*connect.Response[embedv1alpha1.EmbedResponse], error) {
	req := r.Msg
	texts, reach := req.GetTexts(), req.GetAllowedReach()
	var gate *model.Gate
	var prefix string
	switch req.GetRole() {
	case embedv1alpha1.Role_ROLE_QUESTION:
		gate, prefix = s.questions, s.c.Model.QuestionPrefix
	case embedv1alpha1.Role_ROLE_DOCUMENT:
		gate, prefix = s.documents, s.c.Model.DocumentPrefix
	default:
		return nil, refuse(connect.CodeInvalidArgument, ReasonSchema, "role")
	}
	switch {
	case len(texts) == 0:
		return nil, refuse(connect.CodeInvalidArgument, ReasonSchema, "texts")
	case reach < embedv1alpha1.Reach_REACH_MACHINE || reach > embedv1alpha1.Reach_REACH_HOSTED:
		return nil, refuse(connect.CodeInvalidArgument, ReasonSchema, "allowed_reach")
	}
	var bytes uint64
	for _, t := range texts {
		bytes += uint64(len(t))
	}
	if uint64(len(texts)) > uint64(s.c.Limits.GetTexts()) || bytes > s.c.Limits.GetCallBytes() {
		return nil, refuse(connect.CodeFailedPrecondition, ReasonBound, "texts")
	}
	task := &model.Task{
		Version: "embed", Inputs: []model.Input{{Text: "."}}, MaxOutputTokens: 1,
		AllowedReach: model.Reach(reach), AllowedRegions: req.GetAllowedRegions(),
	}
	res, err := model.Do(ctx, gate, task, noChunks{}, func(ctx context.Context, _ *model.Question) (*embedv1alpha1.EmbedResponse, error) {
		return s.answer(ctx, prefix, texts)
	})
	if err != nil {
		return nil, outward(err)
	}
	return connect.NewResponse(res), nil
}

func refused(reason string) *embedv1alpha1.Item {
	return &embedv1alpha1.Item{Result: &embedv1alpha1.Item_Refused{Refused: reason}}
}

// answer makes the items of a call. Item i belongs to text i. Its error is made with model.Refuse.
func (s *Service) answer(ctx context.Context, prefix string, texts []string) (*embedv1alpha1.EmbedResponse, error) {
	items := make([]*embedv1alpha1.Item, len(texts))
	var at []int      // the indexes of the texts that are sent
	var send []string // and what is sent for each
	for i, t := range texts {
		switch {
		case t == "" || !utf8.ValidString(t):
			items[i] = refused(ReasonBroken)
		case uint64(len(t)) > s.c.Limits.GetTextBytes():
			items[i] = refused(ReasonBound) // never cut and never split: the host does that
		default:
			at, send = append(at, i), append(send, prefix+t)
		}
	}
	call := &tally{s: s}
	since := s.texts.state.awayCount()
	if len(send) > 0 {
		if reason := s.check(ctx, call, s.texts); reason != "" {
			return nil, call.refusal(reason)
		}
	}
	at, send, reason := s.count(ctx, call, items, at, send)
	if reason == "" && len(send) > 0 {
		reason = s.ask(ctx, call, items, at, send)
	}
	// The server was lost or found wrong while this call was at work: its vectors may be another model's. One more check, no loop.
	// After a failed check this denies a call with nothing to send too.
	if reason == "" && s.texts.state.doubtful(since) {
		reason = s.check(ctx, call, s.texts)
	}
	if reason != "" {
		return nil, call.refusal(reason)
	}
	return &embedv1alpha1.EmbedResponse{
		Items: items, Space: s.space, Dimensions: s.c.Model.Dimensions, Engine: engineProto(s.c.Engine), Build: s.build,
		Usage: usageProto(call.total()),
	}, nil
}

// probe is a text that any tokenizer can count.
const probe = "a"

// count refuses the texts over text_tokens, or that the server cannot count, in their items. It returns those left to send, or the
// reason why the call failed. A driver with no limit of tokens sends all.
func (s *Service) count(ctx context.Context, call *tally, items []*embedv1alpha1.Item, at []int, send []string) ([]int, []string, string) {
	limit := uint64(s.c.Limits.GetTextTokens())
	if limit == 0 {
		return at, send, ""
	}
	counter := s.c.Backend.(TokenCounter) // New saw to it that it is one
	n := 0
	for k, text := range send {
		tokens, err := counter.Tokens(ctx, text)
		switch {
		case err != nil:
			_, said := model.Classify(err)
			reason := call.failed(ctx, err)
			oneText := reason == ReasonKilled || reason == ReasonBound || reason == ReasonDeclined || reason == ReasonUnfit
			// A server that is away is not one text's fault, also after one that was.
			if said == ReasonEngine || !oneText {
				return nil, nil, reason
			}
			// A server that fails on every count must not refuse every text: before one is blamed, a count that is known to be
			// good. If that fails, the call does.
			if reason == ReasonKilled {
				if _, bad := counter.Tokens(ctx, probe); bad != nil {
					return nil, nil, call.failed(ctx, bad)
				}
				call.killed = false // the server is there: what comes later is not this text's doing
			}
			items[at[k]] = refused(reason)
			continue
		case tokens > limit:
			items[at[k]] = refused(ReasonBound)
		default:
			at[n], send[n] = at[k], text
			n++
		}
		call.sent = true
	}
	return at[:n], send[:n], ""
}

// ask sends the texts and fills their items. It returns "" or the reason why the call failed.
func (s *Service) ask(ctx context.Context, call *tally, items []*embedv1alpha1.Item, at []int, send []string) string {
	out, reason := call.embed(ctx, send)
	if reason != "" {
		return reason
	}
	if len(out.Items) != len(send) {
		s.lost()
		return ReasonKilled
	}
	for k, e := range out.Items {
		item, reason := s.item(ctx, s.texts, e)
		if reason != "" {
			return reason
		}
		items[at[k]] = item
	}
	return ""
}

// item is what one input got. It returns the reason why the call failed, or "". of is the check of the input's kind.
func (s *Service) item(ctx context.Context, of *checked, e Embedding) (*embedv1alpha1.Item, string) {
	var item *embedv1alpha1.Item
	switch {
	case e.Refused != "":
		item = refused(itemReason(e.Refused))
	case len(e.Vector) == 0:
		item = refused(ReasonKilled)
	case len(e.Vector) != int(s.c.Model.Dimensions):
		// Another length is another model, not a bad input.
		s.wrongModel(ctx, of, "dimensions")
		return nil, ReasonDenied
	default:
		v, ok := unit(e.Vector)
		if !ok {
			return refused(ReasonUnfit), ""
		}
		item = &embedv1alpha1.Item{Result: &embedv1alpha1.Item_Vector{Vector: &embedv1alpha1.Vector{Values: v}}}
	}
	if item.GetRefused() == ReasonKilled {
		s.lost()
	}
	return item, ""
}

// unit makes the length of a vector 1. False: a value that is no finite number, or all zero.
func unit(v []float32) ([]float32, bool) {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if !(sum > 0) || math.IsInf(sum, 0) { // NaN is not above 0
		return nil, false
	}
	norm := math.Sqrt(sum)
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = float32(float64(x) / norm)
	}
	return out, true
}

// check compares the server with the reference vectors, unless a pass is still good. It returns "" or the reason why the call
// failed. After a failed check the reason is denied until one passes: waiting repairs nothing.
func (s *Service) check(ctx context.Context, call *tally, of *checked) string {
	if len(of.want) == 0 || of.state.good() {
		return ""
	}
	defer of.yield.call()() // a renewal at work makes way
	select {
	case of.turn <- struct{}{}:
		defer func() { <-of.turn }()
	case <-ctx.Done():
		return ReasonEngine
	}
	if of.state.good() { // another call ran it while this one waited
		return ""
	}
	return s.run(ctx, call, of)
}

// run runs a check, for a caller that holds its turn. It returns "" for a pass, or the reason a call gets. A check that was given up is
// not judged and not logged: it says nothing of the server.
func (s *Service) run(ctx context.Context, call *tally, of *checked) string {
	start := of.state.start()
	var why string
	out, reason := of.ask(ctx, call)
	if call.isDropped() {
		return ReasonEngine // whatever the backend gave
	}
	switch reason {
	case "":
		why, reason = s.compare(of, out.Items)
	case ReasonBound, ReasonDeclined, ReasonUnfit:
		// The references are fixed and good: a server that will not take them is not set up for the model.
		why = "the references were refused: " + reason
	case ReasonSlow:
		reason = ReasonEngine // nothing of the call is to blame
	}
	switch {
	case why != "":
		s.wrongModel(ctx, of, why)
		return ReasonDenied
	case reason != "": // the check could not run
		s.say(ctx, of, slog.LevelWarn, of.cannot, slog.String("reason", reason))
		if of.state.isFailed() {
			return ReasonDenied
		}
		return reason
	}
	if !of.state.pass(start) {
		return ReasonDenied
	}
	return ""
}

// compare says why the check failed, or the reason why it could not be judged, or neither.
func (s *Service) compare(of *checked, got []Embedding) (why, reason string) {
	if len(got) != len(of.want) {
		s.lost()
		return "", ReasonKilled
	}
	for i, e := range got {
		if e.Refused == ReasonKilled || e.Refused == "" && len(e.Vector) == 0 {
			s.lost()
			reason = ReasonKilled
			continue // another reference may still show a wrong model
		}
		want := of.want[i]
		v, ok := unit(e.Vector)
		switch {
		case e.Refused != "":
			return "a reference was refused", ""
		case len(e.Vector) != len(want):
			return "dimensions", ""
		case !ok:
			return "no usable vector", ""
		}
		var cosine float64
		for k := range v {
			cosine += float64(v[k]) * float64(want[k])
		}
		if cosine < of.similarity {
			return "similarity", ""
		}
	}
	return "", reason
}

// wrongModel marks a check as failed, when there is something to check it again with. A wrong answer to a picture makes the
// texts run their check again.
func (s *Service) wrongModel(ctx context.Context, of *checked, why string) {
	if of != s.texts {
		s.texts.state.lost()
	}
	if len(of.want) == 0 {
		s.c.Logger.LogAttrs(ctx, slog.LevelError, of.once, slog.String("space", s.space), slog.String("failed", why)) //nolint:sloglint // a constant sentence of this package, by the kind of input
		return
	}
	of.state.fail()
	s.say(ctx, of, slog.LevelError, of.denied, slog.String("failed", why))
}

// say logs a line about the check when it differs from the last one, so that a server that stays away or wrong does not fill the log.
// The value is a word of this package, never one of the server.
func (s *Service) say(ctx context.Context, of *checked, level slog.Level, msg string, a slog.Attr) {
	if of.state.news(msg + a.Value.String()) {
		s.c.Logger.LogAttrs(ctx, level, msg, slog.String("space", s.space), a) //nolint:sloglint // every caller gives a constant sentence of this package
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

// embed asks the backend once. It returns "" or the reason why the whole request failed.
func (t *tally) embed(ctx context.Context, texts []string) (Output, string) {
	out, err := t.s.c.Backend.Embed(ctx, texts)
	if err != nil {
		return Output{}, t.failed(ctx, err)
	}
	t.answered(out)
	return out, ""
}

// answered notes what an answer of the backend cost and says about the server.
func (t *tally) answered(out Output) {
	t.sent = true
	t.add(out.Usage)
	if out.Restarted && !t.isDropped() {
		t.s.lost()
	}
}

// failed sorts an error of the backend and notes what it says about the server.
func (t *tally) failed(ctx context.Context, err error) string {
	reason := t.sort(ctx, err)
	// Down, broken or hung: whatever answers next may be another server.
	if (reason == ReasonEngine || reason == ReasonKilled || reason == ReasonSlow) && !t.isDropped() {
		t.s.lost()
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
		attempt = &model.Attempt{Engine: t.s.c.Engine, Build: t.s.build, Usage: t.total(), RetryAfter: t.retryAfter}
	}
	return model.Refuse(reason, attempt)
}

func engineProto(e model.Engine) *embedv1alpha1.Engine {
	return &embedv1alpha1.Engine{Name: e.Name, Version: e.Version, Model: e.Model, Service: e.Service}
}

func usageProto(u model.Usage) *embedv1alpha1.Usage {
	return &embedv1alpha1.Usage{
		InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, ReasoningTokens: u.ReasoningTokens, CostMicros: u.CostMicros,
		Currency: u.Currency,
	}
}

func priceProto(p *model.Price) *embedv1alpha1.Price {
	if p == nil {
		return nil
	}
	return &embedv1alpha1.Price{
		Currency: p.Currency, InputPerMillionMicros: p.InputPerMillionMicros, OutputPerMillionMicros: p.OutputPerMillionMicros,
	}
}
