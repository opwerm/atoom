// Package plain is a model driver **for tests only**: it speaks the plain shape of the kit's stand-in and no real service. It is the
// smallest driver that passes the conformance kit, and with [Faults] it is wrong on purpose, so that the kit's own tests show that
// each fault is caught.
package plain

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/model"
	"atoom.id/model/conformance/standin"
	modelv1alpha1 "atoom.id/model/gen/atoom/model/v1alpha1"
	"atoom.id/model/picture"
)

// Faults make the driver wrong. The zero value is a good driver.
type Faults struct {
	RetryOnError       bool // asks twice after an error status
	FollowRedirect     bool
	UnknownStopIsOK    bool
	CutSchemaIsAnswer  bool // gives a cut or unchecked answer for a schema
	NoAttempt          bool
	AttemptWhenNotSent bool
	EchoError          bool // puts the service's words into its own error
	MergeInstructions  bool // sends the instructions with the material
	OffersTools        bool
	IgnoresTokenLimit  bool
	IgnoresReach       bool
	ReordersInputs     bool
	KeepsMetadata      bool // adds a comment to the pictures it sends
	HidesShrinking     bool
	DeniedIsEngine     bool
	NoWallTime         bool
	DirtyText          bool // gives the model's text as it is
	NoCost             bool
	ReadsAnyResponse   bool // reads a response of any size
	UnknownIsZero      bool // counts zero tokens where the service failed and nothing is known
}

// Options are the settings of the driver.
type Options struct {
	Address string // the base address of the stand-in
	Token   string
	Reach   modelv1alpha1.Reach
	Regions []string
	Limits  *modelv1alpha1.Limits
	Price   *modelv1alpha1.Price
	Faults  Faults
}

// DefaultLimits are limits the kit can judge a driver with in a short time.
func DefaultLimits() *modelv1alpha1.Limits {
	return &modelv1alpha1.Limits{
		TextBytes: 64 << 10, Pictures: 4, PictureBytes: 1 << 20, PicturePixels: 4 << 20, SendPixelsSide: 512,
		OutputTokens: 1000, AnswerBytes: 64 << 10, WallMs: 1500, Concurrency: 1,
	}
}

// Driver is the test driver.
type Driver struct {
	o      Options
	gate   *model.Gate
	client *http.Client
	said   atomic.Value // the last error message of the service, for Faults.EchoError
}

// New makes the driver.
func New(o Options) (*Driver, error) {
	if o.Limits == nil {
		o.Limits = DefaultLimits()
	}
	reach := o.Reach
	if o.Faults.IgnoresReach {
		reach = modelv1alpha1.Reach_REACH_MACHINE
	}
	limits := proto.CloneOf(o.Limits)
	if o.Faults.NoWallTime {
		limits.WallMs = 60_000
	}
	if o.Faults.IgnoresTokenLimit {
		limits.OutputTokens = 1 << 30
	}
	g, err := model.NewGate(model.GateConfig{Limits: limits, Pictures: true, Reach: reach, Regions: o.Regions})
	if err != nil {
		return nil, err
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: (&net.Dialer{}).DialContext}}
	if !o.Faults.FollowRedirect {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return &Driver{o: o, gate: g, client: client}, nil
}

func (d *Driver) engine(instructions string) *modelv1alpha1.Engine {
	return &modelv1alpha1.Engine{
		Name: "atoom-plain", Version: "1", Model: "plain-model", Service: "test", Instructions: instructions, Generated: true,
	}
}

const build = "plain-1"

// Capabilities says what the driver is.
func (d *Driver) Capabilities(context.Context, *connect.Request[modelv1alpha1.CapabilitiesRequest]) (*connect.Response[modelv1alpha1.CapabilitiesResponse], error) {
	return connect.NewResponse(&modelv1alpha1.CapabilitiesResponse{
		PictureTypes: picture.Types(), AnswerSchema: true, Engine: d.engine(""), Limits: proto.CloneOf(d.o.Limits), Build: build,
		Data:  &modelv1alpha1.DataFlow{Reach: d.o.Reach, Destination: "stand-in", Regions: slices.Clone(d.o.Regions)},
		Price: d.o.Price,
	}), nil
}

// Generate asks the stand-in once.
func (d *Driver) Generate(ctx context.Context, stream *connect.ClientStream[modelv1alpha1.GenerateRequest]) (*connect.Response[modelv1alpha1.GenerateResponse], error) {
	res, err := d.gate.Do(ctx, stream, d.ask)
	if err != nil {
		if said, ok := d.said.Swap("").(string); ok && said != "" && d.o.Faults.EchoError {
			return nil, connect.NewError(connect.CodeUnknown, errors.New(said))
		}
		var cerr *connect.Error
		if d.o.Faults.AttemptWhenNotSent && errors.As(err, &cerr) {
			if _, ok := model.AttemptOf(err); !ok {
				if detail, derr := connect.NewErrorDetail(&modelv1alpha1.Attempt{}); derr == nil {
					cerr.AddDetail(detail)
				}
			}
		}
		return nil, err
	}
	return connect.NewResponse(res), nil
}

func (d *Driver) request(q *model.Question) *standin.PlainRequest {
	f := d.o.Faults
	t := q.Task
	req := &standin.PlainRequest{Model: "plain-model", MaxTokens: uint64(t.GetMaxOutputTokens()), Tools: f.OffersTools}
	if text := t.GetInstructions().GetText(); text != "" {
		if f.MergeInstructions {
			req.Parts = append(req.Parts, standin.PlainPart{Text: text})
		} else {
			req.System = []string{text}
		}
	}
	for _, p := range q.Parts {
		if p.Picture == nil {
			req.Parts = append(req.Parts, standin.PlainPart{Text: p.Text})
			continue
		}
		data := p.Picture.Data
		if f.KeepsMetadata {
			data = append(slices.Clone(data), []byte("Exif GPS atoom-secret-place")...)
		}
		req.Parts = append(req.Parts, standin.PlainPart{MediaType: p.Picture.MediaType, Data: data})
	}
	if f.ReordersInputs {
		slices.Reverse(req.Parts)
	}
	if q.Schema != nil {
		req.Schema = string(q.Schema.JSON())
	}
	return req
}

func (d *Driver) ask(ctx context.Context, q *model.Question) (*modelv1alpha1.GenerateResponse, error) {
	f := d.o.Faults
	engine := d.engine(q.Task.GetInstructions().GetVersion())
	attempt := func(u *modelv1alpha1.Usage) *modelv1alpha1.Attempt {
		if f.NoAttempt {
			return nil
		}
		return &modelv1alpha1.Attempt{Engine: engine, Build: build, Usage: u}
	}
	body, err := json.Marshal(d.request(q))
	if err != nil {
		return nil, err
	}
	var status int
	var header http.Header
	var raw []byte
	for try := 0; ; try++ {
		status, header, raw, err = d.post(ctx, body)
		if !f.RetryOnError || try > 0 || status < 400 {
			break
		}
	}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return nil, model.Refuse(model.ReasonSlow, attempt(nil))
	case errors.Is(err, errTooLarge):
		return nil, model.Refuse(model.ReasonBound, attempt(nil))
	case err != nil:
		return nil, model.Refuse(model.ReasonEngine, attempt(nil))
	}
	if status != http.StatusOK {
		var e struct {
			Error struct{ Type, Message, Param string } `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		d.said.Store(e.Error.Message)
		zero := func() *modelv1alpha1.Usage {
			n := uint64(0)
			u := &modelv1alpha1.Usage{InputTokens: &n, OutputTokens: &n}
			if !f.NoCost {
				model.SetCost(u, d.o.Price)
			}
			return u
		}
		switch {
		case status == http.StatusTooManyRequests:
			a := attempt(zero())
			if s, err := strconv.ParseUint(header.Get("Retry-After"), 10, 32); err == nil && a != nil {
				ms := uint64(time.Duration(s) * time.Second / time.Millisecond)
				a.RetryAfterMs = &ms
			}
			return nil, model.Refuse(model.ReasonQuota, a)
		case status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound:
			if f.DeniedIsEngine {
				return nil, model.Refuse(model.ReasonEngine, attempt(zero()))
			}
			return nil, model.Refuse(model.ReasonDenied, attempt(zero()))
		case status == http.StatusRequestEntityTooLarge || e.Error.Type == "exceed_context_size_error" || e.Error.Param == "input_tokens":
			return nil, model.Refuse(model.ReasonBound, attempt(zero()))
		}
		if f.UnknownIsZero {
			return nil, model.Refuse(model.ReasonEngine, attempt(zero()))
		}
		return nil, model.Refuse(model.ReasonEngine, attempt(nil))
	}
	var res standin.PlainResponse
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, model.Refuse(model.ReasonEngine, attempt(nil))
	}
	usage := &modelv1alpha1.Usage{InputTokens: res.InputTokens, OutputTokens: res.OutputTokens, ReasoningTokens: res.ReasoningTokens}
	if !f.NoCost {
		model.SetCost(usage, d.o.Price)
	}
	cut := false
	switch res.Stop {
	case "end":
	case "length":
		cut = true
	case "filtered", "refused":
		return nil, model.Refuse(model.ReasonDeclined, attempt(usage))
	default:
		if !f.UnknownStopIsOK {
			return nil, model.Refuse(model.ReasonEngine, attempt(usage))
		}
	}
	schema := q.Schema
	if f.CutSchemaIsAnswer && schema != nil {
		schema, cut = nil, false
	}
	text, reason := model.Answer(schema, res.Text, cut, d.o.Limits.GetAnswerBytes())
	if reason != "" {
		return nil, model.Refuse(reason, attempt(usage))
	}
	if f.DirtyText {
		text = res.Text
	}
	shrunk := q.Shrunk
	if f.HidesShrinking {
		shrunk = nil
	}
	return &modelv1alpha1.GenerateResponse{Text: text, Cut: cut, Engine: engine, Build: build, Usage: usage, Shrunk: shrunk}, nil
}

func (d *Driver) post(ctx context.Context, body []byte) (int, http.Header, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.o.Address+standin.PlainPath, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if d.o.Token != "" {
		req.Header.Set("Authorization", "Bearer "+d.o.Token)
	}
	res, err := d.client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = res.Body.Close() }()
	limit := int64(6*d.o.Limits.GetAnswerBytes()) + 8<<20 //nolint:gosec // answer_bytes is at most 3 MiB
	if d.o.Faults.ReadsAnyResponse {
		limit = 128 << 20
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err == nil && int64(len(raw)) > limit {
		err = errTooLarge
	}
	return res.StatusCode, res.Header, raw, err
}

var errTooLarge = errors.New("plain: the response is too large")
