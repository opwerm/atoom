package openai

// What embeddings and re-ranking share (record 0078): the texts of a call go to the server in small pieces, one piece at a time,
// and a piece that failed is sent once more, one text at a time, to find the bad one. Before a text is blamed for a failure that
// may be the server's, the server is asked something that is known to be good.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"atoom.id/model"
)

// DefaultBatch is the texts of one request when the driver sets none: a question waits behind one piece at most, so it is small.
const DefaultBatch = 4

// probe is the index of the request that is known to be good: the text "a", of a re-ranking with the question. It says whether the
// server still works, and whether a question alone is too long.
const probe = -1

// The most that is read of an answer of this kind, besides what grows with the request.
const pieceRoom = 64 << 10

// newTextClient makes the client of an endpoint that takes texts. made is what changes the build besides the model and server.
func newTextClient(o Options, path, prefix string, made ...any) (*Client, error) {
	o.TextOnly, o.Limits, o.Thinking, o.ServerShrinking, o.Temperature = true, nil, ThinkingServer, "", 0
	o, err := o.withDefaults()
	if err != nil {
		return nil, err
	}
	e, err := o.endpoint()
	if err != nil {
		return nil, err
	}
	e.url = strings.TrimSuffix(e.url, "/chat/completions") + path
	if o.TokenFile != "" {
		if _, err := readToken(o.TokenFile); err != nil {
			return nil, err
		}
	}
	b, err := json.Marshal(append([]any{o.EngineName, o.EngineVersion, o.Model, o.ModelVersion}, made...))
	if err != nil {
		return nil, fmt.Errorf("openai: the build: %w", err)
	}
	sum := sha256.Sum256(b)
	return &Client{o: o, endpoint: e, client: client(e), build: prefix + "-" + hex.EncodeToString(sum[:8])}, nil
}

// info is the [Info] of a client of texts. No model wrote a text.
func (d *Client) info() Info {
	i := Info{
		Engine: d.textEngine(), Build: d.build,
		Data: model.DataFlow{Reach: d.o.Reach, Destination: d.endpoint.destination, Regions: slices.Clone(d.o.Regions)},
	}
	if d.o.Price != nil {
		price := *d.o.Price
		i.Price = &price
	}
	return i
}

func (d *Client) textEngine() model.Engine {
	e := d.engine("")
	e.Generated = false
	return e
}

// sendable says that a text can be sent as it is. An empty one is broken, and one that is not UTF-8 would be changed on the way.
func sendable(s string) bool { return s != "" && utf8.ValidString(s) }

// tally adds up what the server counted over the requests of one call. A count that one request lacks is not known for the call.
type tally struct {
	requests           int
	input, output      uint64
	noInput, noOutputs bool
}

func (t *tally) add(u *model.Usage) {
	t.requests++
	if u == nil || u.InputTokens == nil {
		t.noInput = true
	} else {
		t.input += *u.InputTokens
	}
	if u == nil || u.OutputTokens == nil {
		t.noOutputs = true
	} else {
		t.output += *u.OutputTokens
	}
}

func (t *tally) usage(p *model.Price) model.Usage {
	var u model.Usage
	if !t.noInput {
		u.InputTokens = &t.input
	}
	if !t.noOutputs {
		u.OutputTokens = &t.output
	}
	model.SetCost(&u, p)
	return u
}

// pieces is one call that goes to the server in several requests. T is what one text gets.
type pieces[T any] struct {
	c     *Client
	token string
	// request is the body that asks for the texts of these indexes.
	request func(at []int) any
	// limit is the most bytes that are read of the answer.
	limit func(at []int, sent int) int64
	// read gives one T for each index from an answer of status 200, or the reason why the answer is none: killed for one that
	// cannot be read, denied for one that shows the settings to be wrong.
	read    func(raw []byte, at []int) ([]T, string)
	refused func(reason string) T
	// question says that each request holds a question, which alone may be too long.
	question bool
	// uncounted says that an answer is no object with a usage: the server counts nothing that is told.
	uncounted bool

	spent      tally
	answered   bool // a request succeeded
	failed     bool // the last request failed with nothing to say why; a later success clears it
	status     int
	cause      string
	retryAfter time.Duration
	bytes      int
}

// why is the reason of a whole call that ends on the reason of one request.
func (k *pieces[T]) why(ctx context.Context, reason string) string {
	// The next request found no server after one failed for no known cause: that failure may be what stopped it.
	if reason == model.ReasonEngine && k.failed {
		reason = model.ReasonKilled
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		if k.spent.requests == 0 {
			return model.ReasonEngine
		}
		return model.ReasonSlow
	}
	return reason
}

// attributable says that a reason may be the fault of one text of the request. Any other ends the call.
func attributable(reason string) bool {
	return reason == model.ReasonKilled || reason == model.ReasonBound
}

// ask takes the token of the call and sends the texts. A call with nothing to send takes none.
func (k *pieces[T]) ask(ctx context.Context, out []T, at []int, batch int) string {
	if len(at) == 0 {
		return ""
	}
	token, err := k.c.token(ctx)
	if err != nil {
		k.c.o.Logger.LogAttrs(ctx, slog.LevelError, "model: the token cannot be read")
		return k.c.noToken()
	}
	k.token = token
	return k.run(ctx, out, at, batch)
}

// run sends the texts of the indexes in at, batch at a time, and puts what each gets into out. It returns "" or the reason why the
// whole call failed.
func (k *pieces[T]) run(ctx context.Context, out []T, at []int, batch int) string {
	for piece := range slices.Chunk(at, batch) {
		got, reason := k.send(ctx, piece)
		why := ""
		switch {
		case reason == "":
			for n, i := range piece {
				out[i] = got[n]
			}
		case !attributable(reason):
			why = k.why(ctx, reason)
		case reason == model.ReasonBound && len(piece) == 1:
			why = k.blame(ctx, out, piece[0], reason) // whose fault it is is known
		default:
			why = k.resend(ctx, out, piece)
		}
		if why != "" {
			return why
		}
	}
	return ""
}

// resend sends the texts of a piece that failed one at a time, and returns as run does.
func (k *pieces[T]) resend(ctx context.Context, out []T, piece []int) string {
	for _, i := range piece {
		got, reason := k.send(ctx, []int{i})
		why := ""
		switch {
		case reason == "":
			out[i] = got[0]
		case attributable(reason):
			why = k.blame(ctx, out, i, reason)
		default:
			// A server that is gone now was there for the piece.
			k.failed = k.failed || reason == model.ReasonEngine
			why = k.why(ctx, reason)
		}
		if why != "" {
			return why
		}
	}
	return ""
}

// blame refuses the text i, which failed when it could only be its own fault or the server's. A server that may have died is
// first asked something known to be good; so is one whose "too long" may be the question's, while nothing has succeeded. If that
// fails, the whole call does, with its reason ([pieces.why] makes it killed where it says no more), and returns as run does.
func (k *pieces[T]) blame(ctx context.Context, out []T, i int, reason string) string {
	if reason == model.ReasonKilled || k.question && !k.answered {
		if _, bad := k.send(ctx, []int{probe}); bad != "" {
			return k.why(ctx, bad)
		}
	}
	out[i] = k.refused(reason)
	return ""
}

// send sends one request once and sorts what came back. Once ctx is over nothing more is sent, and the call ends: a text that
// seems at fault is sent again or checked, and that finds ctx over.
func (k *pieces[T]) send(ctx context.Context, at []int) ([]T, string) {
	if ctx.Err() != nil {
		return nil, broken(k.spent.requests > 0)
	}
	body, err := json.Marshal(k.request(at))
	if err != nil {
		return nil, model.ReasonKilled
	}
	k.status, k.cause = 0, ""
	var got []T
	o := k.post(ctx, body, at, &got)
	k.status, k.cause = o.status, o.cause
	if o.sent {
		k.spent.add(o.usage)
		k.bytes += len(body)
	}
	k.retryAfter = max(k.retryAfter, o.retryAfter)
	switch o.reason {
	case "":
		k.answered, k.failed = true, false
	case model.ReasonKilled:
		k.failed = true
	}
	return got, o.reason
}

func (k *pieces[T]) post(ctx context.Context, body []byte, at []int, got *[]T) outcome {
	req, wrote, err := k.c.jsonPost(ctx, body, k.token)
	if err != nil {
		return outcome{reason: model.ReasonKilled, cause: "request"}
	}
	res, err := k.c.client.Do(req)
	if err != nil {
		return outcome{sent: wrote.Load(), reason: broken(wrote.Load()), cause: "connection"}
	}
	// The body as it came: textStatus puts what it read in its place, and closing that would leave the connection open.
	answer := res.Body
	defer func() { _ = answer.Close() }()
	o := outcome{sent: true, status: res.StatusCode, reason: model.ReasonKilled, cause: "status"}
	if res.StatusCode != http.StatusOK {
		k.c.textStatus(&o, res)
		return o
	}
	limit := k.limit(at, len(body))
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	switch {
	case err != nil:
		o.cause = "read"
		return o
	case int64(len(raw)) > limit:
		o.cause = "size"
		return o
	}
	o.cause = "body"
	if !k.uncounted {
		var counted struct {
			Usage json.RawMessage `json:"usage"`
		}
		if json.Unmarshal(raw, &counted) != nil {
			return o
		}
		o.usage = usage(counted.Usage)
		// Nothing is generated: a server that counts the input does not count an output.
		if o.usage.InputTokens != nil && o.usage.OutputTokens == nil {
			o.usage.OutputTokens = new(uint64)
		}
	}
	values, reason := k.read(raw, at)
	if reason != "" {
		o.reason = reason
		return o
	}
	*got, o.reason, o.cause = values, "", ""
	return o
}

// tooLargeForBatch is the whole message of the llama.cpp server for an input over its physical batch (measured). Its status and
// type are those of any wrong request, so only this form tells them apart. It is matched whole and passed on nowhere.
var tooLargeForBatch = regexp.MustCompile(`^input \([0-9]+ tokens\) is too large to process\. ` +
	`increase the physical batch size \(current batch size: [0-9]+\)$`)

// textStatus is [Client.status] and what the endpoints of texts have besides: one more form of "too long", and a status 501,
// with which a server says that it does not do this (llama.cpp without --embeddings, or asked to re-rank without --reranking): a
// wrong setting, denied.
func (d *Client) textStatus(o *outcome, res *http.Response) {
	raw, _ := io.ReadAll(io.LimitReader(res.Body, maxErrorBytes))
	var e struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if res.StatusCode == http.StatusBadRequest && json.Unmarshal(raw, &e) == nil &&
		e.Error.Type == "invalid_request_error" && tooLargeForBatch.MatchString(e.Error.Message) {
		o.reason, o.usage = model.ReasonBound, &model.Usage{InputTokens: new(uint64), OutputTokens: new(uint64)}
		return
	}
	if res.StatusCode == http.StatusNotImplemented {
		o.reason, o.usage = model.ReasonDenied, &model.Usage{InputTokens: new(uint64), OutputTokens: new(uint64)}
		return
	}
	res.Body = io.NopCloser(bytes.NewReader(raw))
	d.status(o, res)
}

// end logs the one line of a call and makes its refusal, nil when reason is "".
func (k *pieces[T]) end(ctx context.Context, message, reason string, texts, refused int, start time.Time) error {
	outcome := reason
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		outcome = "cancelled"
	case reason == "":
		outcome = "ok"
	}
	u := k.spent.usage(k.c.o.Price)
	k.c.o.Logger.LogAttrs(ctx, slog.LevelInfo, message, //nolint:sloglint // every caller gives a constant sentence of this package
		slog.String("outcome", outcome), slog.Int("texts", texts), slog.Int("refused", refused),
		slog.Int("requests", k.spent.requests), slog.Int("status", k.status), slog.String("failed_at", k.cause),
		slog.Int("request_bytes", k.bytes), slog.Uint64("input_tokens", count(u.InputTokens)),
		slog.Int64("ms", time.Since(start).Milliseconds()))
	if reason == "" {
		return nil
	}
	var attempt *model.Attempt
	if k.spent.requests > 0 {
		attempt = &model.Attempt{Engine: k.c.textEngine(), Build: k.c.build, Usage: u, RetryAfter: k.retryAfter}
	}
	return model.Refuse(reason, attempt)
}

// atMost is an array of a server's answer of at most most elements.
type atMost[E any] struct {
	most int
	list []E
}

// UnmarshalJSON decodes at most most elements.
func (a *atMost[E]) UnmarshalJSON(raw []byte) error { return decodeAtMost(raw, &a.list, a.most) }

// byIndex puts the entries of an answer in the order of the request, by the index the server gives. The position says nothing. A
// missing, double or out-of-range index makes the answer unreadable.
func byIndex[E any](list []E, n int, index func(E) *int) ([]E, bool) {
	if len(list) != n {
		return nil, false
	}
	out, seen := make([]E, n), make([]bool, n)
	for _, e := range list {
		i := index(e)
		if i == nil || *i < 0 || *i >= n || seen[*i] {
			return nil, false
		}
		out[*i], seen[*i] = e, true
	}
	return out, true
}
