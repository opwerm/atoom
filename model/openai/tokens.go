package openai

// The count of tokens of a text, asked of the llama.cpp server at POST /tokenize: at its root, not under /v1.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"atoom.id/model"
)

// tokenizer is the client of the server's /tokenize, beside the client of its embeddings.
func tokenizer(c *Client) *Client {
	t := *c
	t.endpoint.url = strings.TrimSuffix(c.endpoint.url, "/v1/embeddings") + "/tokenize"
	return &t
}

// Tokens is the number of tokens the model reads for text, the marks the model adds included, from the server's /tokenize. An
// error, made with [model.Refuse], is as that of [Embedder.Embed]; a server that cannot count (404, 501) is denied, a wrong
// setting.
func (e *Embedder) Tokens(ctx context.Context, text string) (uint64, error) {
	if !sendable(text) { // encoding/json would change it, and another text would be counted
		return 0, model.Refuse(model.ReasonKilled, nil)
	}
	if ctx.Err() != nil {
		return 0, model.Refuse(model.ReasonEngine, nil)
	}
	d := e.tokens
	token, err := d.token(ctx)
	if err != nil {
		d.o.Logger.LogAttrs(ctx, slog.LevelError, "model: the token cannot be read")
		return 0, model.Refuse(d.noToken(), nil)
	}
	body, err := json.Marshal(struct {
		Content    string `json:"content"`
		AddSpecial bool   `json:"add_special"`
	}{text, true})
	if err != nil {
		return 0, model.Refuse(model.ReasonKilled, nil)
	}
	n, o := d.count(ctx, body, token, int64(32*len(text))+pieceRoom)
	if o.reason == "" {
		return n, nil
	}
	if o.sent && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		o.reason = model.ReasonSlow
	}
	switch o.status {
	case http.StatusNotFound, http.StatusNotImplemented:
		o.reason = model.ReasonDenied
		d.o.Logger.LogAttrs(ctx, slog.LevelError, "model: the server cannot count tokens (it has no /tokenize): "+
			"set no limit of tokens, or use a server that has it", slog.Int("status", o.status))
	default:
		outcome := o.reason
		if errors.Is(ctx.Err(), context.Canceled) {
			outcome = "cancelled"
		}
		d.o.Logger.LogAttrs(ctx, slog.LevelInfo, "model: a count of tokens", slog.String("outcome", outcome),
			slog.Int("status", o.status), slog.String("failed_at", o.cause), slog.Int("request_bytes", len(body)))
	}
	var attempt *model.Attempt
	if o.sent {
		// Nothing was generated and no model ran: no tokens to bill.
		u := model.Usage{InputTokens: new(uint64), OutputTokens: new(uint64)}
		model.SetCost(&u, d.o.Price)
		attempt = &model.Attempt{Engine: d.textEngine(), Build: d.build, Usage: u, RetryAfter: o.retryAfter}
	}
	return 0, model.Refuse(o.reason, attempt)
}

// count sends one request once. The answer is read up to limit bytes, and its tokens are counted, not kept.
func (d *Client) count(ctx context.Context, body []byte, token string, limit int64) (uint64, outcome) {
	req, wrote, err := d.jsonPost(ctx, body, token)
	if err != nil {
		return 0, outcome{reason: model.ReasonKilled, cause: "request"}
	}
	res, err := d.client.Do(req)
	if err != nil {
		return 0, outcome{sent: wrote.Load(), reason: broken(wrote.Load()), cause: "connection"}
	}
	answer := res.Body // textStatus puts what it read in its place
	defer func() { _ = answer.Close() }()
	o := outcome{sent: true, status: res.StatusCode, reason: model.ReasonKilled, cause: "status"}
	if res.StatusCode != http.StatusOK {
		d.textStatus(&o, res)
		return 0, o
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	switch {
	case err != nil:
		o.cause = "read"
		return 0, o
	case int64(len(raw)) > limit:
		o.cause = "size"
		return 0, o
	}
	var out struct {
		Tokens *length `json:"tokens"`
	}
	if json.Unmarshal(raw, &out) != nil || out.Tokens == nil {
		o.cause = "body"
		return 0, o
	}
	o.reason, o.cause = "", ""
	return uint64(*out.Tokens), o
}

// length is the number of elements of an array of numbers, which are not kept.
type length uint64

// UnmarshalJSON counts.
func (n *length) UnmarshalJSON(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, err := d.Token(); err != nil || t != json.Delim('[') {
		return errors.New("openai: not an array")
	}
	for d.More() {
		t, err := d.Token()
		if _, ok := t.(float64); err != nil || !ok {
			return errors.New("openai: not an array of numbers")
		}
		*n++
	}
	return nil
}
