// Package openai is the driver of the describe port for a model server with the OpenAI shape, such as the llama.cpp server or
// vLLM, at home (record 0071). The driver holds the instructions, the form of the answer and the checks; atoom.id/model holds the
// reach of the data, the limits and the client (atoom.id/model/openai). The picture goes to the server of the settings and nowhere
// else: no redirect is followed and no proxy is taken from the environment. No text of an answer, of the hints or of the picture is
// logged or put into an error.
package openai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"atoom.id/describe"
	describev1alpha1 "atoom.id/describe/gen/atoom/describe/v1alpha1"
	"atoom.id/describe/gen/atoom/describe/v1alpha1/describev1alpha1connect"
	"atoom.id/model"
	client "atoom.id/model/openai"
)

// rules is the version of what the driver itself does to a question and to an answer. A change that can change an answer changes
// it, and with it the build.
const rules = "1"

// The settings of an [Options] that names none.
const (
	DefaultOutputTokens     = 1024
	DefaultDescriptionBytes = 8 << 10
	DefaultTextSeenBytes    = 16 << 10
)

// Options are the settings of the driver.
type Options struct {
	// Client is the model server. Its Limits are those of pictures and time: the driver sets those of text and answers itself.
	// TextOnly is refused. Nil limits are [DefaultLimits].
	Client client.Options
	// Ask is the way of asking: [AskText] (the default), [AskTextAndScan] or [AskFields]. No measurement has chosen between them.
	Ask string
	// InstructionsFile replaces the built-in instructions (see the driver's README); "" keeps them. It is read at start.
	InstructionsFile string
	// OutputTokens is the most one question may use, thinking included.
	OutputTokens uint32
	// A description over DescriptionBytes is refused; a text_seen over TextSeenBytes is cut.
	DescriptionBytes, TextSeenBytes uint64
}

// DefaultLimits are the limits of a driver whose host sets none: those of the client, with one picture for each question.
func DefaultLimits() *model.Limits {
	l := client.DefaultLimits()
	l.Pictures, l.WallMs = 1, uint64(5*time.Minute/time.Millisecond)
	return l
}

// Driver serves the describe port.
type Driver struct {
	describev1alpha1connect.UnimplementedDescribeServiceHandler
	client       *client.Client
	gate         *model.Gate
	ask          string
	instructions instructions
	build        string
	limits       *describev1alpha1.Limits
}

var _ describev1alpha1connect.DescribeServiceHandler = (*Driver)(nil)

// New makes the driver. It opens no connection: the server is first reached by the first picture.
func New(o Options) (*Driver, error) {
	if o.Ask == "" {
		o.Ask = AskText
	}
	if o.Ask != AskText && o.Ask != AskTextAndScan && o.Ask != AskFields {
		return nil, fmt.Errorf("openai: ask is %q, %q or %q", AskText, AskTextAndScan, AskFields)
	}
	if o.OutputTokens == 0 {
		o.OutputTokens = DefaultOutputTokens
	}
	if o.DescriptionBytes == 0 {
		o.DescriptionBytes = DefaultDescriptionBytes
	}
	if o.TextSeenBytes == 0 {
		o.TextSeenBytes = DefaultTextSeenBytes
	}
	if o.DescriptionBytes > 1<<20 || o.TextSeenBytes > 1<<20 {
		return nil, errors.New("openai: description_bytes and text_seen_bytes are at most 1 MiB")
	}
	if o.Client.TextOnly {
		return nil, errNoPictures
	}
	words := builtIn(o.Ask)
	if o.InstructionsFile != "" {
		var err error
		if words, err = fileInstructions(o.InstructionsFile, o.Ask); err != nil {
			return nil, err
		}
	}
	l := DefaultLimits()
	if o.Client.Limits != nil {
		*l = *o.Client.Limits
	}
	l.Pictures, l.OutputTokens = 1, o.OutputTokens
	// The instructions of the longest language, the schema, and the hints with the words that stand before them.
	system := words.longest()
	if system > maxSystemBytes {
		return nil, fmt.Errorf("openai: the instructions with a language are over %d bytes", maxSystemBytes)
	}
	l.TextBytes = uint64(system + len(fieldsSchema) + 2*describe.MaxHintsBytes) //nolint:gosec // at most maxSystemBytes
	// The model may write more than is kept: a text_seen over its limit is cut here, so no answer is refused for its length
	// before its fields are told apart.
	l.AnswerBytes = model.MaxAnswerBytes
	o.Client.Limits = l
	c, err := client.New(o.Client)
	if err != nil {
		return nil, err
	}
	gate, err := model.NewGate(c.GateConfig())
	if err != nil {
		return nil, err
	}
	made, err := json.Marshal([]any{rules, c.Info().Build, words.version, o.Ask})
	if err != nil {
		return nil, fmt.Errorf("openai: the build: %w", err)
	}
	sum := sha256.Sum256(made)
	return &Driver{
		client: c, gate: gate, ask: o.Ask, instructions: words,
		build: "describe-openai-" + rules + "-" + hex.EncodeToString(sum[:8]),
		limits: &describev1alpha1.Limits{
			PictureBytes: l.PictureBytes, PicturePixels: l.PicturePixels, SendPixelsSide: l.SendPixelsSide,
			DescriptionBytes: o.DescriptionBytes, TextSeenBytes: o.TextSeenBytes, OutputTokens: o.OutputTokens, WallMs: l.WallMs,
			Concurrency: l.Concurrency,
		},
	}, nil
}

// Handler returns the path and the handler of the service, for a server or socket.InProcess.
func (d *Driver) Handler() (string, http.Handler) { return describe.NewHandler(d, model.Upload{}) }

// Capabilities says what the driver takes and where a picture goes. It asks the server nothing.
func (d *Driver) Capabilities(context.Context, *connect.Request[describev1alpha1.CapabilitiesRequest]) (*connect.Response[describev1alpha1.CapabilitiesResponse], error) {
	info := d.client.Info()
	engine := info.Engine
	engine.Instructions = d.instructions.version
	return connect.NewResponse(&describev1alpha1.CapabilitiesResponse{
		PictureTypes: info.PictureTypes, Languages: slices.Clone(d.instructions.languages),
		Engine: describe.EngineProto(engine), Build: d.build,
		Limits: &describev1alpha1.Limits{
			PictureBytes: d.limits.PictureBytes, PicturePixels: d.limits.PicturePixels, SendPixelsSide: d.limits.SendPixelsSide,
			DescriptionBytes: d.limits.DescriptionBytes, TextSeenBytes: d.limits.TextSeenBytes, OutputTokens: d.limits.OutputTokens,
			WallMs: d.limits.WallMs, Concurrency: d.limits.Concurrency,
		},
		Data: describe.DataFlowProto(info.Data), Price: describe.PriceProto(info.Price),
		// No model of this driver was measured with these instructions.
		InstructionsTested: false,
	}), nil
}

// Describe takes one picture.
func (d *Driver) Describe(ctx context.Context, stream *connect.ClientStream[describev1alpha1.DescribeRequest]) (*connect.Response[describev1alpha1.DescribeResponse], error) {
	call, err := describe.Start(ctx, stream, d.instructions.languages)
	if err != nil {
		return nil, err
	}
	schema := ""
	if d.ask == AskFields {
		schema = fieldsSchema
	}
	task := call.Task(d.instructions.system(call.Language, call.Hints != ""), d.instructions.version, d.limits.OutputTokens, schema)
	res, err := model.Do(ctx, d.gate, task, call.Chunks, func(ctx context.Context, q *model.Question) (*describev1alpha1.DescribeResponse, error) {
		return d.question(ctx, call, q)
	})
	if err != nil {
		return nil, describe.Refusal(err)
	}
	return connect.NewResponse(res), nil
}

// question asks the model about one picture that passed the gate.
func (d *Driver) question(ctx context.Context, call *describe.Call, q *model.Question) (*describev1alpha1.DescribeResponse, error) {
	first, err := d.client.Ask(ctx, q)
	if err != nil {
		if a, ok := model.AttemptOf(err); ok {
			a.Build = d.build
		}
		return nil, err
	}
	usage := first.Usage
	refuse := func(reason string) error {
		return model.Refuse(reason, &model.Attempt{Engine: first.Engine, Build: d.build, Usage: usage})
	}
	if first.Cut {
		return nil, refuse(model.ReasonCut)
	}
	description, textSeen, seenCut := first.Text, "", false
	if d.ask == AskFields {
		var fields struct {
			Description string `json:"description"`
			TextSeen    string `json:"text_seen"`
		}
		if json.Unmarshal([]byte(first.Text), &fields) != nil {
			return nil, refuse(model.ReasonUnfit)
		}
		description, textSeen = model.Clean(fields.Description), model.Clean(fields.TextSeen)
	}
	description = strings.TrimSpace(description)
	switch {
	case description == "":
		return nil, refuse(model.ReasonUnfit)
	case uint64(len(description)) > d.limits.DescriptionBytes:
		return nil, refuse(model.ReasonBound)
	}

	if d.ask == AskTextAndScan {
		// The same picture, and nothing of the host's: a hint is no text of the picture.
		scan := *q
		scan.Task.Instructions = d.instructions.textSeen
		scan.Parts = q.Parts[:1]
		second, err := d.client.Ask(ctx, &scan)
		switch a, sent := model.AttemptOf(err); {
		case err == nil:
			usage = sum(usage, second.Usage)
			textSeen, seenCut = second.Text, second.Cut
		case !sent:
			// Nothing of the second question left: the first one did, and is told.
			_, reason := model.Classify(err)
			// The wall time is over and the first question used it: a try to count, not a server to wait for.
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				reason = model.ReasonSlow
			}
			return nil, refuse(reason)
		default:
			usage = sum(usage, a.Usage)
			// An empty answer is a picture with no text.
			if _, reason := model.Classify(err); reason != model.ReasonUnfit {
				failed := refuse(reason)
				if made, ok := model.AttemptOf(failed); ok {
					made.RetryAfter = a.RetryAfter
				}
				return nil, failed
			}
		}
	}
	if textSeen = strings.TrimSpace(textSeen); strings.EqualFold(strings.Trim(textSeen, " .\"'"), noText) {
		textSeen = ""
	}
	return call.Response(description, textSeen, d.limits.TextSeenBytes, seenCut, first.Engine, d.build, usage, q.Shrunk), nil
}

// sum adds two usages. A count is known only when both are.
func sum(a, b model.Usage) model.Usage {
	add := func(x, y *uint64) *uint64 {
		if x == nil || y == nil {
			return nil
		}
		s := *x + *y
		if s < *x {
			s = math.MaxUint64
		}
		return &s
	}
	currency := a.Currency
	if currency == "" {
		currency = b.Currency
	}
	out := model.Usage{
		InputTokens: add(a.InputTokens, b.InputTokens), OutputTokens: add(a.OutputTokens, b.OutputTokens),
		ReasoningTokens: add(a.ReasoningTokens, b.ReasoningTokens), CostMicros: add(a.CostMicros, b.CostMicros),
	}
	if out.CostMicros != nil {
		out.Currency = currency
	}
	return out
}
