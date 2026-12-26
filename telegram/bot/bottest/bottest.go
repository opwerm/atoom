// Package bottest is a fake of the parts of the Telegram Bot API that atoom.id/telegram/bot calls, for tests. It serves on a loopback
// address, keeps what it was sent, takes presses from the test and can be told to misbehave. It talks to nobody.
package bottest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"atoom.id/telegram/bot"
)

// Token is the token the fake takes; it is no token of anything.
var Token = "123456:" + strings.Repeat("fake", 9)

// BotID is the id of the fake bot.
const BotID = 123456

// Behaviour is what the fake does with the next sendMessage.
type Behaviour string

// The behaviours.
const (
	Accept Behaviour = ""
	// Cut takes the message and closes the connection with no reply.
	Cut Behaviour = "cut"
	// Denied answers 403.
	Denied Behaviour = "denied"
	// Flood answers 429 with retry_after 60.
	Flood Behaviour = "flood"
	// Broken answers 502.
	Broken Behaviour = "broken"
	// Unreachable fails the next connection: nothing is sent. The client must use [Server.Dial].
	Unreachable Behaviour = "unreachable"
)

// Message is a message the fake holds.
type Message struct {
	ChatID, ID int64
	Text       string // as it is now
	Sent       string // as it was sent
	Silent     bool
	NoPreview  bool
	Buttons    []bot.Button // nil after they were removed
	First      []bot.Button // as they were sent
	Edits      int
}

// Carried is the message as a reply or a callback query carries it, with its keyboard as it is now.
func (m Message) Carried() bot.Message {
	out := bot.Message{MessageID: m.ID, Date: 1, Chat: bot.Chat{ID: m.ChatID}, Text: m.Text}
	if len(m.Buttons) > 0 {
		out.Keyboard = &bot.Keyboard{Rows: bot.Rows(m.Buttons)}
	}
	return out
}

// pollHold is the longest a getUpdates is held, whatever was asked for, so that a test never waits long.
const pollHold = 500 * time.Millisecond

// Server is the fake.
type Server struct {
	URL string

	srv *httptest.Server

	mu          sync.Mutex
	cond        *sync.Cond
	messages    []Message
	updates     []bot.Update
	next        int64
	answers     map[string]string
	behaviour   Behaviour
	unreachable bool
	polling     bool
	polls       int // getUpdates that began
	conflict    bool
	floodPolls  int // seconds the next getUpdates is told to wait; 0 is none
	closed      bool
	hook        func(method, detail string)
	rewrite     func(*bot.Message)
	// Allowed are the update types of the last getUpdates.
	allowed []string
}

// New starts a fake; stop it with [Server.Close].
func New() *Server {
	s := &Server{answers: map[string]string{}}
	s.cond = sync.NewCond(&s.mu)
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.srv.URL
	return s
}

// Close stops the fake.
func (s *Server) Close() {
	s.mu.Lock()
	s.closed = true
	s.cond.Broadcast()
	s.mu.Unlock()
	s.srv.CloseClientConnections()
	s.srv.Close()
}

// TokenFile writes a token into a file in dir and returns its path.
func TokenFile(dir, token string) (string, error) {
	path := filepath.Join(dir, "token")
	return path, os.WriteFile(path, []byte(token+"\n"), 0o600)
}

// Dial is the dialer of a client of this fake; it fails once after [Unreachable].
func (s *Server) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	s.mu.Lock()
	fail := s.unreachable
	s.unreachable = false
	s.mu.Unlock()
	if fail {
		return nil, errors.New("bottest: unreachable")
	}
	return (&net.Dialer{}).DialContext(ctx, network, address)
}

// Next sets what the next sendMessage does.
func (s *Server) Next(b Behaviour) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b == Unreachable {
		s.unreachable = true
		return
	}
	s.behaviour = b
}

// FloodPoll makes the next getUpdates answer 429 with retry_after seconds.
func (s *Server) FloodPoll(seconds int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.floodPolls = seconds
	s.cond.Broadcast()
}

// Conflict makes every getUpdates answer 409 while on is set, as when another program reads the bot.
func (s *Server) Conflict(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conflict = on
	s.cond.Broadcast()
}

// Messages are the messages sent so far.
func (s *Server) Messages() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.messages)
}

// Message finds a message.
func (s *Server) Message(chat, id int64) (Message, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.messages {
		if m.ChatID == chat && m.ID == id {
			return m, true
		}
	}
	return Message{}, false
}

// Allowed are the update types of the last getUpdates.
func (s *Server) Allowed() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.allowed)
}

// RewriteSent has f change what the reply to a sendMessage says of the message, as a server that keeps it otherwise would; nil
// ends that. What the fake holds is not changed.
func (s *Server) RewriteSent(f func(*bot.Message)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rewrite = f
}

// Hook has f called as a sendMessage, an answerCallbackQuery or a getUpdates arrives, before the fake acts on it, and outside its
// lock: f may block. The detail of a sendMessage is the data of its first button, that of an answerCallbackQuery the id of the
// callback query, and that of a getUpdates is empty.
func (s *Server) Hook(f func(method, detail string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hook = f
}

func (s *Server) arrived(method string, p params) {
	s.mu.Lock()
	f := s.hook
	s.mu.Unlock()
	if f == nil {
		return
	}
	switch method {
	case "sendMessage":
		data := ""
		if b := p.buttons(); len(b) > 0 {
			data = b[0].Data
		}
		f(method, data)
	case "answerCallbackQuery":
		f(method, p.CallbackID)
	case "getUpdates":
		f(method, "")
	}
}

// AwaitPoll returns when a getUpdates has just begun: its client dials no new one for a while. A test with a poller calls it before
// [Unreachable], so that the poller does not take the failure that is meant for a send.
func (s *Server) AwaitPoll(ctx context.Context) error {
	s.mu.Lock()
	before := s.polls
	s.mu.Unlock()
	for {
		s.mu.Lock()
		begun := s.polls > before
		s.mu.Unlock()
		if begun {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

// Press queues a press and returns the id of its callback query.
func (s *Server) Press(from int64, message bot.Message, data string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	id := "cq" + strconv.FormatInt(s.next, 10)
	m := message
	s.updates = append(s.updates, bot.Update{ID: s.next, CallbackQuery: &bot.CallbackQuery{ID: id, From: bot.User{ID: from}, Message: &m, Data: data}})
	s.cond.Broadcast()
	return id
}

// Answered waits for the answer to a callback query.
func (s *Server) Answered(ctx context.Context, id string) (string, error) {
	for {
		s.mu.Lock()
		text, ok := s.answers[id]
		s.mu.Unlock()
		if ok {
			return text, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(2 * time.Millisecond):
		}
	}
}

func reply(w http.ResponseWriter, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
}

func fail(w http.ResponseWriter, code int, parameters any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	body := map[string]any{"ok": false, "error_code": code, "description": "Bad Request: chat -1000000000001 of person 424242"}
	if parameters != nil {
		body["parameters"] = parameters
	}
	_ = json.NewEncoder(w).Encode(body)
}

type params struct {
	ChatID    int64  `json:"chat_id"`
	MessageID int64  `json:"message_id"`
	Text      string `json:"text"`
	ParseMode string `json:"parse_mode"`
	Silent    bool   `json:"disable_notification"`
	Preview   struct {
		Disabled bool `json:"is_disabled"`
	} `json:"link_preview_options"`
	Markup *struct {
		Rows [][]bot.Button `json:"inline_keyboard"`
	} `json:"reply_markup"`
	CallbackID string   `json:"callback_query_id"`
	Offset     int64    `json:"offset"`
	Timeout    int      `json:"timeout"`
	Allowed    []string `json:"allowed_updates"`
}

func (p params) buttons() []bot.Button {
	var out []bot.Button
	if p.Markup != nil {
		for _, row := range p.Markup.Rows {
			out = append(out, row...)
		}
	}
	return out
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	token, method, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/bot"), "/")
	if !ok || token != Token {
		fail(w, http.StatusUnauthorized, nil)
		return
	}
	var p params
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || json.Unmarshal(b, &p) != nil || p.ParseMode != "" {
		fail(w, http.StatusBadRequest, nil)
		return
	}
	s.arrived(method, p)
	switch method {
	case "getMe":
		reply(w, bot.User{ID: BotID, IsBot: true})
	case "sendMessage":
		s.send(w, p)
	case "editMessageText":
		s.mu.Lock()
		defer s.mu.Unlock()
		for i := range s.messages {
			if m := &s.messages[i]; m.ChatID == p.ChatID && m.ID == p.MessageID {
				m.Text, m.Buttons, m.Edits = p.Text, p.buttons(), m.Edits+1
				reply(w, true)
				return
			}
		}
		fail(w, http.StatusBadRequest, nil)
	case "answerCallbackQuery":
		s.mu.Lock()
		defer s.mu.Unlock()
		s.answers[p.CallbackID] = p.Text
		reply(w, true)
	case "getUpdates":
		s.getUpdates(w, r, p)
	default:
		fail(w, http.StatusNotFound, nil)
	}
}

func (s *Server) send(w http.ResponseWriter, p params) {
	s.mu.Lock()
	defer s.mu.Unlock()
	behaviour := s.behaviour
	s.behaviour = Accept
	switch behaviour {
	case Denied:
		fail(w, http.StatusForbidden, nil)
		return
	case Flood:
		fail(w, http.StatusTooManyRequests, map[string]any{"retry_after": 60})
		return
	case Broken:
		fail(w, http.StatusBadGateway, nil)
		return
	}
	// Telegram trims the ends of a text.
	m := Message{ChatID: p.ChatID, ID: int64(len(s.messages) + 1), Text: strings.TrimSpace(p.Text), Silent: p.Silent, NoPreview: p.Preview.Disabled, Buttons: p.buttons()}
	m.Sent, m.First = m.Text, m.Buttons
	s.messages = append(s.messages, m)
	if behaviour == Cut {
		panic(http.ErrAbortHandler)
	}
	carried := m.Carried()
	if s.rewrite != nil {
		s.rewrite(&carried)
	}
	reply(w, carried)
}

func (s *Server) getUpdates(w http.ResponseWriter, r *http.Request, p params) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allowed = p.Allowed
	if s.floodPolls > 0 {
		seconds := s.floodPolls
		s.floodPolls = 0
		fail(w, http.StatusTooManyRequests, map[string]any{"retry_after": seconds})
		return
	}
	if s.conflict || s.polling {
		fail(w, http.StatusConflict, nil)
		return
	}
	s.polling = true
	s.polls++
	defer func() { s.polling = false }()
	expired := false
	timer := time.AfterFunc(min(time.Duration(p.Timeout)*time.Second, pollHold), func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		expired = true
		s.cond.Broadcast()
	})
	defer timer.Stop()
	for {
		out := []bot.Update{}
		for _, u := range s.updates {
			if u.ID >= p.Offset {
				out = append(out, u)
			}
		}
		if len(out) > 0 || expired || s.closed || s.conflict || r.Context().Err() != nil {
			reply(w, out)
			return
		}
		s.cond.Wait()
	}
}
