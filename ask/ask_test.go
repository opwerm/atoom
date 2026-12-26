package ask_test

import (
	"bytes"
	"context"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	"atoom.id/ask"
	askv1alpha1 "atoom.id/ask/gen/atoom/ask/v1alpha1"
	"atoom.id/common/refusal"
	"atoom.id/sentence"
)

type driver struct {
	mu     sync.Mutex
	posted []ask.Question
	ended  []ask.Ending
	during func(ask.Question) error // called inside Post
}

func (*driver) TextLimit() int                       { return 200 }
func (*driver) CheckDestination(_, _ []string) error { return nil }

func (d *driver) Post(_ context.Context, q ask.Question) (string, error) {
	if d.during != nil {
		if err := d.during(q); err != nil {
			return "", err
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.posted = append(d.posted, q)
	return "m" + strconv.Itoa(len(d.posted)), nil
}

func (d *driver) Finish(_ context.Context, _ []string, _ string, how ask.Ending) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ended = append(d.ended, how)
	return nil
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) add(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.now = c.now.Add(d) }

type callerKey struct{}

func as(caller string) context.Context {
	return context.WithValue(context.Background(), callerKey{}, caller)
}

const me, you, person = "uid:1", "uid:2", "424242"

func config() ask.Config {
	yesNo := []ask.Answer{{Name: "yes", Text: map[string]string{"en": "Yes"}}, {Name: "no", Text: map[string]string{"en": "No"}}}
	tpl := ask.Template{Callers: []string{me, you}, Answers: yesNo, Template: sentence.Template{Text: map[string]string{"en": "Deploy?"}}}
	return ask.Config{
		Templates:     map[string]ask.Template{"deploy": tpl},
		Destinations:  map[string]ask.Destination{"room": {To: []string{"the-room"}, People: []string{person}, Callers: []string{me, you}}},
		OpenPerCaller: 2, OpenTotal: 3,
	}
}

type rig struct {
	s   *ask.Service
	d   *driver
	c   *clock
	log *bytes.Buffer
	mu  sync.Mutex
	n   int
}

func (r *rig) Write(p []byte) (int, error) { r.mu.Lock(); defer r.mu.Unlock(); return r.log.Write(p) }

func start(t *testing.T) *rig {
	t.Helper()
	r := &rig{d: &driver{}, c: &clock{now: time.Unix(1_000_000, 0)}, log: &bytes.Buffer{}}
	var err error
	r.s, err = ask.New(ask.Options{
		Config: config(), Driver: r.d, Now: r.c.Now, Logger: slog.New(slog.NewTextHandler(r, nil)),
		Caller: func(ctx context.Context) (string, bool) { v, ok := ctx.Value(callerKey{}).(string); return v, ok },
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// ask returns the id, or "unknown", or the reason of the refusal.
func (r *rig) ask(caller, key string) string {
	if key == "" {
		r.n++
		key = "auto" + strconv.Itoa(r.n)
	}
	res, err := r.s.Ask(as(caller), connect.NewRequest(&askv1alpha1.AskRequest{Destination: "room", Template: "deploy", IdempotencyKey: key}))
	switch {
	case err != nil:
		return reasonOf(err)
	case res.Msg.GetUnknown() != nil:
		return "unknown"
	}
	return res.Msg.GetOpened().GetQuestionId()
}

// state returns "open", "expired", "cancelled", the choice, or the reason of the refusal.
func (r *rig) state(caller, id string) string {
	res, err := r.s.Get(as(caller), connect.NewRequest(&askv1alpha1.GetRequest{QuestionId: id}))
	switch {
	case err != nil:
		return reasonOf(err)
	case res.Msg.GetAnswered() != nil:
		return res.Msg.GetAnswered().GetChoice()
	case res.Msg.GetExpired() != nil:
		return "expired"
	case res.Msg.GetCancelled() != nil:
		return "cancelled"
	}
	return "open"
}

func (r *rig) press(id string, choice int) ask.Verdict {
	return r.s.Answer(ask.Press{ID: id, Choice: choice, Person: person, Reference: "m1"})
}

func want[T comparable](t *testing.T, got, wanted T) {
	t.Helper()
	if got != wanted {
		t.Errorf("%v, want %v", got, wanted)
	}
}

func TestAConfigurationThatIsRefusedAtStart(t *testing.T) {
	label := func(name, text string) ask.Answer { return ask.Answer{Name: name, Text: map[string]string{"en": text}} }
	a, b := label("a", "A"), label("b", "B")
	lo, hi := int64(0), int64(1000)
	answers := func(c *ask.Config, x ...ask.Answer) {
		t := c.Templates["deploy"]
		t.Answers = x
		c.Templates["deploy"] = t
	}
	for name, change := range map[string]func(*ask.Config){
		"one answer":       func(c *ask.Config) { answers(c, a) },
		"five answers":     func(c *ask.Config) { answers(c, a, b, label("c", "C"), label("d", "D"), label("e", "E")) },
		"equal names":      func(c *ask.Config) { answers(c, a, label("a", "B")) },
		"equal labels":     func(c *ask.Config) { answers(c, a, label("b", "A")) },
		"a long label":     func(c *ask.Config) { answers(c, a, label("b", strings.Repeat("x", 33))) },
		"a space before":   func(c *ask.Config) { answers(c, a, label("b", " B")) },
		"a space after":    func(c *ask.Config) { answers(c, a, label("b", "B ")) },
		"a link label":     func(c *ask.Config) { answers(c, a, label("b", "example.com")) },
		"no default label": func(c *ask.Config) { answers(c, a, ask.Answer{Name: "b"}) },
		"a number label over 999": func(c *ask.Config) {
			t := c.Templates["deploy"]
			t.Fields = map[string]sentence.FieldSpec{"n": {Type: sentence.TypeNumber, Min: &lo, Max: &hi}}
			t.Answers = []ask.Answer{a, {Name: "b", Field: "n"}}
			c.Templates["deploy"] = t
		},
		"nobody may answer": func(c *ask.Config) { c.Destinations["room"] = ask.Destination{To: []string{"x"}} },
		"no destination":    func(c *ask.Config) { c.Destinations = nil },
	} {
		cfg := config()
		change(&cfg)
		if _, err := ask.New(ask.Options{Config: cfg, Driver: &driver{}}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestOneUseAndFailClosed(t *testing.T) {
	r := start(t)
	id := r.ask(me, "")
	want(t, r.state(me, id), "open")
	want(t, r.press(id, 2), ask.Unrecognized)
	want(t, r.press(id, -1), ask.Unrecognized)
	want(t, r.s.Answer(ask.Press{ID: id, Person: person, Reference: "other"}), ask.Unrecognized)
	want(t, r.s.Answer(ask.Press{ID: id, Person: "1", Reference: "m1"}), ask.NotListed)
	want(t, r.state(me, id), "open")
	want(t, r.press(id, 1), ask.Taken)
	want(t, r.press(id, 0), ask.TooLate)
	want(t, r.state(me, id), "no")
	// Another caller, a restart and an unknown id look the same.
	want(t, r.state(you, id), ask.ReasonAbsent)
	want(t, start(t).state(me, id), ask.ReasonAbsent)
	if _, err := r.s.Cancel(as(you), connect.NewRequest(&askv1alpha1.CancelRequest{QuestionId: id})); reasonOf(err) != ask.ReasonAbsent {
		t.Error(err)
	}
}

func TestExpiry(t *testing.T) {
	r := start(t)
	id := r.ask(me, "")
	r.c.add(ask.DefaultExpiry)
	want(t, r.press(id, 0), ask.TooLate)
	want(t, r.state(me, id), "expired")
	r.c.add(5 * time.Minute)
	want(t, r.state(me, id), ask.ReasonAbsent)
	for _, d := range []time.Duration{0, time.Millisecond, ask.MaxExpiry + time.Second} {
		_, err := r.s.Ask(as(me), connect.NewRequest(&askv1alpha1.AskRequest{
			Destination: "room", Template: "deploy", IdempotencyKey: "e", ExpiresIn: durationpb.New(d),
		}))
		want(t, reasonOf(err), ask.ReasonSchema)
	}
}

func TestAKeyOpensOneQuestion(t *testing.T) {
	r := start(t)
	id := r.ask(me, "k")
	want(t, r.ask(me, "k"), id)
	if other := r.ask(you, "k"); other == id {
		t.Error("another caller got it")
	}
	want(t, len(r.d.posted), 2)
	// Unknown: no question is open, and the key does not post again.
	r.d.during = func(ask.Question) error { return ask.ErrUnknown }
	want(t, r.ask(me, "u"), "unknown")
	r.d.during = nil
	want(t, r.ask(me, "u"), "unknown")
	want(t, len(r.d.posted), 2)
	// A refusal is not remembered.
	r.d.during = func(ask.Question) error { return ask.Refuse(ask.ReasonDenied, 0) }
	want(t, r.ask(me, "d"), ask.ReasonDenied)
	r.d.during = nil
	if len(r.ask(me, "d")) != 22 {
		t.Error("remembered")
	}
}

func TestOpenQuestionsAreLimited(t *testing.T) {
	r := start(t)
	a := r.ask(me, "")
	r.ask(me, "")
	want(t, r.ask(me, ""), ask.ReasonBusy)
	r.ask(you, "")
	want(t, r.ask(you, ""), ask.ReasonBusy) // the total
	r.press(a, 0)
	if len(r.ask(you, "")) != 22 {
		t.Error("an answered question still counts")
	}
}

// A driver may hand a press in from inside Post: it is kept, and applied when Post returns.
func TestAPressFromInsidePostDoesNotDeadlock(t *testing.T) {
	r := start(t)
	var got []ask.Verdict
	r.d.during = func(q ask.Question) error {
		got = append(got,
			r.s.Answer(ask.Press{ID: q.ID, Choice: 0, Person: "1", Reference: "m1"}),
			r.s.Answer(ask.Press{ID: q.ID, Choice: 0, Person: person, Reference: "another message"}),
			r.s.Answer(ask.Press{ID: q.ID, Choice: 1, Person: person, Reference: "m1"}),
			r.s.Answer(ask.Press{ID: q.ID, Choice: 0, Person: person, Reference: "m1"}))
		return nil
	}
	id := r.ask(me, "")
	want(t, len(got), 4)
	want(t, got[0], ask.NotListed)
	want(t, got[1], ask.Held)
	want(t, got[2], ask.Held)
	// The first of the right message is the answer.
	want(t, r.state(me, id), "no")
}

func TestAHeldPressOfAQuestionThatWasNotPostedIsDropped(t *testing.T) {
	r := start(t)
	var id string
	r.d.during = func(q ask.Question) error {
		id = q.ID
		r.press(q.ID, 0)
		return ask.ErrUnknown
	}
	want(t, r.ask(me, ""), "unknown")
	want(t, r.press(id, 0), ask.Unrecognized)
}

func TestGetWaitsForTheAnswer(t *testing.T) {
	r := start(t)
	id := r.ask(me, "")
	go func() { time.Sleep(50 * time.Millisecond); r.press(id, 0) }()
	res, err := r.s.Get(as(me), connect.NewRequest(&askv1alpha1.GetRequest{QuestionId: id, Wait: durationpb.New(10 * time.Second)}))
	if err != nil || res.Msg.GetAnswered().GetChoice() != "yes" {
		t.Fatal(res, err)
	}
	_, err = r.s.Get(as(me), connect.NewRequest(&askv1alpha1.GetRequest{QuestionId: id, Wait: durationpb.New(ask.MaxWait + time.Second)}))
	want(t, reasonOf(err), ask.ReasonSchema)
}

func TestTheLogHoldsNoPersonNoIdAndNoText(t *testing.T) {
	r := start(t)
	id := r.ask(me, "my-own-key")
	r.s.Answer(ask.Press{ID: id, Person: "31337", Reference: "m1"})
	r.press(id, 0)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.s.Run(ctx); err != nil { // waits for the buttons
		t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, secret := range []string{id, person, "31337", "Deploy?", "the-room", "my-own-key"} {
		if strings.Contains(r.log.String(), secret) {
			t.Errorf("the log holds %q:\n%s", secret, r.log)
		}
	}
	want(t, len(r.d.ended), 1)
}

func reasonOf(err error) string {
	reason, _ := refusal.Reason(err)
	return reason
}
