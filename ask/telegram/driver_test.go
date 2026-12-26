package telegram_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	"atoom.id/ask"
	"atoom.id/ask/conformance"
	askv1alpha1 "atoom.id/ask/gen/atoom/ask/v1alpha1"
	"atoom.id/ask/telegram"
	"atoom.id/sentence"
	"atoom.id/socket"
	"atoom.id/telegram/bot"
	"atoom.id/telegram/bot/bottest"
)

const (
	caller = "uid:1000"
	chat   = "-1000000000001"
)

func setup(who string) conformance.Setup {
	return conformance.Setup{Caller: who, To: []string{chat}, People: []string{"100", "200"}, Outsider: "300"}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}
func (b *syncBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

// program is what atoom-ask-telegram runs: the driver, its poll, the service and its sweep.
type program struct {
	d    *telegram.Driver
	s    *ask.Service
	log  *syncBuffer
	stop func()
}

type change func(*ask.Config, *telegram.Options)

func start(t *testing.T, fake *bottest.Server, who, token string, now func() time.Time, changes ...change) *program {
	t.Helper()
	file, err := bottest.TokenFile(t.TempDir(), token)
	if err != nil {
		t.Fatal(err)
	}
	client, err := bot.New(bot.Options{TokenFile: file, URL: fake.URL, Dial: fake.Dial})
	if err != nil {
		t.Fatal(err)
	}
	p := &program{log: &syncBuffer{}}
	// Without the times and durations, whose digits could be read as an id.
	log := slog.New(slog.NewTextHandler(p.log, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey || a.Key == "took" {
			return slog.Attr{}
		}
		return a
	}}))
	cfg, options := conformance.Config(setup(who)), telegram.Options{Log: log}
	for _, c := range changes {
		c(&cfg, &options)
	}
	p.d, err = telegram.New(client, options)
	if err != nil {
		t.Fatal(err)
	}
	p.s, err = ask.New(ask.Options{Config: cfg, Driver: p.d, Build: "telegram", Logger: log, Now: now,
		Caller: func(ctx context.Context) (string, bool) {
			if c, ok := sentence.Caller(ctx); ok {
				return c, true
			}
			return who, true
		}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = p.d.Run(ctx, p.s.Answer) }()
	go func() { defer wg.Done(); _ = p.s.Run(ctx) }()
	p.stop = sync.OnceFunc(func() { cancel(); wg.Wait() })
	t.Cleanup(p.stop)
	return p
}

// sink is the fake Bot API as the kit's sink.
type sink struct{ fake *bottest.Server }

func ref(m bottest.Message) string {
	return strconv.FormatInt(m.ChatID, 10) + ":" + strconv.FormatInt(m.ID, 10)
}

func (k sink) Posted(context.Context) ([]conformance.Posted, error) {
	var out []conformance.Posted
	for _, m := range k.fake.Messages() {
		p := conformance.Posted{Text: m.Sent, Reference: ref(m)}
		for _, b := range m.First {
			p.ID, _, _ = strings.Cut(b.Data, ":")
			p.Labels = append(p.Labels, b.Text)
		}
		if _, how, ok := strings.Cut(m.Text, "\n\n— "); ok && len(m.Buttons) == 0 {
			p.Ended = strings.ToLower(how)
		}
		out = append(out, p)
	}
	return out, nil
}

// message is the message of a reference as a callback query carries it.
func (k sink) message(reference string) bot.Message {
	c, m, _ := strings.Cut(reference, ":")
	chatID, _ := strconv.ParseInt(c, 10, 64)
	id, _ := strconv.ParseInt(m, 10, 64)
	held, _ := k.fake.Message(chatID, id)
	return held.Carried()
}

func (k sink) press(ctx context.Context, from int64, m bot.Message, data string) (ask.Verdict, error) {
	answer, err := k.fake.Answered(ctx, k.fake.Press(from, m, data))
	if err != nil {
		return 0, err
	}
	switch answer {
	case telegram.AnswerTaken:
		return ask.Taken, nil
	case telegram.AnswerTooLate:
		return ask.TooLate, nil
	case telegram.AnswerNot:
		return ask.NotListed, nil
	case telegram.AnswerNotOpen:
		return ask.Unrecognized, nil
	case telegram.AnswerHeld:
		return ask.Held, nil
	}
	return 0, errors.New("another answer: " + answer)
}

func (k sink) Press(ctx context.Context, p ask.Press) (ask.Verdict, error) {
	// A callback query always has a sender: a press by nobody is one by the user id 0.
	from, _ := strconv.ParseInt(p.Person, 10, 64)
	return k.press(ctx, from, k.message(p.Reference), p.ID+":"+strconv.Itoa(p.Choice))
}

func (k sink) Next(ctx context.Context, b conformance.Behaviour) error {
	if b == conformance.Engine {
		if err := k.fake.AwaitPoll(ctx); err != nil {
			return err
		}
	}
	k.fake.Next(map[conformance.Behaviour]bottest.Behaviour{
		conformance.Silent: bottest.Cut, conformance.Denied: bottest.Denied, conformance.Engine: bottest.Unreachable, conformance.Quota: bottest.Flood,
	}[b])
	return nil
}

func kit(t *testing.T, c conformance.Client, fake *bottest.Server, who string) {
	t.Helper()
	results := conformance.Run(context.Background(), c, conformance.Options{Setup: setup(who), Sink: sink{fake}})
	if len(results) != len(conformance.Cases()) {
		t.Fatalf("%d results", len(results))
	}
	for _, r := range results {
		t.Run(r.Name, func(t *testing.T) {
			if r.Err != nil {
				t.Error(r.Err)
			}
			if r.Skipped != "" {
				t.Errorf("skipped: %s", r.Skipped)
			}
		})
	}
}

func TestKit(t *testing.T) {
	fake := bottest.New()
	defer fake.Close()
	p := start(t, fake, caller, bottest.Token, nil)
	c, stop := conformance.InProcess(p.s.Handler())
	defer stop()
	kit(t, c, fake, caller)
	p.stop()
}

func TestKitSocket(t *testing.T) {
	fake := bottest.New()
	defer fake.Close()
	who := "uid:" + strconv.Itoa(os.Getuid())
	p := start(t, fake, who, bottest.Token, nil)
	dir, err := os.MkdirTemp("", "at")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "s")
	bound, err := socket.Listen(socket.Config{Socket: path})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	route, h := p.s.Handler()
	go func() { done <- bound.Serve(ctx, route, h) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		p.stop()
	}()
	kit(t, conformance.Dial(path), fake, who)
}

type rig struct {
	t    *testing.T
	fake *bottest.Server
	k    sink
	c    conformance.Client
	p    *program
	n    int
}

func newRig(t *testing.T, now func() time.Time, changes ...change) *rig {
	t.Helper()
	fake := bottest.New()
	t.Cleanup(fake.Close)
	r := &rig{t: t, fake: fake, k: sink{fake}}
	r.p = start(t, fake, caller, bottest.Token, now, changes...)
	c, stop := conformance.InProcess(r.p.s.Handler())
	t.Cleanup(stop)
	r.c = c
	return r
}

func (r *rig) ask() ask.Result {
	r.n++
	return ask.Ask(context.Background(), r.c, &askv1alpha1.AskRequest{
		Destination: "kit-approve", Template: "kit-deploy", IdempotencyKey: "k" + strconv.Itoa(r.n), ExpiresIn: durationpb.New(time.Minute),
		Fields: map[string]*askv1alpha1.Value{"digest": {Value: &askv1alpha1.Value_StringValue{StringValue: "0a1b"}}},
	})
}

// opened asks and returns the question's id and its message.
func (r *rig) opened() (string, bot.Message, string) {
	r.t.Helper()
	res := r.ask()
	if res.Outcome != ask.Opened {
		r.t.Fatal(res)
	}
	all := r.fake.Messages()
	return res.QuestionID, r.k.message(ref(all[len(all)-1])), res.QuestionID + ":0"
}

func (r *rig) press(from int64, m bot.Message, data string) ask.Verdict {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	v, err := r.k.press(ctx, from, m, data)
	if err != nil {
		r.t.Fatal(err)
	}
	return v
}

func (r *rig) state(id string) string {
	r.t.Helper()
	res, err := r.c.Get(context.Background(), connectRequest(&askv1alpha1.GetRequest{QuestionId: id}))
	if err != nil {
		return "absent"
	}
	switch {
	case res.Msg.GetAnswered() != nil:
		return res.Msg.GetAnswered().GetChoice() + " by " + res.Msg.GetAnswered().GetPerson()
	case res.Msg.GetExpired() != nil:
		return "expired"
	case res.Msg.GetOpen() != nil:
		return "open"
	}
	return "cancelled"
}

func want[T comparable](t *testing.T, got, wanted T) {
	t.Helper()
	if got != wanted {
		t.Errorf("%v, want %v", got, wanted)
	}
}

func TestOnlyTheRightPressOfTheRightMessageCounts(t *testing.T) {
	r := newRig(t, nil)
	id, m, data := r.opened()
	other, om, _ := r.opened()
	if got := r.fake.Messages()[0].First; len(got) != 2 || got[0].Data != id+":0" || len(got[1].Data) > 64 || strings.Contains(got[0].Data, "0a1b") {
		t.Error("buttons", got)
	}
	// Another person.
	want(t, r.press(300, m, data), ask.NotListed)
	// The data of one question under the message of another, another chat, a message that cannot be read.
	want(t, r.press(100, om, data), ask.Unrecognized)
	wrong := m
	wrong.Chat.ID = 100
	want(t, r.press(100, wrong, data), ask.Unrecognized)
	gone := m
	gone.Date, gone.Text = 0, ""
	want(t, r.press(100, gone, data), ask.Unrecognized)
	// An edited message.
	edited := m
	edited.Text = "Deploy 9999?"
	want(t, r.press(100, edited, data), ask.Unrecognized)
	// Data of no button.
	for _, bad := range []string{"", id, id + ":", id + ":9", id + ":-1", id + ":00", "x:0"} {
		want(t, r.press(100, m, bad), ask.Unrecognized)
	}
	want(t, r.state(id), "open")
	want(t, r.state(other), "open")
	want(t, r.press(100, m, data), ask.Taken)
	want(t, r.state(id), "yes by 100")
	log := r.p.log.String()
	if !strings.Contains(log, "the message was edited") || !strings.Contains(log, "not_listed") {
		t.Error(log)
	}
	for _, secret := range []string{id, "300", "0a1b", "1000000000001", bottest.Token, "Deploy"} {
		if strings.Contains(log, secret) {
			t.Errorf("the log holds %q:\n%s", secret, log)
		}
	}
}

func TestTwoPressesAtOnce(t *testing.T) {
	r := newRig(t, nil)
	id, m, _ := r.opened()
	// Both are queued before the poll reads either, and are answered in one batch.
	first := r.fake.Press(100, m, id+":0")
	second := r.fake.Press(200, m, id+":1")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a, err1 := r.fake.Answered(ctx, first)
	b, err2 := r.fake.Answered(ctx, second)
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	want(t, a, telegram.AnswerTaken)
	want(t, b, telegram.AnswerTooLate)
	want(t, r.state(id), "yes by 100")
}

func TestAPressAfterExpiryAndTheEditedMessage(t *testing.T) {
	var mu sync.Mutex
	offset := time.Duration(0)
	r := newRig(t, func() time.Time { mu.Lock(); defer mu.Unlock(); return time.Now().Add(offset) })
	id, m, data := r.opened()
	mu.Lock()
	offset = 2 * time.Minute
	mu.Unlock()
	want(t, r.press(100, m, data), ask.TooLate)
	want(t, r.state(id), "expired")
	deadline := time.Now().Add(5 * time.Second)
	for r.fake.Messages()[0].Edits == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	after := r.fake.Messages()[0]
	if after.Text != "Deploy 0a1b?\n\n— Expired" || len(after.Buttons) != 0 {
		t.Error(after)
	}
	// A press that shows the edited message is still of this question, and too late.
	edited := m
	edited.Text = after.Text
	want(t, r.press(100, edited, data), ask.TooLate)
}

func TestAPressAfterARestartChangesNothing(t *testing.T) {
	r := newRig(t, nil)
	_, m, data := r.opened()
	r.p.stop()
	r.p = start(t, r.fake, caller, bottest.Token, nil)
	want(t, r.press(100, m, data), ask.Unrecognized)
}

func TestWhatTelegramRefusesAndWhatIsCutOff(t *testing.T) {
	r := newRig(t, nil)
	r.fake.Next(bottest.Flood)
	res := r.ask()
	if res.Reason != ask.ReasonQuota || res.Wait != time.Minute || !res.Retry {
		t.Error(res)
	}
	r.fake.Next(bottest.Cut)
	res = r.ask()
	if res.Outcome != ask.Unknown || res.Err != nil {
		t.Fatal(res)
	}
	// The message is there with its buttons, and no question is open.
	all := r.fake.Messages()
	m := r.k.message(ref(all[0]))
	want(t, r.press(100, m, all[0].Buttons[0].Data), ask.Unrecognized)
}

func TestAWrongTokenAndTwoProgramsWithOneToken(t *testing.T) {
	fake := bottest.New()
	defer fake.Close()
	logged := func(p *program, words string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(p.log.String(), words) {
			if time.Now().After(deadline) {
				t.Fatalf("no %q in:\n%s", words, p.log)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	wrong := start(t, fake, caller, "123456:"+strings.Repeat("x", 36), nil)
	logged(wrong, "the token of this bot is refused")
	wrong.stop()
	fake.Conflict(true)
	p := start(t, fake, caller, bottest.Token, nil)
	logged(p, "two programs have one token")
}

func connectRequest[T any](m *T) *connect.Request[T] { return connect.NewRequest(m) }
