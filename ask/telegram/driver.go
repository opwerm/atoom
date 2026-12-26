// Package telegram is the Telegram bot driver of the ask port (record 0073): a question is one message of a bot with a button for each
// answer, and a press arrives by long polling. There is no webhook, and only presses are asked for.
//
// What a press carries is not trusted. A button holds the random id of the question and the number of the answer, never the request.
// A press counts only when its chat and message are those the question was sent as, and the text and the buttons of the message are
// those that were sent; the service then checks the choice, and the presser's user id against the list of the destination.
//
// The presses of listed people of one question are handled one after another, and those of different questions side by side, at
// most [MaxAtOnce] of them. Those of everybody else have a small queue of their own. What does not fit is dropped, and reading the
// updates never waits for it. The lines a person reads about a question are [Lines], in the locale of the question.
//
// The messages sent are kept in memory, for as long as a question of the port and a little more. After a restart, a press of an older
// message changes nothing. The driver logs why a press it did not hand on changed nothing, never an id or a text.
package telegram

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"atoom.id/ask"
	"atoom.id/sentence"
	core "atoom.id/telegram"
	"atoom.id/telegram/bot"
)

// TextLimit is the longest text of a question, in characters: Telegram takes 4096, a character may count as two of those, and the line
// that says how the question ended is added later.
const TextLimit = 2000

const (
	pollWait = 50 * time.Second
	// pollSlack is how much longer than it asked for a poll waits before it gives up.
	pollSlack = 10 * time.Second
	// answerTimeout bounds the answer to a press.
	answerTimeout = 10 * time.Second
	minBackoff    = time.Second
	maxBackoff    = 30 * time.Second
	// maxPause is the longest the poll pauses, whatever a 429 asks for.
	maxPause    = 3 * time.Minute
	keepExpired = 10 * time.Minute
	maxKept     = 10_000
)

// logRate holds the lines about presses that changed nothing, for each reason: anybody who can press can cause them.
var logRate = sentence.Rate{Count: 20, Per: sentence.Duration(time.Minute)}

// Settings are the bot of the questions. The token is in a file, never in the settings.
type Settings struct {
	TokenFile string `json:"tokenFile"`
	URL       string `json:"url,omitempty"`
	CAFile    string `json:"caFile,omitempty"`
	// NoticesBotID is the user id of the bot the notices of this installation come from, where the operator says it: when it is the
	// bot of the questions, the program warns at start. It is the number before the ":" of that bot's token, and no secret.
	NoticesBotID int64 `json:"noticesBotId,omitempty"`
	// Lines are what a person reads about a question, by locale.
	Lines map[string]Lines `json:"lines,omitempty"`
}

// Client makes the client of the settings.
func (s Settings) Client() (*bot.Client, error) {
	return bot.New(bot.Options{TokenFile: s.TokenFile, URL: s.URL, CAFile: s.CAFile})
}

// sent is one question the bot sent.
type sent struct {
	ready         chan struct{} // closed when the send returned
	chat, message int64         // 0 when it failed
	text          string        // as Telegram keeps it
	buttons       [][]bot.Button
	people        map[int64]bool // who may answer
	locale        string
	ended         string // the text it was edited to, "" while the question is open
	expires       time.Time
}

// Driver shows questions by a bot. It is an [ask.Driver]; [Driver.Run] takes the presses.
type Driver struct {
	client *bot.Client
	log    *slog.Logger
	lines  catalog
	quiet  sentence.Limiter // of the log

	pollWait, pollSlack, answerTimeout, maxPause time.Duration

	mu    sync.Mutex
	byID  map[string]*sent
	byRef map[string]*sent
}

var _ ask.Driver = (*Driver)(nil)

// Options are the settings of a [Driver] beside its bot.
type Options struct {
	// Log takes what the driver logs; nil is slog.Default().
	Log *slog.Logger
	// Lines are what a person reads about a question, by locale; the English ones where there is none.
	Lines map[string]Lines
	// DefaultLocale is that of the port's configuration: its lines are used for a locale that has none, and for a press of a question
	// the driver does not know. "" is "en".
	DefaultLocale string

	tune func(*Driver) // for tests
}

// New makes the driver over a client of the Bot API. It fails on lines that may not be shown.
func New(client *bot.Client, o Options) (*Driver, error) {
	lines, err := newCatalog(o.Lines, o.DefaultLocale)
	if err != nil {
		return nil, err
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	d := &Driver{client: client, log: o.Log, lines: lines, byID: map[string]*sent{}, byRef: map[string]*sent{},
		pollWait: pollWait, pollSlack: pollSlack, answerTimeout: answerTimeout, maxPause: maxPause}
	if o.tune != nil {
		o.tune(d)
	}
	return d, nil
}

// TextLimit implements [ask.Driver].
func (*Driver) TextLimit() int { return TextLimit }

// CheckDestination takes one chat id, and user ids of people.
func (*Driver) CheckDestination(to, people []string) error {
	if len(to) != 1 {
		return errors.New("telegram: a destination is one chat")
	}
	if _, ok := core.ParseChatID(to[0]); !ok {
		return errors.New("telegram: a chat is its numeric id")
	}
	for _, p := range people {
		if _, ok := core.ParseUserID(p); !ok {
			return errors.New("telegram: a person is a numeric user id")
		}
	}
	return nil
}

func reference(chat, message int64) string {
	return strconv.FormatInt(chat, 10) + ":" + strconv.FormatInt(message, 10)
}

// forget drops what is past its time; d.mu is held.
func (d *Driver) forget(now time.Time) {
	for id, s := range d.byID {
		if now.After(s.expires.Add(keepExpired)) {
			delete(d.byID, id)
			delete(d.byRef, reference(s.chat, s.message))
		}
	}
}

// Post sends the question with one button for each label.
func (d *Driver) Post(ctx context.Context, q ask.Question) (string, error) {
	if len(q.To) != 1 {
		return "", ask.Refuse(ask.ReasonDenied, 0)
	}
	chat, ok := core.ParseChatID(q.To[0])
	if !ok {
		return "", ask.Refuse(ask.ReasonDenied, 0)
	}
	buttons := make([]bot.Button, len(q.Labels))
	for i, label := range q.Labels {
		buttons[i] = bot.Button{Text: label, Data: q.ID + ":" + strconv.Itoa(i)}
	}
	s := &sent{ready: make(chan struct{}), expires: q.ExpiresAt, locale: q.Locale, buttons: bot.Rows(buttons), people: map[int64]bool{}}
	for _, p := range q.People {
		if id, ok := core.ParseUserID(p); ok {
			s.people[id] = true
		}
	}
	d.mu.Lock()
	d.forget(time.Now())
	if len(d.byID) >= maxKept {
		d.mu.Unlock()
		return "", ask.Refuse(ask.ReasonEngine, 0)
	}
	// Kept before the send: a press can come before the send returns.
	d.byID[q.ID] = s
	d.mu.Unlock()
	m, err := d.client.SendMessage(ctx, bot.Send{ChatID: chat, Text: q.Text, Button: buttons})
	var kept [][]bot.Button
	if err == nil {
		var ok bool
		if kept, ok = keptAs(m.Keyboard, s.buttons); !ok {
			d.log.LogAttrs(ctx, slog.LevelWarn, "ask: a question was not kept", slog.String("why", "Telegram returned other buttons than were sent"))
		}
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	defer close(s.ready)
	if err != nil {
		delete(d.byID, q.ID)
		var failed *bot.Error
		if errors.As(err, &failed) {
			switch failed.Kind {
			case bot.Denied:
				return "", ask.Refuse(ask.ReasonDenied, 0)
			case bot.Quota:
				return "", ask.Refuse(ask.ReasonQuota, failed.RetryAfter)
			case bot.NotSent:
				return "", ask.Refuse(ask.ReasonEngine, 0)
			}
		}
		return "", ask.ErrUnknown
	}
	if kept == nil {
		// The message may be in the chat, with buttons that are not ours: the question is not open.
		delete(d.byID, q.ID)
		return "", ask.ErrUnknown
	}
	s.chat, s.message, s.text, s.buttons = chat, m.MessageID, m.Text, kept
	ref := reference(chat, m.MessageID)
	d.byRef[ref] = s
	return ref, nil
}

// keptAs gives the buttons Telegram says the message has, when they are those that were sent: each data equal, no decoration, and a
// label that differs at most in the white space around it. A press is compared with what is returned here.
func keptAs(k *bot.Keyboard, sent [][]bot.Button) ([][]bot.Button, bool) {
	if k == nil {
		return nil, false
	}
	same := func(a, b []bot.Button) bool {
		return slices.EqualFunc(a, b, func(got, want bot.Button) bool {
			got.Text, want.Text = strings.TrimSpace(got.Text), strings.TrimSpace(want.Text)
			return got == want
		})
	}
	if !slices.EqualFunc(k.Rows, sent, same) {
		return nil, false
	}
	return k.Rows, true
}

// Finish removes the buttons and says on the message how the question ended.
func (d *Driver) Finish(ctx context.Context, _ []string, ref string, how ask.Ending) error {
	d.mu.Lock()
	s := d.byRef[ref]
	if s == nil {
		d.mu.Unlock()
		return errors.New("telegram: no such message")
	}
	// Set before the edit: a press may show either text from now on.
	lines := d.lines.in(s.locale)
	line := map[ask.Ending]string{ask.EndAnswered: lines.Answered, ask.EndExpired: lines.Expired, ask.EndCancelled: lines.Cancelled}[how]
	s.ended = s.text + "\n\n— " + line
	chat, message, text := s.chat, s.message, s.ended
	d.mu.Unlock()
	return d.client.EditMessageText(ctx, chat, message, text)
}

// Run takes the presses by long polling and hands those of its own messages to answer, which is [ask.Service.Answer], until ctx
// ends. A failure of the poll is logged and tried again, with a growing pause. It returns when the presses in hand are done.
func (d *Driver) Run(ctx context.Context, answer func(ask.Press) ask.Verdict) error {
	var offset int64
	ctx, cancel := context.WithCancel(ctx)
	hand := newPresses(ctx, d.note, func(ctx context.Context, q *bot.CallbackQuery) { d.press(ctx, q, answer) })
	defer func() {
		cancel()
		hand.wg.Wait()
	}()
	backoff := minBackoff
	for ctx.Err() == nil {
		updates, err := d.poll(ctx, offset)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			pause := backoff
			why := "the Bot API cannot be read"
			var failed *bot.Error
			if errors.As(err, &failed) {
				switch failed.Kind {
				case bot.Conflict:
					why = "another program reads the updates of this bot, or a webhook is set: two programs have one token"
				case bot.Denied:
					why = "the token of this bot is refused"
				case bot.Quota:
					why, pause = "too many requests", min(failed.RetryAfter, d.maxPause)
				}
			}
			d.log.LogAttrs(ctx, slog.LevelWarn, "ask: no updates", slog.String("why", why), slog.Duration("pause", pause))
			select {
			case <-ctx.Done():
			case <-time.After(pause):
			}
			backoff = min(2*backoff, maxBackoff)
			continue
		}
		backoff = minBackoff
		for _, u := range updates {
			offset = max(offset, u.ID+1)
			if u.CallbackQuery != nil {
				key, listed, ready := d.keyOf(u.CallbackQuery)
				hand.add(ctx, key, listed, ready, u.CallbackQuery)
			}
		}
	}
	return nil
}

// poll takes the updates, and gives up when the reply does not come a while after the time it was asked to wait.
func (d *Driver) poll(ctx context.Context, offset int64) ([]bot.Update, error) {
	ctx, cancel := context.WithTimeout(ctx, d.pollWait+d.pollSlack)
	defer cancel()
	return d.client.GetUpdates(ctx, offset, d.pollWait)
}

// note logs why a press changed nothing, at most so many lines a minute for each reason.
func (d *Driver) note(ctx context.Context, why string) {
	if ok, _ := d.quiet.Take(time.Now(), sentence.Limit{Key: why, Rate: logRate}); ok {
		d.log.LogAttrs(ctx, slog.LevelWarn, "ask: a press changed nothing", slog.String("why", why))
	}
}

// keyOf names the question a press is of, says whether the presser is on its list, and gives what is closed when that question was
// sent. A press of no known question is of nobody's.
func (d *Driver) keyOf(q *bot.CallbackQuery) (string, bool, <-chan struct{}) {
	id, _, _ := strings.Cut(q.Data, ":")
	d.mu.Lock()
	defer d.mu.Unlock()
	if s := d.byID[id]; s != nil {
		return id, s.people[q.From.ID] && !q.From.IsBot, s.ready
	}
	return "", false, nil
}

// press checks one press against the message that was sent and hands it on.
func (d *Driver) press(ctx context.Context, q *bot.CallbackQuery, answer func(ask.Press) ask.Verdict) {
	p, locale, why := d.check(ctx, q)
	lines := d.lines.in(locale)
	text := lines.NotOpen
	if why == "" {
		switch answer(p) {
		case ask.Taken:
			text = lines.Taken
		case ask.TooLate:
			text = lines.TooLate
		case ask.NotListed:
			text = lines.NotListed
		case ask.Held:
			text = lines.Held
		}
	} else {
		d.note(ctx, why)
	}
	// One try: a press whose answer is lost shows a waiting button for a while, and nothing else.
	ctx, cancel := context.WithTimeout(ctx, d.answerTimeout)
	defer cancel()
	if err := d.client.AnswerCallbackQuery(ctx, q.ID, text); err != nil {
		d.log.LogAttrs(ctx, slog.LevelDebug, "ask: a press was not answered")
	}
}

// sameButtons says that the message of a press has the buttons that were sent, each with its label and data, in their places.
// Telegram states a message's keyboard in the press (Bot API, "Message", reply_markup), so a press with none is not of an open
// question. Only the message of an ended question, whose buttons the driver removed, has none.
func (s *sent) sameButtons(m *bot.Message) bool {
	if m.Keyboard == nil || len(m.Keyboard.Rows) == 0 {
		return s.ended != "" && m.Text == s.ended
	}
	return slices.EqualFunc(m.Keyboard.Rows, s.buttons, slices.Equal[[]bot.Button])
}

func (d *Driver) check(ctx context.Context, q *bot.CallbackQuery) (p ask.Press, locale, why string) {
	id, n, ok := strings.Cut(q.Data, ":")
	choice, err := strconv.Atoi(n)
	if !ok || err != nil || len(n) != 1 || choice < 0 {
		return p, locale, "not the data of a button"
	}
	d.mu.Lock()
	s := d.byID[id]
	d.mu.Unlock()
	if s == nil {
		return p, locale, "no question of this run" // among them: a press after a restart
	}
	select {
	case <-s.ready:
	case <-ctx.Done():
		return p, locale, "stopping"
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	locale = s.locale
	m := q.Message
	switch {
	case s.message == 0:
		return p, locale, "no question of this run"
	case m == nil || m.Date == 0 || m.Chat.ID != s.chat || m.MessageID != s.message:
		return p, locale, "another message"
	case m.Text != s.text && (s.ended == "" || m.Text != s.ended):
		return p, locale, "the message was edited"
	case !s.sameButtons(m):
		return p, locale, "the buttons were changed"
	case q.From.IsBot:
		return p, locale, "a bot"
	}
	return ask.Press{ID: id, Choice: choice, Person: strconv.FormatInt(q.From.ID, 10), Reference: reference(s.chat, s.message)}, locale, ""
}
