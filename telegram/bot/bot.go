// Package bot is a client of the Telegram Bot API (https://core.telegram.org/bots/api), with the four methods the bot drivers of the
// notify and ask ports use and getMe: sendMessage, getUpdates (long polling, callback queries only), answerCallbackQuery and
// editMessageText. There is no webhook.
//
// The token is in the address of every request. So no error of this package holds an address, a description of Telegram or anything
// else of a request or a reply, and it logs nothing. It takes no proxy from the environment, follows no redirect and reads a limited
// reply.
package bot

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"atoom.id/telegram"
)

// DefaultURL is Telegram's Bot API server.
const DefaultURL = "https://api.telegram.org"

const (
	maxReplyBytes = 4 << 20
	maxCABytes    = 1 << 20
	// maxRetryAfter bounds what a reply may ask a caller to wait.
	maxRetryAfter = 24 * time.Hour
	// UpdatesLimit is how many updates one getUpdates takes: few enough that the reply stays within its limit.
	UpdatesLimit = 20
)

var tokenForm = regexp.MustCompile(`\A[1-9][0-9]{0,18}:[A-Za-z0-9_-]{30,128}\z`)

// Kind is what a failed call means for the one who made it.
type Kind int

// The kinds of an [Error].
const (
	// Unknown: the request may have been taken. It is never made again by itself.
	Unknown Kind = iota + 1
	// NotSent: the request never reached the server: it may be made again.
	NotSent
	// Denied: Telegram refused: a wrong token, a bot that was blocked or not started, a chat that is not there.
	Denied
	// Quota: too many requests; RetryAfter says how long to wait.
	Quota
	// Conflict: another program reads this bot's updates, or a webhook is set.
	Conflict
)

// Error is a failed call. It holds no word of the request or the reply.
type Error struct {
	Kind       Kind
	RetryAfter time.Duration // Quota
	Code       int           // the error_code of the reply, or its HTTP status; 0 when there was none
}

// Error names the kind and the code.
func (e *Error) Error() string {
	name := map[Kind]string{Unknown: "sent, and no usable reply", NotSent: "not sent", Denied: "refused", Quota: "too many requests", Conflict: "conflict"}[e.Kind]
	if e.Code != 0 {
		return "bot: " + name + " (" + strconv.Itoa(e.Code) + ")"
	}
	return "bot: " + name
}

// Options are the settings of a [Client].
type Options struct {
	// TokenFile holds the bot's token. It is read at each call, so that a new token needs no restart.
	TokenFile string
	// URL is the Bot API server, [DefaultURL] when empty: https, or http on a loopback address (a local Bot API server).
	URL string
	// CAFile holds the authorities the server's certificate is checked against; "" is those of the system.
	CAFile string
	// Dial opens a connection; nil is a plain dialer. It is for tests.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
}

// Client calls the Bot API.
type Client struct {
	tokenFile string
	base      string
	http      *http.Client
}

// New checks the options, the token file and the CA file.
func New(o Options) (*Client, error) {
	if o.URL == "" {
		o.URL = DefaultURL
	}
	u, err := url.Parse(o.URL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "https" && (u.Scheme != "http" || !loopback(u.Hostname()))) {
		return nil, errors.New("bot: the URL of the Bot API server is https, or http on a loopback address")
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if o.CAFile != "" {
		pem, err := os.ReadFile(o.CAFile)
		if err != nil {
			return nil, errors.New("bot: the CA file cannot be read")
		}
		tc.RootCAs = x509.NewCertPool()
		if len(pem) > maxCABytes || !tc.RootCAs.AppendCertsFromPEM(pem) {
			return nil, errors.New("bot: the CA file holds no certificate")
		}
	}
	dial := o.Dial
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	c := &Client{tokenFile: o.TokenFile, base: strings.TrimRight(o.URL, "/"), http: &http.Client{
		// One connection for one request: a failure then says whether the request can have left.
		Transport:     &http.Transport{Proxy: nil, DialContext: dial, TLSClientConfig: tc, DisableKeepAlives: true, MaxResponseHeaderBytes: 64 << 10},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	if _, err := c.token(); err != nil {
		return nil, err
	}
	return c, nil
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

func (c *Client) token() (string, error) {
	t, err := telegram.ReadSecret(c.tokenFile)
	if err != nil {
		return "", err
	}
	if !tokenForm.MatchString(t) {
		return "", errors.New("bot: the token file does not hold a bot token")
	}
	return t, nil
}

// ID is the user id of the token's bot: the number before the ":" of the token, and no secret. It asks nobody.
func (c *Client) ID() (int64, error) {
	t, err := c.token()
	if err != nil {
		return 0, err
	}
	n, _, _ := strings.Cut(t, ":")
	id, err := strconv.ParseInt(n, 10, 64)
	if err != nil {
		return 0, errors.New("bot: the token file does not hold a bot token")
	}
	return id, nil
}

type envelope struct {
	OK         bool            `json:"ok"`
	Result     json.RawMessage `json:"result"`
	ErrorCode  int             `json:"error_code"`
	Parameters struct {
		RetryAfter int64 `json:"retry_after"`
	} `json:"parameters"`
}

// call makes one request. Its error is an [*Error].
func (c *Client) call(ctx context.Context, method string, params, result any) error {
	token, err := c.token()
	if err != nil {
		return &Error{Kind: NotSent}
	}
	body, err := json.Marshal(params)
	if err != nil {
		return &Error{Kind: NotSent}
	}
	connected := false
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected = true }})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/bot"+token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return &Error{Kind: NotSent}
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		// Nothing of err is kept: it quotes the address, which holds the token.
		if !connected {
			return &Error{Kind: NotSent}
		}
		return &Error{Kind: Unknown}
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxReplyBytes+1))
	var e envelope
	parsed := err == nil && len(b) <= maxReplyBytes && json.Unmarshal(b, &e) == nil
	if parsed && e.OK && res.StatusCode == http.StatusOK {
		if result == nil || json.Unmarshal(e.Result, result) == nil {
			return nil
		}
		return &Error{Kind: Unknown, Code: res.StatusCode}
	}
	code := res.StatusCode
	if parsed && !e.OK && e.ErrorCode != 0 {
		code = e.ErrorCode
	}
	switch code {
	case http.StatusTooManyRequests:
		wait := time.Duration(max(1, min(e.Parameters.RetryAfter, int64(maxRetryAfter/time.Second)))) * time.Second
		return &Error{Kind: Quota, Code: code, RetryAfter: wait}
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return &Error{Kind: Denied, Code: code}
	case http.StatusConflict:
		return &Error{Kind: Conflict, Code: code}
	}
	// A server's own failure, a redirect, a reply that cannot be read: the request may have been taken.
	return &Error{Kind: Unknown, Code: code}
}

// User is a person or a bot.
type User struct {
	ID    int64 `json:"id"`
	IsBot bool  `json:"is_bot"`
}

// Chat is a chat.
type Chat struct {
	ID int64 `json:"id"`
}

// Message is a message. Date 0 is one the bot can no longer read (Bot API, "InaccessibleMessage").
type Message struct {
	MessageID int64  `json:"message_id"`
	Date      int64  `json:"date"`
	Chat      Chat   `json:"chat"`
	Text      string `json:"text"`
	// Keyboard is the inline keyboard under the message, nil when it has none (Bot API, "Message", reply_markup).
	Keyboard *Keyboard `json:"reply_markup,omitempty"`
}

// Keyboard is an inline keyboard.
type Keyboard struct {
	Rows [][]Button `json:"inline_keyboard"`
}

// Rows of one button each, as a [Send] with these buttons makes them.
func Rows(buttons []Button) [][]Button {
	var rows [][]Button
	for _, b := range buttons {
		rows = append(rows, []Button{b})
	}
	return rows
}

// CallbackQuery is one press of a button.
type CallbackQuery struct {
	ID      string   `json:"id"`
	From    User     `json:"from"`
	Message *Message `json:"message"`
	// Data is what the button carried. A bad client can send anything (Bot API, "CallbackQuery").
	Data string `json:"data"`
}

// Update is one update.
type Update struct {
	ID            int64          `json:"update_id"`
	CallbackQuery *CallbackQuery `json:"callback_query"`
}

// Button is one button under a message.
type Button struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
	// Style and Emoji decorate a button (Bot API, "InlineKeyboardButton"): a colour, and a custom emoji before the label. The
	// drivers set neither; they are read so that a button that has one is not taken for the one that was sent.
	Style string `json:"style,omitempty"`
	Emoji string `json:"icon_custom_emoji_id,omitempty"`
}

type linkPreview struct {
	Disabled bool `json:"is_disabled"`
}

// Send is a message to send: plain text, with no link preview.
type Send struct {
	ChatID int64
	Text   string
	Silent bool     // with no sound
	Button []Button // one row for each
}

// SendMessage sends one message and returns it as Telegram keeps it.
func (c *Client) SendMessage(ctx context.Context, s Send) (Message, error) {
	p := struct {
		ChatID  int64       `json:"chat_id"`
		Text    string      `json:"text"`
		Silent  bool        `json:"disable_notification"`
		Preview linkPreview `json:"link_preview_options"`
		Markup  *Keyboard   `json:"reply_markup,omitempty"`
	}{ChatID: s.ChatID, Text: s.Text, Silent: s.Silent, Preview: linkPreview{true}}
	if len(s.Button) > 0 {
		p.Markup = &Keyboard{Rows: Rows(s.Button)}
	}
	var m Message
	if telegram.UTF16Len(s.Text) > telegram.MaxMessage {
		return m, &Error{Kind: Denied}
	}
	if err := c.call(ctx, "sendMessage", p, &m); err != nil {
		return Message{}, err
	}
	if m.MessageID <= 0 {
		return Message{}, &Error{Kind: Unknown}
	}
	return m, nil
}

// EditMessageText replaces the text of a message of the bot and removes its buttons.
func (c *Client) EditMessageText(ctx context.Context, chat, message int64, text string) error {
	return c.call(ctx, "editMessageText", struct {
		ChatID  int64       `json:"chat_id"`
		Message int64       `json:"message_id"`
		Text    string      `json:"text"`
		Preview linkPreview `json:"link_preview_options"`
		Markup  Keyboard    `json:"reply_markup"`
	}{chat, message, text, linkPreview{true}, Keyboard{Rows: [][]Button{}}}, nil)
}

// AnswerCallbackQuery answers a press with a short text that the person who pressed sees.
func (c *Client) AnswerCallbackQuery(ctx context.Context, id, text string) error {
	return c.call(ctx, "answerCallbackQuery", struct {
		ID   string `json:"callback_query_id"`
		Text string `json:"text,omitempty"`
	}{id, text}, nil)
}

// GetUpdates waits up to wait for presses of buttons, from the update offset on; an offset confirms the updates before it. No other
// kind of update is asked for.
func (c *Client) GetUpdates(ctx context.Context, offset int64, wait time.Duration) ([]Update, error) {
	var out []Update
	err := c.call(ctx, "getUpdates", struct {
		Offset  int64    `json:"offset,omitempty"`
		Limit   int      `json:"limit"`
		Timeout int      `json:"timeout"`
		Allowed []string `json:"allowed_updates"`
	}{offset, UpdatesLimit, int(wait / time.Second), []string{"callback_query"}}, &out)
	return out, err
}

// GetMe says which bot the token is of.
func (c *Client) GetMe(ctx context.Context) (User, error) {
	var u User
	err := c.call(ctx, "getMe", struct{}{}, &u)
	return u, err
}
