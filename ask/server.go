package ask

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	askv1alpha1 "atoom.id/ask/gen/atoom/ask/v1alpha1"
	"atoom.id/ask/gen/atoom/ask/v1alpha1/askv1alpha1connect"
	"atoom.id/common/codec"
	"atoom.id/sentence"
)

// DefaultSendTimeout is the default of [Options.SendTimeout].
const DefaultSendTimeout = 30 * time.Second

const (
	// retention is how long an ended question is kept after its expiry (or its end, if later).
	retention     = 5 * time.Minute
	finishTimeout = 10 * time.Second
	maxKept       = 10_000 // questions held, open and ended
	maxWaiters    = 100    // calls of Get that wait at once
	maxHeld       = 16     // presses kept while a question is being posted
	sweepEvery    = time.Second
	keysPerCaller = 10_000
)

// pressLogRate holds the lines about presses that changed nothing, for each verdict and destination.
var pressLogRate = sentence.Rate{Count: 20, Per: sentence.Duration(time.Minute)}

var idForm = regexp.MustCompile(`\A[A-Za-z0-9_-]{22}\z`)

// Options are the settings of a [Service].
type Options struct {
	Config Config
	Driver Driver
	// Build names the driver and its version; the service adds a digest of the templates.
	Build string
	// Caller names the caller of a call; nil is [sentence.Caller], that of atoom.id/socket. A call whose caller is not known may use
	// nothing.
	Caller func(context.Context) (string, bool)
	// SendTimeout bounds the one try to show a question, within the caller's deadline; 0 is [DefaultSendTimeout].
	SendTimeout time.Duration
	// Logger gets the lines the contract names; nil is slog.Default().
	Logger *slog.Logger
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

type status int

const (
	posting status = iota
	open
	answered
	expired
	cancelled
)

type question struct {
	id, caller, destination string
	template                string
	to, people              []string
	answers                 []string
	reference               string
	expires, forget         time.Time
	wallExpires             time.Time     // expires by the wall clock, which runs while a machine sleeps
	ended                   chan struct{} // closed when the question ended
	held                    []Press       // presses that came while the question was being posted
	status                  status
	choice                  int
	person                  string
	answeredAt              time.Time
}

type opened struct {
	unknown bool
	id      string
	expires time.Time
	locale  string
}

// Service serves the ask port over a [Driver]. Its open questions are in memory: a restart means no.
type Service struct {
	cfg     *config
	driver  Driver
	build   string
	caller  func(context.Context) (string, bool)
	timeout time.Duration
	log     *slog.Logger
	now     func() time.Time

	hash     *sentence.Hasher
	keys     sentence.Memory[opened]
	limits   sentence.Limiter
	quiet    sentence.Limiter // of the log
	wall     func(time.Time) time.Time
	waiters  chan struct{}
	finishes sync.WaitGroup

	mu        sync.Mutex
	questions map[string]*question
}

// New checks the configuration whole and makes the service; it fails when anything of it is wrong. The host also calls
// [Service.Run], which ends questions whose time passed.
func New(o Options) (*Service, error) {
	if o.Driver == nil {
		return nil, errors.New("ask: no driver")
	}
	cfg, err := compile(o.Config, o.Driver)
	if err != nil {
		return nil, err
	}
	if o.Caller == nil {
		o.Caller = sentence.Caller
	}
	if o.SendTimeout <= 0 {
		o.SendTimeout = DefaultSendTimeout
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	s := &Service{
		cfg: cfg, driver: o.Driver, build: o.Build + "+" + cfg.digest, caller: o.Caller, timeout: o.SendTimeout, log: o.Logger,
		now: o.Now, hash: sentence.NewHasher(), waiters: make(chan struct{}, maxWaiters), questions: map[string]*question{},
		// Round(0) takes the monotonic reading off a time, so that a comparison is one of wall clocks.
		wall: func(t time.Time) time.Time { return t.Round(0) },
	}
	s.keys.PerCaller = keysPerCaller
	return s, nil
}

// Handler returns the path and the handler of the service: the Connect handler with the codecs that echo nothing.
func (s *Service) Handler(opts ...connect.HandlerOption) (string, http.Handler) {
	return askv1alpha1connect.NewAskServiceHandler(s, codec.HandlerOptions(opts...)...)
}

// Run ends the questions whose time passed, so that their buttons are removed, until ctx ends. It then waits for the buttons of the
// ended ones.
func (s *Service) Run(ctx context.Context) error {
	ticker := time.NewTicker(sweepEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.mu.Lock()
			s.sweep(s.now())
			s.mu.Unlock()
		case <-ctx.Done():
			s.finishes.Wait()
			return nil
		}
	}
}

// sweep ends what expired and forgets what was kept long enough; s.mu is held.
func (s *Service) sweep(now time.Time) {
	for id, q := range s.questions {
		s.expire(q, now)
		if q.status > open && !now.Before(q.forget) {
			delete(s.questions, id)
		}
	}
}

// expire ends an open question whose time passed; s.mu is held.
func (s *Service) expire(q *question, now time.Time) {
	// The monotonic clock stops while a machine sleeps, and the wall clock can be set back: whichever says so.
	if q.status == open && (!now.Before(q.expires) || !s.wall(now).Before(q.wallExpires)) {
		s.end(q, expired, now)
	}
}

// end ends an open question and has its buttons removed; s.mu is held.
func (s *Service) end(q *question, how status, now time.Time) {
	q.status = how
	q.forget = q.expires
	if now.After(q.forget) {
		q.forget = now
	}
	q.forget = q.forget.Add(retention)
	close(q.ended)
	ending := map[status]Ending{answered: EndAnswered, expired: EndExpired, cancelled: EndCancelled}[how]
	to, ref, caller, destination, template := slices.Clone(q.to), q.reference, q.caller, q.destination, q.template
	s.finishes.Add(1)
	go func() {
		defer s.finishes.Done()
		ctx, cancel := context.WithTimeout(context.Background(), finishTimeout)
		defer cancel()
		err := s.driver.Finish(ctx, to, ref, ending)
		s.log.LogAttrs(ctx, slog.LevelInfo, "ask: ended", slog.String("caller", caller), slog.String("template", template),
			slog.String("destination", destination), slog.String("how", ending.String()), slog.Bool("buttons_removed", err == nil))
	}()
}

// Answer takes one press of a button. It is how a driver hands in what its provider reported.
func (s *Service) Answer(p Press) Verdict {
	s.mu.Lock()
	v, q := s.apply(p)
	s.mu.Unlock()
	if v != Taken && v != Held {
		s.unchanged(v, q)
	}
	return v
}

// unchanged logs a press that changed nothing.
func (s *Service) unchanged(v Verdict, q *question) {
	attrs := []slog.Attr{slog.String("why", v.String())}
	key := v.String()
	if q != nil {
		attrs = append(attrs, slog.String("template", q.template), slog.String("destination", q.destination))
		key += " " + q.destination
	}
	// Anybody who can press can cause these lines, so they are limited, by real time.
	if ok, _ := s.quiet.Take(time.Now(), sentence.Limit{Key: key, Rate: pressLogRate}); !ok {
		return
	}
	s.log.LogAttrs(context.Background(), slog.LevelWarn, "ask: a press changed nothing", attrs...)
}

// apply takes one press; s.mu is held.
func (s *Service) apply(p Press) (Verdict, *question) {
	q := s.questions[p.ID]
	if q == nil {
		return Unrecognized, nil
	}
	now := s.now()
	s.expire(q, now)
	// The reference of a question that is being posted is not known yet: everything else is checked now.
	switch {
	case p.Choice < 0 || p.Choice >= len(q.answers) || (q.status != posting && p.Reference != q.reference):
		return Unrecognized, q
	case !slices.Contains(q.people, p.Person):
		return NotListed, q
	case q.status == posting:
		if len(q.held) >= maxHeld {
			return Unrecognized, q
		}
		q.held = append(q.held, p)
		return Held, q
	case q.status != open:
		return TooLate, q
	}
	q.choice, q.person, q.answeredAt = p.Choice, p.Person, now
	s.end(q, answered, now)
	return Taken, q
}

// Capabilities says what the caller may use.
func (s *Service) Capabilities(ctx context.Context, _ *connect.Request[askv1alpha1.CapabilitiesRequest]) (*connect.Response[askv1alpha1.CapabilitiesResponse], error) {
	caller, known := s.caller(ctx)
	may := func(callers []string) bool { return known && slices.Contains(callers, caller) }
	out := &askv1alpha1.CapabilitiesResponse{Build: s.build, Limits: &askv1alpha1.Limits{
		TextLimit: uint32(s.cfg.textLimit), LabelLimit: LabelLimit, //nolint:gosec // the driver's limit
		DefaultExpiry: durationpb.New(DefaultExpiry), MaxExpiry: durationpb.New(MaxExpiry), MaxWait: durationpb.New(MaxWait),
		OpenPerCaller: uint32(s.cfg.OpenPerCaller), //nolint:gosec // bounded
	}}
	for _, name := range slices.Sorted(maps.Keys(s.cfg.templates)) {
		if t := s.cfg.templates[name]; may(t.cfg.Callers) {
			out.Templates = append(out.Templates, &askv1alpha1.Template{
				Name: name, Answers: t.answers(), Locales: t.c.Locales(), DefaultLocale: t.c.DefaultLocale(),
			})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(s.cfg.Destinations)) {
		if may(s.cfg.Destinations[name].Callers) {
			out.Destinations = append(out.Destinations, &askv1alpha1.Destination{Name: name})
		}
	}
	return connect.NewResponse(out), nil
}

type asked struct {
	caller, destination, template, locale string
}

// Ask opens a question.
func (s *Service) Ask(ctx context.Context, req *connect.Request[askv1alpha1.AskRequest]) (*connect.Response[askv1alpha1.AskResponse], error) {
	start := time.Now()
	a := &asked{}
	res, outcome, err := s.ask(ctx, req.Msg, a)
	// Only configured names are logged.
	attrs := []slog.Attr{slog.String("caller", a.caller)}
	for _, kv := range [][2]string{{"template", a.template}, {"destination", a.destination}, {"locale", a.locale}} {
		if kv[1] != "" {
			attrs = append(attrs, slog.String(kv[0], kv[1]))
		}
	}
	attrs = append(attrs, slog.String("outcome", outcome), slog.Duration("took", time.Since(start)))
	s.log.LogAttrs(ctx, slog.LevelInfo, "ask", attrs...)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

func (s *Service) ask(ctx context.Context, m *askv1alpha1.AskRequest, a *asked) (*askv1alpha1.AskResponse, string, error) {
	fail := func(err *connect.Error) (*askv1alpha1.AskResponse, string, error) { return nil, err.Message(), err }
	failQuota := func(wait time.Duration) (*askv1alpha1.AskResponse, string, error) {
		return nil, ReasonQuota, refuseQuota(wait)
	}
	caller, known := s.caller(ctx)
	a.caller = caller
	switch {
	case !sentence.ValidName(m.GetTemplate()):
		return fail(refuse(ReasonSchema, "template"))
	case !sentence.ValidName(m.GetDestination()):
		return fail(refuse(ReasonSchema, "destination"))
	case !sentence.ValidKey(m.GetIdempotencyKey()):
		return fail(refuse(ReasonSchema, "idempotency_key"))
	case len(m.GetLocale()) > sentence.MaxLocale:
		return fail(refuse(ReasonSchema, "locale"))
	case len(m.GetFields()) > sentence.MaxFields:
		return fail(refuse(ReasonSchema, "fields"))
	}
	expiry := DefaultExpiry
	if d := m.GetExpiresIn(); d != nil {
		expiry = d.AsDuration()
		if d.CheckValid() != nil || expiry < MinExpiry || expiry > MaxExpiry {
			return fail(refuse(ReasonSchema, "expires_in"))
		}
	}
	t := s.cfg.templates[m.GetTemplate()]
	if t == nil || !known || !slices.Contains(t.cfg.Callers, caller) {
		return fail(refuse(ReasonTemplate, "template"))
	}
	a.template = t.name
	dst, ok := s.cfg.Destinations[m.GetDestination()]
	if !ok || !slices.Contains(dst.Callers, caller) {
		return fail(refuse(ReasonDestination, "destination"))
	}
	a.destination = m.GetDestination()

	values, err := t.c.Values(valuesOf(m.GetFields()))
	if err != nil {
		var fe *sentence.FieldError
		if !errors.As(err, &fe) {
			return fail(refuse(ReasonSchema, "fields"))
		}
		path := "fields"
		if fe.Field != "" {
			path += "." + fe.Field // a declared name, never the caller's
		}
		return fail(refuse(fe.Reason, path))
	}
	a.locale = t.c.Locale(m.GetLocale())
	text, reason := t.c.Render(a.locale, values, s.cfg.textLimit)
	if reason != "" {
		return fail(refuse(reason, "fields"))
	}
	labels, distinct := t.labels(a.locale, s.cfg.DefaultLocale, values)
	if !distinct {
		return fail(refuse(ReasonContent, "fields"))
	}

	parts := []string{a.destination, t.name, m.GetLocale(), strconv.FormatInt(int64(expiry), 10)}
	for _, name := range slices.Sorted(maps.Keys(values)) {
		parts = append(parts, name, values[name])
	}
	lookup, prior, claim, err := s.keys.Begin(ctx, s.now(), caller, m.GetIdempotencyKey(), s.hash.Sum(parts...))
	switch {
	case err != nil:
		code := connect.CodeCanceled
		if errors.Is(err, context.DeadlineExceeded) {
			code = connect.CodeDeadlineExceeded
		}
		return nil, "gone", connect.NewError(code, err) // no reason: no question of this call is open
	case lookup == sentence.Conflict:
		return fail(refuse(ReasonConflict, "idempotency_key"))
	case lookup == sentence.Repeat:
		return response(prior), "repeat", nil
	}
	defer claim.Drop() // after Keep it does nothing

	q := &question{
		id: newID(), caller: caller, destination: a.destination, template: t.name, to: slices.Clone(dst.To),
		people: slices.Clone(dst.People), answers: t.answers(), ended: make(chan struct{}),
	}
	wait, reason := s.admit(q, dst, expiry)
	switch reason {
	case ReasonBusy:
		return fail(refuse(ReasonBusy, ""))
	case ReasonQuota:
		return failQuota(wait)
	}
	// From here the question is held, as posting. It ends the call either opened or gone.
	stays := false
	defer func() {
		s.mu.Lock()
		if !stays {
			delete(s.questions, q.id)
		}
		s.mu.Unlock()
	}()
	ref, err := s.post(ctx, Question{ID: q.id, To: slices.Clone(q.to), Text: text, Labels: labels, Locale: a.locale, ExpiresAt: q.expires, People: slices.Clone(q.people)})
	var refused *PostError
	switch {
	case errors.As(err, &refused):
		if refused.Reason == ReasonQuota {
			return failQuota(refused.Wait)
		}
		return fail(refuse(refused.Reason, ""))
	case err != nil:
		o := opened{unknown: true, locale: a.locale}
		claim.Keep(o, q.expires)
		return response(o), "unknown", nil
	}
	stays = true
	s.mu.Lock()
	q.reference, q.status = ref, open
	// The presses that came meanwhile, in their order.
	var refusedPresses []Verdict
	for _, p := range q.held {
		if v, _ := s.apply(p); v != Taken {
			refusedPresses = append(refusedPresses, v)
		}
	}
	q.held = nil
	s.mu.Unlock()
	for _, v := range refusedPresses {
		s.unchanged(v, q)
	}
	o := opened{id: q.id, expires: q.expires, locale: a.locale}
	claim.Keep(o, q.expires.Add(retention))
	return response(o), "opened", nil
}

func (s *Service) post(ctx context.Context, q Question) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	return s.driver.Post(ctx, q)
}

// admit takes a place and a token for a question and holds it, or says why not: busy or quota.
func (s *Service) admit(q *question, dst Destination, expiry time.Duration) (time.Duration, string) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep(now)
	total, mine := 0, 0
	for _, other := range s.questions {
		if other.status <= open {
			total++
			if other.caller == q.caller {
				mine++
			}
		}
	}
	if total >= s.cfg.OpenTotal || mine >= s.cfg.OpenPerCaller || len(s.questions) >= maxKept {
		return 0, ReasonBusy
	}
	rate := dst.Rate.Or(s.cfg.Rate)
	if ok, wait := s.limits.Take(now, sentence.Limit{Key: q.destination + " " + q.caller, Rate: rate}); !ok {
		return wait, ReasonQuota
	}
	q.expires = now.Add(expiry)
	q.wallExpires = s.wall(now).Add(expiry)
	s.questions[q.id] = q
	return 0, ""
}

// Get says the state of a question of the caller.
func (s *Service) Get(ctx context.Context, req *connect.Request[askv1alpha1.GetRequest]) (*connect.Response[askv1alpha1.GetResponse], error) {
	wait := req.Msg.GetWait().AsDuration()
	if d := req.Msg.GetWait(); d != nil && (d.CheckValid() != nil || wait < 0 || wait > MaxWait) {
		return nil, refuse(ReasonSchema, "wait")
	}
	q, err := s.own(ctx, req.Msg.GetQuestionId())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	left := q.expires.Sub(s.now())
	isOpen := q.status == open
	s.mu.Unlock()
	if isOpen && wait > 0 && left > 0 {
		select {
		case s.waiters <- struct{}{}:
			timer := time.NewTimer(min(wait, left))
			select {
			case <-q.ended:
			case <-timer.C:
			case <-ctx.Done():
			}
			timer.Stop()
			<-s.waiters
		default: // too many wait already: answer at once
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire(q, s.now())
	out := &askv1alpha1.GetResponse{}
	switch q.status {
	case answered:
		out.State = &askv1alpha1.GetResponse_Answered{Answered: &askv1alpha1.Answered{
			Choice: q.answers[q.choice], Person: q.person, AnsweredAt: timestamppb.New(q.answeredAt), Reference: q.reference,
		}}
	case expired:
		out.State = &askv1alpha1.GetResponse_Expired{Expired: &askv1alpha1.Expired{}}
	case cancelled:
		out.State = &askv1alpha1.GetResponse_Cancelled{Cancelled: &askv1alpha1.Cancelled{}}
	default:
		out.State = &askv1alpha1.GetResponse_Open{Open: &askv1alpha1.Open{ExpiresAt: timestamppb.New(q.expires)}}
	}
	return connect.NewResponse(out), nil
}

// Cancel closes a question of the caller.
func (s *Service) Cancel(ctx context.Context, req *connect.Request[askv1alpha1.CancelRequest]) (*connect.Response[askv1alpha1.CancelResponse], error) {
	q, err := s.own(ctx, req.Msg.GetQuestionId())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.expire(q, now)
	if q.status == open {
		s.end(q, cancelled, now)
	}
	return connect.NewResponse(&askv1alpha1.CancelResponse{}), nil
}

// own is the question of that id, if it is this caller's; every other case is absent, so that nothing tells them apart.
func (s *Service) own(ctx context.Context, id string) (*question, error) {
	if !idForm.MatchString(id) {
		return nil, refuse(ReasonSchema, "question_id")
	}
	caller, known := s.caller(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.questions[id]
	if q != nil && q.status > open && !s.now().Before(q.forget) {
		delete(s.questions, id)
		q = nil
	}
	if q == nil || !known || q.caller != caller || q.status == posting {
		return nil, refuse(ReasonAbsent, "question_id")
	}
	return q, nil
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails (crypto/rand)
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func response(o opened) *askv1alpha1.AskResponse {
	if o.unknown {
		return &askv1alpha1.AskResponse{Outcome: &askv1alpha1.AskResponse_Unknown{Unknown: &askv1alpha1.Unknown{Locale: o.locale}}}
	}
	return &askv1alpha1.AskResponse{Outcome: &askv1alpha1.AskResponse_Opened{Opened: &askv1alpha1.Opened{
		QuestionId: o.id, ExpiresAt: timestamppb.New(o.expires), Locale: o.locale,
	}}}
}

func valuesOf(fields map[string]*askv1alpha1.Value) map[string]sentence.Value {
	out := make(map[string]sentence.Value, len(fields))
	for name, v := range fields {
		var x sentence.Value
		switch k := v.GetValue().(type) {
		case *askv1alpha1.Value_Number:
			x = sentence.Value{Type: sentence.TypeNumber, Number: k.Number}
		case *askv1alpha1.Value_Time:
			x = sentence.Value{Type: sentence.TypeTime, TimeInvalid: k.Time.CheckValid() != nil, Time: k.Time.AsTime()}
		case *askv1alpha1.Value_Ip:
			x = sentence.Value{Type: sentence.TypeIP, Text: k.Ip}
		case *askv1alpha1.Value_Word:
			x = sentence.Value{Type: sentence.TypeWord, Text: k.Word}
		case *askv1alpha1.Value_StringValue:
			x = sentence.Value{Type: sentence.TypeString, Text: k.StringValue}
		}
		out[name] = x
	}
	return out
}
