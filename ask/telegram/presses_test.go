package telegram_test

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"atoom.id/ask"
	"atoom.id/ask/telegram"
	"atoom.id/telegram/bot"
)

// gate holds the calls of the fake that are named until it is opened.
type gate struct {
	mu      sync.Mutex
	entered []string
	open    chan struct{}
	once    sync.Once
}

func newGate(t *testing.T, r *rig, held func(method, detail string) bool) *gate {
	t.Helper()
	g := &gate{open: make(chan struct{})}
	r.fake.Hook(func(method, detail string) {
		if !held(method, detail) {
			return
		}
		g.mu.Lock()
		g.entered = append(g.entered, detail)
		g.mu.Unlock()
		<-g.open
	})
	t.Cleanup(g.release) // before the fake is closed, which waits for its requests
	return g
}

func (g *gate) release() { g.once.Do(func() { close(g.open) }) }

func (g *gate) count() int { g.mu.Lock(); defer g.mu.Unlock(); return len(g.entered) }

func (g *gate) await(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for g.count() < n {
		if time.Now().After(deadline) {
			t.Fatalf("%d calls held, want %d", g.count(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func (r *rig) answered(id string, within time.Duration) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	text, err := r.fake.Answered(ctx, id)
	return text, err == nil
}

func TestAPressOfOneQuestionDoesNotDelayAnother(t *testing.T) {
	r := newRig(t, nil)
	first, m1, _ := r.opened()
	second, m2, _ := r.opened()
	g := newGate(t, r, func(method, detail string) bool { return method == "answerCallbackQuery" && detail == "cq1" })
	held := r.fake.Press(100, m1, first+":0")
	g.await(t, 1)
	other := r.fake.Press(100, m2, second+":0")
	later := r.fake.Press(200, m1, first+":1")
	if _, ok := r.answered(other, 5*time.Second); !ok {
		t.Fatal("the press of another question waits")
	}
	// The order inside one question is kept.
	if _, ok := r.answered(later, 200*time.Millisecond); ok {
		t.Error("a press overtook an earlier one of the same question")
	}
	g.release()
	a, ok1 := r.answered(held, 5*time.Second)
	b, ok2 := r.answered(later, 5*time.Second)
	if !ok1 || !ok2 {
		t.Fatal("unanswered")
	}
	want(t, a, "Answer taken.")
	want(t, b, "Too late: this question has ended.")
	want(t, r.state(first), "yes by 100")
}

func TestAPressOnAQuestionStillBeingSentDelaysNoOther(t *testing.T) {
	r := newRig(t, nil)
	other, om, _ := r.opened()
	var mu sync.Mutex
	var data string
	g := newGate(t, r, func(method, detail string) bool {
		if method != "sendMessage" {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		data = detail
		return true
	})
	done := make(chan ask.Result, 1)
	go func() { done <- r.ask() }()
	g.await(t, 1)
	mu.Lock()
	pressed := data
	mu.Unlock()
	// The message as it will be: the next one, with the same words and the buttons of the question being sent.
	id, _, _ := strings.Cut(pressed, ":")
	coming := bot.Message{MessageID: om.MessageID + 1, Date: 1, Chat: om.Chat, Text: om.Text,
		Keyboard: &bot.Keyboard{Rows: bot.Rows([]bot.Button{{Text: "Yes", Data: id + ":0"}, {Text: "No", Data: id + ":1"}})}}
	early := r.fake.Press(100, coming, pressed)
	if got := r.press(100, om, other+":0"); got != ask.Taken {
		t.Error(got)
	}
	g.release()
	if res := <-done; res.Outcome != ask.Opened {
		t.Fatal(res)
	}
	// The press is handled as soon as the driver has the message. When the service does not know of it yet, it keeps the press and says so.
	if text, ok := r.answered(early, 5*time.Second); !ok || text != "Answer taken." && text != "Received." {
		t.Error(text, ok)
	}
	want(t, r.state(id), "yes by 100")
}

func TestPressesAtOnceAreLimited(t *testing.T) {
	r := newRig(t, nil)
	type opened struct {
		m    bot.Message
		data string
	}
	var all []opened
	for range 12 {
		_, m, data := r.opened()
		all = append(all, opened{m, data})
	}
	g := newGate(t, r, func(method, _ string) bool { return method == "answerCallbackQuery" })
	var ids []string
	for _, o := range all {
		ids = append(ids, r.fake.Press(100, o.m, o.data))
	}
	g.await(t, 8)
	time.Sleep(200 * time.Millisecond)
	want(t, g.count(), 8)
	g.release()
	for i, id := range ids {
		if _, ok := r.answered(id, 5*time.Second); !ok {
			t.Error("unanswered " + strconv.Itoa(i))
		}
	}
}

func TestPressesOfOnePersonThatWaitAreLimited(t *testing.T) {
	r := newRig(t, nil)
	_, m, data := r.opened()
	g := newGate(t, r, func(method, detail string) bool { return method == "answerCallbackQuery" && detail == "cq1" })
	ids := []string{r.fake.Press(100, m, data)}
	g.await(t, 1)
	for range 19 {
		ids = append(ids, r.fake.Press(100, m, data))
	}
	// The poll reads them all in one reply; one more question's press says that it has.
	_, m2, data2 := r.opened()
	r.press(100, m2, data2)
	time.Sleep(200 * time.Millisecond)
	g.release()
	answered := 0
	for _, id := range ids {
		if _, ok := r.answered(id, 500*time.Millisecond); ok {
			answered++
		}
	}
	want(t, answered, 3) // the one in hand and 2 that waited
}

// Many people who are not listed press fast, and no answer to any of them comes back. A listed person's press is still taken, the
// updates are still read, and the log has only so many lines about it.
func TestPeopleWhoAreNotListedTakeNoPlaceOfAListedOne(t *testing.T) {
	r := newRig(t, nil)
	id, m, _ := r.opened()
	second, m2, _ := r.opened()
	strangers := map[string]bool{}
	var mu sync.Mutex
	g := newGate(t, r, func(method, detail string) bool {
		mu.Lock()
		defer mu.Unlock()
		return method == "answerCallbackQuery" && strangers[detail]
	})
	mu.Lock()
	for i := range 300 {
		data := id + ":1"
		if i%2 == 1 {
			data = second + ":1"
		}
		if i%3 == 0 {
			data = "no-such-question:0"
		}
		message := m
		if i%2 == 1 {
			message = m2
		}
		strangers[r.fake.Press(int64(1000+i%40), message, data)] = true
	}
	mu.Unlock()
	want(t, r.press(100, m, id+":0"), ask.Taken)
	want(t, r.press(200, m2, second+":0"), ask.Taken)
	want(t, r.state(id), "yes by 100")
	if n := strings.Count(r.p.log.String(), "a press changed nothing"); n > 60 {
		t.Error(n, "lines about presses")
	}
	g.release()
}

func TestAnAnswerThatNeverComesIsGivenUp(t *testing.T) {
	r := newRig(t, nil, func(_ *ask.Config, o *telegram.Options) {
		telegram.Shorten(o, 200*time.Millisecond, time.Second, time.Second, time.Second)
	})
	id, m, _ := r.opened()
	newGate(t, r, func(method, detail string) bool { return method == "answerCallbackQuery" && detail == "cq1" })
	r.fake.Press(100, m, id+":0")
	// The next press of the same question waits behind it.
	next := r.fake.Press(200, m, id+":1")
	if text, ok := r.answered(next, 5*time.Second); !ok || text != "Too late: this question has ended." {
		t.Error(text, ok)
	}
}

func TestAPollThatNeverComesBackIsGivenUp(t *testing.T) {
	r := newRig(t, nil, func(_ *ask.Config, o *telegram.Options) {
		telegram.Shorten(o, time.Second, time.Second, 200*time.Millisecond, time.Second)
	})
	id, m, data := r.opened()
	var mu sync.Mutex
	polls := 0
	g := newGate(t, r, func(method, _ string) bool {
		if method != "getUpdates" {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		polls++
		return polls == 1
	})
	g.await(t, 1)
	want(t, r.press(100, m, data), ask.Taken)
	want(t, r.state(id), "yes by 100")
}

func TestA429DoesNotStopThePollForLong(t *testing.T) {
	r := newRig(t, nil, func(_ *ask.Config, o *telegram.Options) {
		telegram.Shorten(o, time.Second, time.Second, time.Second, 300*time.Millisecond)
	})
	id, m, data := r.opened()
	r.fake.FloodPoll(86400)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(r.p.log.String(), "too many requests") {
		if time.Now().After(deadline) {
			t.Fatal("no 429", r.p.log)
		}
		time.Sleep(5 * time.Millisecond)
	}
	want(t, r.press(100, m, data), ask.Taken)
	want(t, r.state(id), "yes by 100")
	if !strings.Contains(r.p.log.String(), "pause=300ms") {
		t.Error(r.p.log)
	}
}

func TestAQuestionWithOtherButtonsInTheReplyIsNotOpen(t *testing.T) {
	button := func(m *bot.Message) *bot.Button { return &m.Keyboard.Rows[0][0] }
	for name, change := range map[string]func(*bot.Message){
		"other data":  func(m *bot.Message) { button(m).Data += "x" },
		"other label": func(m *bot.Message) { button(m).Text = "Maybe" },
		"a style":     func(m *bot.Message) { button(m).Style = "primary" },
		"a row less":  func(m *bot.Message) { m.Keyboard.Rows = m.Keyboard.Rows[:1] },
		"none":        func(m *bot.Message) { m.Keyboard = nil },
	} {
		r := newRig(t, nil)
		r.fake.RewriteSent(change)
		if res := r.ask(); res.Outcome == ask.Opened {
			t.Error(name, "opened")
		}
		if !strings.Contains(r.p.log.String(), "Telegram returned other buttons") {
			t.Error(name, r.p.log)
		}
	}
}

func TestSpacesAroundALabelInTheReplyAreKept(t *testing.T) {
	r := newRig(t, nil)
	var said bot.Message
	r.fake.RewriteSent(func(m *bot.Message) {
		m.Keyboard.Rows[0][0].Text += " "
		said = *m
	})
	_, _, data := r.opened()
	// A press carries the message as the reply said it was.
	want(t, r.press(100, said, data), ask.Taken)
}

func TestChangedButtonsMakeAPressCountForNothing(t *testing.T) {
	r := newRig(t, nil)
	id, m, data := r.opened()
	with := func(rows ...[]bot.Button) bot.Message {
		out := m
		out.Keyboard = &bot.Keyboard{Rows: rows}
		return out
	}
	yes, no := m.Keyboard.Rows[0][0], m.Keyboard.Rows[1][0]
	bare := m
	bare.Keyboard = nil
	for name, changed := range map[string]bot.Message{
		"labels swapped": with([]bot.Button{{Text: no.Text, Data: yes.Data}}, []bot.Button{{Text: yes.Text, Data: no.Data}}),
		"data swapped":   with([]bot.Button{{Text: yes.Text, Data: no.Data}}, []bot.Button{{Text: no.Text, Data: yes.Data}}),
		"places swapped": with([]bot.Button{no}, []bot.Button{yes}),
		"one row":        with([]bot.Button{yes, no}),
		"one gone":       with([]bot.Button{yes}),
		"all gone":       with(),
		"no keyboard":    bare,
		"a style":        with([]bot.Button{{Text: yes.Text, Data: yes.Data, Style: "danger"}}, []bot.Button{no}),
		"an emoji":       with([]bot.Button{yes}, []bot.Button{{Text: no.Text, Data: no.Data, Emoji: "5368324170671202286"}}),
	} {
		if got := r.press(100, changed, data); got != ask.Unrecognized {
			t.Error(name, got)
		}
	}
	want(t, r.state(id), "open")
	if !strings.Contains(r.p.log.String(), "the buttons were changed") {
		t.Error(r.p.log)
	}
	want(t, r.press(100, m, data), ask.Taken)
}
