// Package openai is the client for servers with the shape of the OpenAI chat completions, such as the llama.cpp server and vLLM,
// for the drivers of AI tasks (records 0069 and 0071). It is a library: the driver of a task holds the instructions and the port.
// One question is one POST of /v1/chat/completions: no retry, no fallback, no redirect followed, and no proxy taken from the
// environment.
package openai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"atoom.id/common/secretfile"
	"atoom.id/model"
	"atoom.id/model/picture"
)

// rules is the version of what the driver itself does to a request and to an answer. A change that can change an answer changes it,
// and with it the build.
const rules = "1"

// The most that is read: of an error, of a token file, and of an answer besides six times answer_bytes (a JSON escape is six bytes,
// and a server sends the model's thinking beside the answer).
const (
	maxErrorBytes   = 64 << 10
	maxTokenBytes   = 8 << 10
	responseRoom    = 8 << 20
	maxRetryAfter   = 24 * time.Hour
	maxTokenCounted = 1 << 40
)

// Client asks one model on one server.
type Client struct {
	o        Options
	endpoint endpoint
	client   *http.Client
	build    string
}

// New makes a client from its settings. It opens no connection: the server is first reached by the first question.
func New(o Options) (*Client, error) {
	o, err := o.withDefaults()
	if err != nil {
		return nil, err
	}
	e, err := o.endpoint()
	if err != nil {
		return nil, err
	}
	d := &Client{o: o, endpoint: e, client: client(e)}
	// The gate is the driver's; limits it would refuse are refused here too.
	if _, err := model.NewGate(d.GateConfig()); err != nil {
		return nil, err
	}
	if o.TokenFile != "" {
		if _, err := readToken(o.TokenFile); err != nil {
			return nil, err
		}
	}
	// Everything that can change an answer and is not in the request.
	made, err := json.Marshal([]any{
		rules, o.EngineName, o.EngineVersion, o.Model, o.ModelVersion, o.Thinking, o.Temperature, o.TextOnly,
		o.Limits.SendPixelsSide, o.ServerShrinking,
	})
	if err != nil {
		return nil, fmt.Errorf("openai: the build: %w", err)
	}
	sum := sha256.Sum256(made)
	d.build = "openai-" + rules + "-" + hex.EncodeToString(sum[:8])
	return d, nil
}

// client is an HTTP client that sends one request once: a new connection for each call and HTTP/1.1, so that the transport never
// sends a request again; no proxy, no redirect, no compression.
func client(e endpoint) *http.Client {
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	if e.loopback {
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
				return errors.New("openai: the address does not resolve to loopback")
			}
			return nil
		}
	}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	dial := dialFunc(dialer.DialContext)
	if e.socket != "" {
		dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", e.socket)
		}
	}
	// No connection is read before the request is written to it ([listenAfter]).
	t := &http.Transport{
		Proxy: nil, DisableKeepAlives: true, DisableCompression: true, Protocols: &protocols,
		DialContext: held(dial), DialTLSContext: heldTLS(dial, &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: e.roots}),
		MaxResponseHeaderBytes: 64 << 10,
	}
	return &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (d *Client) engine(instructions string) model.Engine {
	name := d.o.Model
	if d.o.ModelVersion != "" {
		name += "@" + d.o.ModelVersion
	}
	return model.Engine{
		Name: d.o.EngineName, Version: d.o.EngineVersion, Model: name, Service: d.o.Service, Instructions: instructions, Generated: true,
	}
}

// Info is what a driver shows of its model in its Capabilities.
type Info struct {
	PictureTypes []string // empty: the model takes text only
	Engine       model.Engine
	Limits       model.Limits
	// Build changes with everything of the client that can change an answer and is not in the question. A driver puts its own
	// rules and the version of its instructions beside it.
	Build           string
	Data            model.DataFlow
	Price           *model.Price // nil: not known
	ServerShrinking string
}

// Info says which model the client asks, what it takes and where the input goes. It asks the server nothing.
func (d *Client) Info() Info {
	i := Info{
		Engine: d.engine(""), Limits: *d.o.Limits, Build: d.build, ServerShrinking: d.o.ServerShrinking,
		Data: model.DataFlow{Reach: d.o.Reach, Destination: d.endpoint.destination, Regions: slices.Clone(d.o.Regions)},
	}
	if !d.o.TextOnly {
		i.PictureTypes = picture.Types()
	}
	if d.o.Price != nil {
		price := *d.o.Price
		i.Price = &price
	}
	return i
}

// GateConfig is what the gate of a driver that uses this client takes.
func (d *Client) GateConfig() model.GateConfig {
	return model.GateConfig{Limits: *d.o.Limits, Pictures: !d.o.TextOnly, Reach: d.o.Reach, Regions: slices.Clone(d.o.Regions)}
}

func readToken(path string) (string, error) {
	// The file may hold space around the token: its bound is wider than the token's.
	b, err := secretfile.Read(path, 8*maxTokenBytes)
	if err != nil && !errors.Is(err, secretfile.ErrEmpty) {
		return "", fmt.Errorf("openai: the token file: %w", err)
	}
	return checkToken(string(b))
}

// checkToken takes the space around a token and refuses what is none. Its error holds nothing of the token.
func checkToken(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > maxTokenBytes || strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r >= 0x7f }) {
		return "", errors.New("openai: the token is empty, too long or not one word of ASCII")
	}
	return s, nil
}

func (d *Client) token(ctx context.Context) (string, error) {
	switch {
	case d.o.TokenFile != "":
		return readToken(d.o.TokenFile)
	case d.o.Token != nil:
		s, err := d.o.Token(ctx)
		if err != nil {
			return "", err
		}
		return checkToken(s)
	}
	return "", nil
}

// noToken is the reason when there is no token to send. A token file that cannot be read, or holds no token, is a credential that
// a person has to repair: waiting does not. A token source in code may be a service that is away for a while.
func (d *Client) noToken() string {
	if d.o.TokenFile != "" {
		return model.ReasonDenied
	}
	return model.ReasonEngine
}

// broken is the reason of a request that did not end in an answer: a server that was not reached is away (engine), and one that had
// the request failed on it with nothing to say why (killed).
func broken(sent bool) string {
	if sent {
		return model.ReasonKilled
	}
	return model.ReasonEngine
}

// outcome is what came of one request.
type outcome struct {
	sent       bool // it left the driver for the server
	status     int
	cause      string // for the log: where it failed
	reason     string // "" is an answer
	text       string
	cut        bool
	end        string // for the log: how a cut answer ends, see [cutEnd]
	looped     bool
	usage      *model.Usage
	retryAfter time.Duration
}

// count is a count for the log: 0 when it is not known.
func count(n *uint64) uint64 {
	if n == nil {
		return 0
	}
	return *n
}

// Ask asks the model one question that passed a gate: one request, no retry. It returns the answer, or a refusal made with
// [model.Refuse], so it is what [model.Do] asks.
func (d *Client) Ask(ctx context.Context, q *model.Question) (*model.Result, error) {
	body, err := json.Marshal(d.request(q))
	if err != nil {
		return nil, model.Refuse(model.ReasonKilled, nil)
	}
	token, err := d.token(ctx)
	if err != nil {
		d.o.Logger.LogAttrs(ctx, slog.LevelError, "model: the token cannot be read")
		return nil, model.Refuse(d.noToken(), nil)
	}
	start := time.Now()
	o := d.post(ctx, body, token, q)
	// The wall time is over: whatever the server did meanwhile. A request that never left waited for the server, not for the input.
	if o.sent && o.reason != "" && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		o.reason, o.usage = model.ReasonSlow, nil
	}
	if o.usage == nil {
		o.usage = &model.Usage{}
	}
	model.SetCost(o.usage, d.o.Price)
	d.log(ctx, q, o, len(body), time.Since(start))

	engine := d.engine(q.Task.Version)
	if o.reason != "" {
		var attempt *model.Attempt
		if o.sent {
			attempt = &model.Attempt{Engine: engine, Build: d.build, Usage: *o.usage, RetryAfter: o.retryAfter}
			if o.status != http.StatusOK {
				attempt.Status = o.status
			}
		}
		return nil, model.Refuse(o.reason, attempt)
	}
	return &model.Result{Text: o.text, Cut: o.cut, Looped: o.looped, Engine: engine, Build: d.build, Usage: *o.usage, Shrunk: q.Shrunk}, nil
}

func (d *Client) log(ctx context.Context, q *model.Question, o outcome, sent int, took time.Duration) {
	pictures := 0
	for _, p := range q.Parts {
		if p.Picture != nil {
			pictures++
		}
	}
	reason := o.reason
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		reason = "cancelled"
	case reason == "":
		reason = "ok"
	}
	d.o.Logger.LogAttrs(ctx, slog.LevelInfo, "model: a call",
		slog.String("outcome", reason), slog.Bool("cut", o.cut), slog.String("cut_end", o.end),
		slog.Bool("looped", o.looped), slog.Bool("sent", o.sent), slog.Int("status", o.status),
		slog.String("failed_at", o.cause), slog.Int("pictures", pictures), slog.Int("request_bytes", sent),
		slog.Uint64("input_tokens", count(o.usage.InputTokens)), slog.Uint64("output_tokens", count(o.usage.OutputTokens)),
		slog.Int64("ms", took.Milliseconds()))
}

// The request of the shape.
type (
	chatRequest struct {
		Model          string          `json:"model"`
		Messages       []chatMessage   `json:"messages"`
		MaxTokens      uint32          `json:"max_tokens"`
		Temperature    float64         `json:"temperature"`
		ResponseFormat *responseFormat `json:"response_format,omitempty"`
		TemplateKwargs map[string]any  `json:"chat_template_kwargs,omitempty"`
		Stream         bool            `json:"stream,omitempty"`
		StreamOptions  *streamOptions  `json:"stream_options,omitempty"`
	}
	chatMessage struct {
		Role    string `json:"role"`
		Content any    `json:"content"` // a string, or []chatPart
	}
	chatPart struct {
		Type     string    `json:"type"`
		Text     string    `json:"text,omitempty"`
		ImageURL *imageURL `json:"image_url,omitempty"`
	}
	imageURL struct {
		URL string `json:"url"`
	}
	responseFormat struct {
		Type       string     `json:"type"`
		JSONSchema jsonSchema `json:"json_schema"`
	}
	jsonSchema struct {
		Name   string          `json:"name"`
		Strict bool            `json:"strict"`
		Schema json.RawMessage `json:"schema"`
	}
)

// request puts the instructions in the system message and the material, in order, in the one user message.
func (d *Client) request(q *model.Question) *chatRequest {
	r := &chatRequest{Model: d.o.Model, MaxTokens: q.Task.MaxOutputTokens, Temperature: d.o.Temperature}
	if text := q.Task.Instructions; text != "" {
		r.Messages = append(r.Messages, chatMessage{Role: "system", Content: text})
	}
	parts := make([]chatPart, 0, len(q.Parts))
	for _, p := range q.Parts {
		if p.Picture == nil {
			parts = append(parts, chatPart{Type: "text", Text: p.Text})
			continue
		}
		url := "data:" + p.Picture.MediaType + ";base64," + base64.StdEncoding.EncodeToString(p.Picture.Data)
		parts = append(parts, chatPart{Type: "image_url", ImageURL: &imageURL{URL: url}})
	}
	r.Messages = append(r.Messages, chatMessage{Role: "user", Content: parts})
	if q.Schema != nil {
		r.ResponseFormat = &responseFormat{Type: "json_schema", JSONSchema: jsonSchema{Name: "answer", Strict: true, Schema: q.Schema.JSON()}}
	}
	if d.o.Thinking != ThinkingServer {
		r.TemplateKwargs = map[string]any{"enable_thinking": d.o.Thinking == ThinkingOn}
	}
	if endLoops(q) {
		r.Stream, r.StreamOptions = true, &streamOptions{IncludeUsage: true}
	}
	return r
}

// jsonPost is one request of JSON, to be sent once. wrote says, after it was sent or failed, that it left for the server.
func (d *Client) jsonPost(ctx context.Context, body []byte, token string) (*http.Request, *atomic.Bool, error) {
	wrote := new(atomic.Bool)
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteHeaders: func() { wrote.Store(true) }})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.endpoint.url, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.GetBody = nil // never sent again
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req, wrote, nil
}

const eventStream = "text/event-stream"

// endLoops says whether the question is one whose loops are ended: a cut answer with a schema is none, so there is nothing to keep.
func endLoops(q *model.Question) bool { return q.Task.EndLoops && q.Schema == nil }

// answerRoom is the most bytes of an answer that are read.
func (d *Client) answerRoom() int64 {
	return int64(6*d.o.Limits.AnswerBytes) + responseRoom //nolint:gosec // answer_bytes is at most 3 MiB
}

// post sends the request once and sorts what came back.
func (d *Client) post(ctx context.Context, body []byte, token string, q *model.Question) outcome {
	req, wrote, err := d.jsonPost(ctx, body, token)
	if err != nil {
		return outcome{reason: model.ReasonKilled, cause: "request"}
	}
	if endLoops(q) {
		req.Header.Set("Accept", eventStream+", application/json")
	}
	res, err := d.client.Do(req)
	if err != nil {
		return outcome{sent: wrote.Load(), reason: broken(wrote.Load()), cause: "connection"}
	}
	defer func() { _ = res.Body.Close() }()
	o := outcome{sent: true, status: res.StatusCode, reason: model.ReasonKilled, cause: "status"}
	if res.StatusCode != http.StatusOK {
		d.status(&o, res)
		return o
	}
	// A server that does not know the field answers in one piece.
	if kind, _, err := mime.ParseMediaType(res.Header.Get("Content-Type")); err == nil && kind == eventStream && endLoops(q) {
		d.stream(&o, res.Body, q)
		return o
	}
	limit := d.answerRoom()
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	switch {
	case err != nil:
		o.cause = "read"
		return o
	case int64(len(raw)) > limit:
		o.cause = "size"
		return o
	}
	d.answer(&o, raw, q)
	return o
}

// status sorts an answer that is not 200. When the server refused before a model ran, the tokens are zero.
func (d *Client) status(o *outcome, res *http.Response) {
	raw, _ := io.ReadAll(io.LimitReader(res.Body, maxErrorBytes))
	var e struct {
		Error struct {
			Type  string `json:"type"`
			Code  any    `json:"code"`  // a number or a word
			Param any    `json:"param"` // the field a server blames, where it names one
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &e) // an error body that cannot be read has no type
	none := func(reason string) {
		var zero, zeroOut uint64
		o.reason, o.usage = reason, &model.Usage{InputTokens: &zero, OutputTokens: &zeroOut}
	}
	switch code := res.StatusCode; {
	case code == http.StatusTooManyRequests:
		none(model.ReasonQuota)
		o.retryAfter = retryAfter(res.Header.Get("Retry-After"), time.Now())
	case code == http.StatusUnauthorized || code == http.StatusForbidden || code == http.StatusNotFound:
		none(model.ReasonDenied)
	case code == http.StatusRequestEntityTooLarge:
		none(model.ReasonBound)
	case code == http.StatusBadRequest && tooLong(e.Error.Type, e.Error.Code, e.Error.Param):
		none(model.ReasonBound)
	case code == http.StatusRequestTimeout:
		o.reason = model.ReasonSlow
	case unavailable(code):
		o.reason = model.ReasonEngine
	}
}

// unavailable says that a status is the word that the server cannot work now: it is loading, or a gateway cannot reach it.
func unavailable(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

// tooLong says that a status 400 is an input that does not fit the context: llama.cpp names it in the type, OpenAI in the code, and
// vLLM only in the parameter of its BadRequestError. The message is never read: it may hold the input.
func tooLong(kind string, code, param any) bool {
	if kind == "exceed_context_size_error" || code == "context_length_exceeded" {
		return true
	}
	return kind == "BadRequestError" && (param == "input_tokens" || param == "input_text")
}

// retryAfter reads the header: seconds or a date. 0 is not said.
func retryAfter(h string, now time.Time) time.Duration {
	var d time.Duration
	if s, err := strconv.ParseUint(h, 10, 32); err == nil {
		d = time.Duration(min(s, math.MaxInt32)) * time.Second
	} else if t, err := http.ParseTime(h); err == nil {
		d = t.Sub(now)
	}
	return min(max(d, 0), maxRetryAfter)
}

type choice struct {
	FinishReason string `json:"finish_reason"`
	Message      struct {
		Content *string `json:"content"`
		Refusal *string `json:"refusal"`
	} `json:"message"`
}

type choices []choice

// UnmarshalJSON decodes at most maxChoices.
func (c *choices) UnmarshalJSON(raw []byte) error {
	return decodeAtMost(raw, (*[]choice)(c), maxChoices)
}

// answer sorts an answer of status 200.
func (d *Client) answer(o *outcome, raw []byte, q *model.Question) {
	o.cause = "body"
	var res struct {
		Choices choices         `json:"choices"`
		Usage   json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(raw, &res) != nil {
		return
	}
	o.usage = usage(res.Usage)
	if len(res.Choices) != 1 {
		return
	}
	c := res.Choices[0]
	if c.Message.Refusal != nil && *c.Message.Refusal != "" {
		c.FinishReason = "content_filter"
	}
	var content string
	if c.Message.Content != nil {
		content = *c.Message.Content
	}
	d.end(o, c.FinishReason, content, q)
}

// end judges the whole text of an answer by how it ended.
func (d *Client) end(o *outcome, finish, content string, q *model.Question) {
	switch finish {
	case "stop":
	case "content_filter":
		o.reason, o.cause = model.ReasonDeclined, ""
		return
	case "length":
		o.cut = true
	default: // an ending that is not known is never an answer
		o.cause = "finish_reason"
		return
	}
	if o.cut && endLoops(q) {
		if content, o.looped = unlooped([]byte(content)); o.looped {
			o.cut = false
		}
	}
	if o.cut {
		o.end = cutEnd(content, q.Schema != nil)
	}
	o.cause = ""
	o.text, o.reason = model.Answer(q.Schema, content, o.cut || o.looped, d.o.Limits.AnswerBytes)
	if o.looped && o.reason == model.ReasonCut { // nothing before the loop
		o.reason = ""
	}
}

// usage reads what the server counted. A count that cannot be read, or that is beyond any model, is not known.
func usage(raw json.RawMessage) *model.Usage {
	var u struct {
		Prompt     *uint64 `json:"prompt_tokens"`
		Completion *uint64 `json:"completion_tokens"`
		Details    *struct {
			Reasoning *uint64 `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &u) != nil {
		return &model.Usage{}
	}
	known := func(n *uint64) *uint64 {
		if n == nil || *n > maxTokenCounted {
			return nil
		}
		return n
	}
	out := &model.Usage{InputTokens: known(u.Prompt), OutputTokens: known(u.Completion)}
	if u.Details != nil {
		out.ReasoningTokens = known(u.Details.Reasoning)
	}
	return out
}
