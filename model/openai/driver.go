// Package openai is the model driver for servers with the shape of the OpenAI chat completions, such as the llama.cpp server and
// vLLM (record 0069). One call of the port is one POST of /v1/chat/completions: no retry, no fallback, no redirect followed, and no
// proxy taken from the environment.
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
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/model"
	modelv1alpha1 "atoom.id/model/gen/atoom/model/v1alpha1"
	"atoom.id/model/gen/atoom/model/v1alpha1/modelv1alpha1connect"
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

// Driver serves the model port over one server.
type Driver struct {
	o        Options
	endpoint endpoint
	gate     *model.Gate
	client   *http.Client
	build    string
}

var _ modelv1alpha1connect.ModelServiceHandler = (*Driver)(nil)

// New makes a driver from its settings. It opens no connection: the server is first reached by the first call.
func New(o Options) (*Driver, error) {
	o, err := o.withDefaults()
	if err != nil {
		return nil, err
	}
	e, err := o.endpoint()
	if err != nil {
		return nil, err
	}
	gate, err := model.NewGate(model.GateConfig{Limits: o.Limits, Pictures: !o.TextOnly, Reach: o.Reach, Regions: o.Regions})
	if err != nil {
		return nil, err
	}
	d := &Driver{o: o, endpoint: e, gate: gate, client: client(e)}
	if o.TokenFile != "" {
		if _, err := readToken(o.TokenFile); err != nil {
			return nil, err
		}
	}
	// Everything that can change an answer and is not in the request.
	made, err := json.Marshal([]any{
		rules, o.EngineName, o.EngineVersion, o.Model, o.ModelVersion, o.Thinking, o.Temperature, o.TextOnly,
		o.Limits.GetSendPixelsSide(), o.ServerShrinking,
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

// Handler returns the path and the handler of the driver's service.
func (d *Driver) Handler(opts ...connect.HandlerOption) (string, http.Handler) {
	return model.NewHandler(d, model.Upload{}, opts...)
}

func (d *Driver) engine(instructions string) *modelv1alpha1.Engine {
	name := d.o.Model
	if d.o.ModelVersion != "" {
		name += "@" + d.o.ModelVersion
	}
	return &modelv1alpha1.Engine{
		Name: d.o.EngineName, Version: d.o.EngineVersion, Model: name, Service: d.o.Service, Instructions: instructions, Generated: true,
	}
}

// Capabilities says which model the driver asks, what it takes and where the input goes. It asks the server nothing.
func (d *Driver) Capabilities(context.Context, *connect.Request[modelv1alpha1.CapabilitiesRequest]) (*connect.Response[modelv1alpha1.CapabilitiesResponse], error) {
	var types []string
	if !d.o.TextOnly {
		types = picture.Types()
	}
	return connect.NewResponse(&modelv1alpha1.CapabilitiesResponse{
		PictureTypes: types, AnswerSchema: true, Engine: d.engine(""), Limits: proto.CloneOf(d.o.Limits), Build: d.build,
		Data:            &modelv1alpha1.DataFlow{Reach: d.o.Reach, Destination: d.endpoint.destination, Regions: slices.Clone(d.o.Regions)},
		Price:           proto.CloneOf(d.o.Price),
		ServerShrinking: d.o.ServerShrinking,
	}), nil
}

// Generate asks the model one question.
func (d *Driver) Generate(ctx context.Context, stream *connect.ClientStream[modelv1alpha1.GenerateRequest]) (*connect.Response[modelv1alpha1.GenerateResponse], error) {
	res, err := d.gate.Do(ctx, stream, d.ask)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

func readToken(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // the host's own setting
	if err != nil {
		return "", fmt.Errorf("openai: the token file: %w", err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxTokenBytes+1))
	if err != nil {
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

func (d *Driver) token(ctx context.Context) (string, error) {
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

// outcome is what came of one request.
type outcome struct {
	sent       bool // it left the driver for the server
	status     int
	cause      string // for the log: where it failed
	reason     string // "" is an answer
	text       string
	cut        bool
	usage      *modelv1alpha1.Usage
	retryAfter time.Duration
}

func (d *Driver) ask(ctx context.Context, q *model.Question) (*modelv1alpha1.GenerateResponse, error) {
	body, err := json.Marshal(d.request(q))
	if err != nil {
		return nil, model.Refuse(model.ReasonEngine, nil)
	}
	token, err := d.token(ctx)
	if err != nil {
		d.o.Logger.LogAttrs(ctx, slog.LevelError, "model: the token cannot be read")
		return nil, model.Refuse(model.ReasonEngine, nil)
	}
	start := time.Now()
	o := d.post(ctx, body, token, q)
	// The wall time is over: whatever the server did meanwhile.
	if o.reason != "" && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		o.reason, o.usage = model.ReasonSlow, nil
	}
	if o.usage == nil {
		o.usage = &modelv1alpha1.Usage{}
	}
	model.SetCost(o.usage, d.o.Price)
	d.log(ctx, q, o, len(body), time.Since(start))

	engine := d.engine(q.Task.GetInstructions().GetVersion())
	if o.reason != "" {
		var attempt *modelv1alpha1.Attempt
		if o.sent {
			attempt = &modelv1alpha1.Attempt{Engine: engine, Build: d.build, Usage: o.usage}
			if o.retryAfter > 0 {
				ms := uint64(o.retryAfter / time.Millisecond)
				attempt.RetryAfterMs = &ms
			}
		}
		return nil, model.Refuse(o.reason, attempt)
	}
	return &modelv1alpha1.GenerateResponse{Text: o.text, Cut: o.cut, Engine: engine, Build: d.build, Usage: o.usage, Shrunk: q.Shrunk}, nil
}

func (d *Driver) log(ctx context.Context, q *model.Question, o outcome, sent int, took time.Duration) {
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
		slog.String("outcome", reason), slog.Bool("cut", o.cut), slog.Bool("sent", o.sent), slog.Int("status", o.status),
		slog.String("failed_at", o.cause), slog.Int("pictures", pictures), slog.Int("request_bytes", sent),
		slog.Uint64("input_tokens", o.usage.GetInputTokens()), slog.Uint64("output_tokens", o.usage.GetOutputTokens()),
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
func (d *Driver) request(q *model.Question) *chatRequest {
	r := &chatRequest{Model: d.o.Model, MaxTokens: q.Task.GetMaxOutputTokens(), Temperature: d.o.Temperature}
	if text := q.Task.GetInstructions().GetText(); text != "" {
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
	return r
}

// post sends the request once and sorts what came back.
func (d *Driver) post(ctx context.Context, body []byte, token string, q *model.Question) outcome {
	var wrote atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteHeaders: func() { wrote.Store(true) }})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.endpoint.url, bytes.NewReader(body))
	if err != nil {
		return outcome{reason: model.ReasonEngine, cause: "request"}
	}
	req.GetBody = nil // never sent again
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := d.client.Do(req)
	if err != nil {
		return outcome{sent: wrote.Load(), reason: model.ReasonEngine, cause: "connection"}
	}
	defer func() { _ = res.Body.Close() }()
	o := outcome{sent: true, status: res.StatusCode, reason: model.ReasonEngine, cause: "status"}
	if res.StatusCode != http.StatusOK {
		d.status(&o, res)
		return o
	}
	limit := int64(6*d.o.Limits.GetAnswerBytes()) + responseRoom //nolint:gosec // answer_bytes is at most 3 MiB
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	switch {
	case err != nil:
		o.cause = "read"
		return o
	case int64(len(raw)) > limit:
		o.reason, o.cause = model.ReasonBound, "size"
		return o
	}
	d.answer(&o, raw, q)
	return o
}

// status sorts an answer that is not 200. When the server refused before a model ran, the tokens are zero.
func (d *Driver) status(o *outcome, res *http.Response) {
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
		o.reason, o.usage = reason, &modelv1alpha1.Usage{InputTokens: &zero, OutputTokens: &zeroOut}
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
	}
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

// answer sorts an answer of status 200.
func (d *Driver) answer(o *outcome, raw []byte, q *model.Question) {
	o.cause = "body"
	var res struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content *string `json:"content"`
				Refusal *string `json:"refusal"`
			} `json:"message"`
		} `json:"choices"`
		Usage json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(raw, &res) != nil {
		return
	}
	o.usage = usage(res.Usage)
	if len(res.Choices) != 1 {
		return
	}
	c := res.Choices[0]
	if c.Message.Refusal != nil && *c.Message.Refusal != "" || c.FinishReason == "content_filter" {
		o.reason, o.cause = model.ReasonDeclined, ""
		return
	}
	switch c.FinishReason {
	case "stop":
	case "length":
		o.cut = true
	default: // an ending that is not known is never an answer
		o.cause = "finish_reason"
		return
	}
	var content string
	if c.Message.Content != nil {
		content = *c.Message.Content
	}
	o.text, o.reason = model.Answer(q.Schema, content, o.cut, d.o.Limits.GetAnswerBytes())
	o.cause = ""
}

// usage reads what the server counted. A count that cannot be read, or that is beyond any model, is not known.
func usage(raw json.RawMessage) *modelv1alpha1.Usage {
	var u struct {
		Prompt     *uint64 `json:"prompt_tokens"`
		Completion *uint64 `json:"completion_tokens"`
		Details    *struct {
			Reasoning *uint64 `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &u) != nil {
		return &modelv1alpha1.Usage{}
	}
	known := func(n *uint64) *uint64 {
		if n == nil || *n > maxTokenCounted {
			return nil
		}
		return n
	}
	out := &modelv1alpha1.Usage{InputTokens: known(u.Prompt), OutputTokens: known(u.Completion)}
	if u.Details != nil {
		out.ReasoningTokens = known(u.Details.Reasoning)
	}
	return out
}
