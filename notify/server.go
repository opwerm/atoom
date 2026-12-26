package notify

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"atoom.id/common/codec"
	notifyv1alpha1 "atoom.id/notify/gen/atoom/notify/v1alpha1"
	"atoom.id/notify/gen/atoom/notify/v1alpha1/notifyv1alpha1connect"
	"atoom.id/sentence"
)

// The defaults of the options.
const (
	DefaultSendTimeout = 30 * time.Second
	DefaultSends       = 16
)

const maxReference = 256

// Options are the settings of a [Service].
type Options struct {
	Config Config
	Driver Driver
	// Build names the driver and its version; the service adds a digest of the templates.
	Build string
	// Caller names the caller of a call; nil is [sentence.Caller], that of atoom.id/socket. A call whose caller is not known may use
	// nothing.
	Caller func(context.Context) (string, bool)
	// SendTimeout bounds one try, within the caller's deadline; 0 is [DefaultSendTimeout].
	SendTimeout time.Duration
	// Sends is how many sends run at once; 0 is [DefaultSends]. A send over it is refused with quota.
	Sends int
	// Logger gets one line for each call of Send (see the contract); nil is slog.Default().
	Logger *slog.Logger
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

type answer struct {
	unknown   bool
	time      time.Time
	reference string
	refused   uint32
	locale    string
}

// Service serves the notify port over a [Driver].
type Service struct {
	cfg     *config
	driver  Driver
	build   string
	caller  func(context.Context) (string, bool)
	timeout time.Duration
	places  chan struct{}
	log     *slog.Logger
	now     func() time.Time

	hash    *sentence.Hasher
	keys    sentence.Memory[answer]
	also    sentence.Memory[struct{}] // the second destinations already sent to, by key and request
	limits  sentence.Limiter
	timers  *timers
	started time.Time
	notices sync.WaitGroup // the service's own sends
	slots   chan struct{}  // the notices of missing templates on their way

	mu         sync.Mutex
	recipients map[string]map[[32]byte]time.Time // by caller: the hash of a recipient, and until when it counts
}

// New checks the configuration whole and makes the service; it fails when anything of it is wrong. A host that uses expected
// templates or a heartbeat also calls [Service.Run].
func New(o Options) (*Service, error) {
	if o.Driver == nil {
		return nil, errors.New("notify: no driver")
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
	if o.Sends <= 0 {
		o.Sends = DefaultSends
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	s := &Service{
		cfg: cfg, driver: o.Driver, build: o.Build + "+" + cfg.digest, caller: o.Caller, timeout: o.SendTimeout,
		places: make(chan struct{}, o.Sends), log: o.Logger, now: o.Now, hash: sentence.NewHasher(),
		recipients: map[string]map[[32]byte]time.Time{}, slots: make(chan struct{}, maxNotices),
	}
	s.keys.PerCaller, s.also.PerCaller = cfg.KeysPerCaller, cfg.KeysPerCaller
	s.started = s.now()
	s.timers = loadTimers(cfg, s.started, s.log)
	return s, nil
}

// Handler returns the path and the handler of the service: the Connect handler with the codecs that echo nothing.
func (s *Service) Handler(opts ...connect.HandlerOption) (string, http.Handler) {
	return notifyv1alpha1connect.NewNotifyServiceHandler(s, codec.HandlerOptions(opts...)...)
}

// Capabilities says what the caller may use.
func (s *Service) Capabilities(ctx context.Context, _ *connect.Request[notifyv1alpha1.CapabilitiesRequest]) (*connect.Response[notifyv1alpha1.CapabilitiesResponse], error) {
	caller, known := s.caller(ctx)
	out := &notifyv1alpha1.CapabilitiesResponse{TextLimit: uint32(s.cfg.textLimit), Build: s.build} //nolint:gosec // the driver's limit
	may := func(callers []string) bool { return known && slices.Contains(callers, caller) }
	for _, name := range slices.Sorted(maps.Keys(s.cfg.templates)) {
		t := s.cfg.templates[name]
		if !may(t.cfg.Callers) {
			continue
		}
		u := notifyv1alpha1.Urgency_URGENCY_NORMAL
		if t.urgent {
			u = notifyv1alpha1.Urgency_URGENCY_URGENT
		}
		out.Templates = append(out.Templates, &notifyv1alpha1.Template{
			Name: name, Urgency: u, Locales: t.c.Locales(), DefaultLocale: t.c.DefaultLocale(), Counted: t.cfg.Counted,
		})
	}
	for name, d := range s.cfg.Destinations {
		if may(d.Callers) {
			out.Destinations = append(out.Destinations, &notifyv1alpha1.Destination{Name: name, Kind: notifyv1alpha1.Kind_KIND_NAMED})
		}
	}
	for name, c := range s.cfg.Classes {
		if may(c.Callers) {
			var templates []string
			for _, t := range c.Templates {
				if may(s.cfg.templates[t].cfg.Callers) {
					templates = append(templates, t)
				}
			}
			out.Destinations = append(out.Destinations, &notifyv1alpha1.Destination{Name: name, Kind: notifyv1alpha1.Kind_KIND_CLASS, Templates: templates})
		}
	}
	slices.SortFunc(out.Destinations, func(a, b *notifyv1alpha1.Destination) int {
		if a.Name < b.Name {
			return -1
		}
		return 1
	})
	return connect.NewResponse(out), nil
}

// call is one checked request.
type call struct {
	caller, destination string
	t                   *template
	to                  []string
	class               *Class
	recipient           string
	text, locale        string
}

// Send sends one notice.
func (s *Service) Send(ctx context.Context, req *connect.Request[notifyv1alpha1.SendRequest]) (*connect.Response[notifyv1alpha1.SendResponse], error) {
	start := time.Now()
	c := &call{}
	res, outcome, err := s.send(ctx, req.Msg, c)
	// Only configured names are logged: a name the caller sent and that is not configured is its own text.
	attrs := []slog.Attr{slog.String("caller", c.caller)}
	if c.t != nil {
		urgency := UrgencyNormal
		if c.t.urgent {
			urgency = UrgencyUrgent
		}
		attrs = append(attrs, slog.String("template", c.t.name), slog.String("urgency", urgency))
	}
	if c.destination != "" {
		attrs = append(attrs, slog.String("destination", c.destination))
	}
	if c.locale != "" {
		attrs = append(attrs, slog.String("locale", c.locale))
	}
	if n := res.GetAccepted().GetRecipientsRefused(); n > 0 {
		attrs = append(attrs, slog.Uint64("recipients_refused", uint64(n)))
	}
	attrs = append(attrs, slog.String("outcome", outcome), slog.Duration("took", time.Since(start)))
	s.log.LogAttrs(ctx, slog.LevelInfo, "notify", attrs...)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// send does the work of Send and fills c as far as it gets; outcome is the word of the log.
func (s *Service) send(ctx context.Context, m *notifyv1alpha1.SendRequest, c *call) (*notifyv1alpha1.SendResponse, string, error) {
	fail := func(err *connect.Error) (*notifyv1alpha1.SendResponse, string, error) {
		reason := err.Message()
		if c.class != nil && (reason == ReasonContent || reason == ReasonDenied) {
			s.limits.Take(s.now(), s.probeLimit(c.caller))
		}
		return nil, reason, err
	}
	failQuota := func(wait time.Duration) (*notifyv1alpha1.SendResponse, string, error) {
		return nil, ReasonQuota, refuseQuota(wait)
	}

	caller, known := s.caller(ctx)
	c.caller = caller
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
	t := s.cfg.templates[m.GetTemplate()]
	if t == nil || !known || !slices.Contains(t.cfg.Callers, caller) {
		return fail(refuse(ReasonTemplate, "template"))
	}
	c.t = t
	if d, ok := s.cfg.Destinations[m.GetDestination()]; ok && slices.Contains(d.Callers, caller) {
		c.destination, c.to = m.GetDestination(), d.To
		if m.GetRecipient() != "" {
			return fail(refuse(ReasonSchema, "recipient"))
		}
	} else if cl, ok := s.cfg.Classes[m.GetDestination()]; ok && slices.Contains(cl.Callers, caller) {
		c.destination, c.class = m.GetDestination(), &cl
		if full, wait := s.limits.Full(s.now(), s.probeLimit(caller)); full {
			return failQuota(wait)
		}
		if !slices.Contains(cl.Templates, t.name) {
			return fail(refuse(ReasonTemplate, "template"))
		}
		if m.GetRecipient() == "" {
			return fail(refuse(ReasonSchema, "recipient"))
		}
		r, ok := s.driver.Recipient(cl, m.GetRecipient())
		if !ok {
			return fail(refuse(ReasonContent, "recipient"))
		}
		c.recipient, c.to = r, []string{r}
	} else {
		return fail(refuse(ReasonDestination, "destination"))
	}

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
	if !t.cfg.Counted {
		c.locale = t.c.Locale(m.GetLocale())
		text, reason := t.c.Render(c.locale, values, s.cfg.textLimit)
		if reason != "" {
			return fail(refuse(reason, "fields"))
		}
		c.text = text
	}

	// The call is valid: it came, whatever follows.
	s.timers.came(t.name, caller, s.now())
	if t.cfg.Counted {
		return &notifyv1alpha1.SendResponse{Outcome: &notifyv1alpha1.SendResponse_Counted{Counted: &notifyv1alpha1.Counted{}}}, "counted", nil
	}

	parts := []string{c.destination, c.recipient, t.name, m.GetLocale()}
	for _, name := range slices.Sorted(maps.Keys(values)) {
		parts = append(parts, name, values[name])
	}
	digest := s.hash.Sum(parts...)
	lookup, prior, claim, err := s.keys.Begin(ctx, s.now(), caller, m.GetIdempotencyKey(), digest)
	switch {
	case err != nil:
		code := connect.CodeCanceled
		if errors.Is(err, context.DeadlineExceeded) {
			code = connect.CodeDeadlineExceeded
		}
		return nil, "gone", connect.NewError(code, err) // no reason: it says nothing about the message
	case lookup == sentence.Conflict:
		return fail(refuse(ReasonConflict, "idempotency_key"))
	case lookup == sentence.Repeat:
		return response(prior), "repeat", nil
	}
	defer claim.Drop() // after Keep it does nothing: a refusal is not remembered

	select {
	case s.places <- struct{}{}:
		defer func() { <-s.places }()
	default:
		return failQuota(time.Second)
	}
	if wait := s.admit(c); wait > 0 {
		return failQuota(wait)
	}

	// From here on the message may be on its way: whatever happens, it is remembered unless the driver says it was not taken.
	a := answer{unknown: true, locale: c.locale}
	remembered := false
	defer func() {
		if !remembered {
			claim.Keep(a, s.now().Add(time.Duration(s.cfg.KeyMemory)))
		}
	}()
	// A retry after a refusal sends to the named destination again, and not to the second one.
	key := m.GetIdempotencyKey() + " " + hex.EncodeToString(digest[:])
	receipt, err := s.deliver(ctx, t, c.to, c.text, s.alsoOnce(ctx, caller, key, digest))
	var refused *SendError
	switch {
	case errors.As(err, &refused):
		remembered = true // the deferred Drop forgets the key
		if refused.Reason == ReasonQuota {
			return failQuota(refused.Wait)
		}
		return fail(refuse(refused.Reason, ""))
	case err != nil:
		return response(a), "unknown", nil
	}
	ref := receipt.Reference
	if len(ref) > maxReference {
		ref = ref[:maxReference]
	}
	a = answer{time: s.now(), reference: ref, locale: c.locale, refused: uint32(max(0, min(receipt.Refused, maxAddresses)))}
	return response(a), "accepted", nil
}

// second is what a send does about the second destination of its template: whether it sends there, and what to do with the result.
type second struct {
	skip bool
	done func(error)
}

// alsoOnce claims the second destination for this key and request: it is skipped when it was already sent to, and it is remembered
// unless the provider did not take it.
func (s *Service) alsoOnce(ctx context.Context, caller, key string, digest [32]byte) func() second {
	return func() second {
		lookup, _, claim, err := s.also.Begin(ctx, s.now(), caller, key, digest)
		if err != nil || lookup != sentence.Mine {
			return second{skip: true}
		}
		return second{done: func(sendErr error) {
			var refused *SendError
			if errors.As(sendErr, &refused) {
				claim.Drop()
				return
			}
			claim.Keep(struct{}{}, s.now().Add(time.Duration(s.cfg.KeyMemory)))
		}}
	}
}

// deliver makes the try, and that of the second destination of an urgent template beside it, whose result is only logged. once says
// whether the second destination is still to be sent to; nil is always.
func (s *Service) deliver(ctx context.Context, t *template, to []string, text string, once func() second) (Receipt, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	m := Message{To: slices.Clone(to), Text: text, Urgent: t.urgent}
	if t.cfg.Also == "" || slices.Equal(to, s.cfg.Destinations[t.cfg.Also].To) {
		return s.driver.Send(ctx, m)
	}
	var x second
	if once != nil {
		x = once()
	}
	if x.skip {
		return s.driver.Send(ctx, m)
	}
	also := make(chan struct{})
	go func() {
		defer close(also)
		other := Message{To: slices.Clone(s.cfg.Destinations[t.cfg.Also].To), Text: text, Urgent: t.urgent}
		receipt, err := s.driver.Send(ctx, other)
		if x.done != nil {
			x.done(err)
		}
		if err != nil || receipt.Refused > 0 {
			s.log.LogAttrs(ctx, slog.LevelWarn, "notify: the second destination failed", slog.String("template", t.name),
				slog.String("destination", t.cfg.Also), slog.String("outcome", outcomeOf(err)), slog.Int("recipients_refused", receipt.Refused))
		}
	}()
	receipt, err := s.driver.Send(ctx, m)
	<-also
	return receipt, err
}

func outcomeOf(err error) string {
	var refused *SendError
	switch {
	case err == nil:
		return "accepted"
	case errors.As(err, &refused):
		return refused.Reason
	}
	return "unknown"
}

func (s *Service) probeLimit(caller string) sentence.Limit {
	return sentence.Limit{Key: "probe " + caller, Rate: s.cfg.Probe.Refusals}
}

// admit takes the send from the limits, or says how long to wait.
func (s *Service) admit(c *call) time.Duration {
	now := s.now()
	urgency := c.t.cfg.Urgency
	key := c.destination + " " + c.caller + " " + urgency
	rates := s.cfg.Rates
	var limits []sentence.Limit
	var recipient [32]byte
	if c.class == nil {
		rates = s.cfg.Destinations[c.destination].Rates.or(rates)
	} else {
		rates = c.class.Rates.or(rates)
		same := c.recipient
		if m, ok := s.driver.(Mailboxes); ok {
			same = m.Mailbox(same)
		}
		recipient = s.hash.Sum(same)
		limits = append(limits, sentence.Limit{
			Key:  fmt.Sprintf("to %x %s", recipient, key),
			Rate: c.class.Recipient.Or(DefaultRateRecipient),
		})
	}
	limits = append(limits, sentence.Limit{Key: "at " + key, Rate: rates.of(c.t.urgent)})
	if c.class != nil {
		if wait := s.admitRecipient(now, c.caller, recipient); wait > 0 {
			return wait
		}
	}
	if ok, wait := s.limits.Take(now, limits...); !ok {
		return wait
	}
	return 0
}

// admitRecipient holds a caller to its number of different recipients.
func (s *Service) admitRecipient(now time.Time, caller string, recipient [32]byte) time.Duration {
	rate := s.cfg.Probe.Recipients
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := s.recipients[caller]
	if seen == nil {
		seen = map[[32]byte]time.Time{}
		s.recipients[caller] = seen
	}
	var next time.Duration
	for k, until := range seen {
		if !now.Before(until) {
			delete(seen, k)
		} else if d := until.Sub(now); next == 0 || d < next {
			next = d
		}
	}
	if _, ok := seen[recipient]; !ok && len(seen) >= rate.Count {
		return max(next, time.Second)
	}
	seen[recipient] = now.Add(time.Duration(rate.Per))
	return 0
}

func response(a answer) *notifyv1alpha1.SendResponse {
	if a.unknown {
		return &notifyv1alpha1.SendResponse{Outcome: &notifyv1alpha1.SendResponse_Unknown{Unknown: &notifyv1alpha1.Unknown{Locale: a.locale}}}
	}
	return &notifyv1alpha1.SendResponse{Outcome: &notifyv1alpha1.SendResponse_Accepted{Accepted: &notifyv1alpha1.Accepted{
		Time: timestamppb.New(a.time), Reference: a.reference, Locale: a.locale, RecipientsRefused: a.refused,
	}}}
}

func valuesOf(fields map[string]*notifyv1alpha1.Value) map[string]sentence.Value {
	out := make(map[string]sentence.Value, len(fields))
	for name, v := range fields {
		var x sentence.Value
		switch k := v.GetValue().(type) {
		case *notifyv1alpha1.Value_Number:
			x = sentence.Value{Type: sentence.TypeNumber, Number: k.Number}
		case *notifyv1alpha1.Value_Time:
			x = sentence.Value{Type: sentence.TypeTime, TimeInvalid: k.Time.CheckValid() != nil, Time: k.Time.AsTime()}
		case *notifyv1alpha1.Value_Ip:
			x = sentence.Value{Type: sentence.TypeIP, Text: k.Ip}
		case *notifyv1alpha1.Value_Word:
			x = sentence.Value{Type: sentence.TypeWord, Text: k.Word}
		case *notifyv1alpha1.Value_StringValue:
			x = sentence.Value{Type: sentence.TypeString, Text: k.StringValue}
		}
		out[name] = x
	}
	return out
}
