package describe

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"connectrpc.com/connect"

	"atoom.id/common/codec"
	describev1alpha1 "atoom.id/describe/gen/atoom/describe/v1alpha1"
	"atoom.id/describe/gen/atoom/describe/v1alpha1/describev1alpha1connect"
	"atoom.id/model"
)

// MaxHintsBytes is the most bytes of hints a request may hold.
const MaxHintsBytes = 1 << 10

// hintsLead stands before the hints in the material.
const hintsLead = "Facts from the host about this picture: "

// NewHandler returns the path and the handler of a driver's service: the Connect handler with the codecs that echo nothing, behind
// the bounds of the upload, reading at most model.ReadMaxBytes of a message. Every driver serves itself through it.
func NewHandler(svc describev1alpha1connect.DescribeServiceHandler, upload model.Upload, opts ...connect.HandlerOption) (string, http.Handler) {
	options := append([]connect.HandlerOption{connect.WithReadMaxBytes(model.ReadMaxBytes)}, opts...)
	path, h := describev1alpha1connect.NewDescribeServiceHandler(svc, codec.HandlerOptions(options...)...)
	return path, model.LimitUpload(upload, describev1alpha1connect.DescribeServiceDescribeProcedure, h)
}

// Stream is the request stream of Describe, as a handler gets it (*connect.ClientStream[describev1alpha1.DescribeRequest]).
type Stream interface {
	Receive() bool
	Msg() *describev1alpha1.DescribeRequest
	Err() error
}

// Call is a request whose first message is read: what a driver asks its model about.
type Call struct {
	Source *describev1alpha1.Source
	// Language is the one of the driver's languages that the answer is in.
	Language string
	// Hints are the hints of the source, cleaned; "" is none.
	Hints string
	// Chunks is the rest of the stream, for model.Do.
	Chunks model.Chunks
}

// Start reads the source, which must come first and once (schema), and holds its language (kind) and its hints (bound) to the
// driver's. languages are those of the driver's instructions, the first the one of a request that names none. Everything else of
// the source is held by the gate of model.Do.
func Start(ctx context.Context, stream Stream, languages []string) (*Call, error) {
	if !stream.Receive() {
		if err := model.StreamError(ctx, stream.Err()); err != nil {
			return nil, err
		}
		return nil, refuse(connect.CodeInvalidArgument, ReasonSchema, "source")
	}
	first, ok := stream.Msg().GetContent().(*describev1alpha1.DescribeRequest_Source)
	if !ok || first.Source == nil {
		return nil, refuse(connect.CodeInvalidArgument, ReasonSchema, "source")
	}
	src := first.Source
	if len(src.GetHints()) > MaxHintsBytes {
		return nil, refuse(connect.CodeFailedPrecondition, ReasonBound, "source.hints")
	}
	language, ok := Language(languages, src.GetLanguage())
	if !ok {
		return nil, refuse(connect.CodeFailedPrecondition, ReasonKind, "source.language")
	}
	return &Call{
		Source: src, Language: language, Hints: strings.TrimSpace(model.Clean(src.GetHints())), Chunks: chunks{stream},
	}, nil
}

// Language is the one of languages that serves the tag asked for: the same, ignoring case, or else its primary language ("en" for
// "en-GB"). "" asks for the first.
func Language(languages []string, asked string) (string, bool) {
	if len(languages) == 0 {
		return "", false
	}
	if asked == "" {
		return languages[0], true
	}
	primary, _, _ := strings.Cut(asked, "-")
	for _, want := range []string{asked, primary} {
		if i := slices.IndexFunc(languages, func(l string) bool { return strings.EqualFold(l, want) }); i >= 0 {
			return languages[i], true
		}
	}
	return "", false
}

type chunks struct{ s Stream }

func (c chunks) Receive() bool { return c.s.Receive() }
func (c chunks) Err() error    { return c.s.Err() }

func (c chunks) Chunk() ([]byte, bool) {
	m, ok := c.s.Msg().GetContent().(*describev1alpha1.DescribeRequest_Chunk)
	if !ok {
		return nil, false
	}
	return m.Chunk, true
}

// Task is the question of the call: the driver's instructions, the picture, and after it the hints as material.
func (c *Call) Task(instructions, version string, maxOutputTokens uint32, schema string) *model.Task {
	t := &model.Task{
		Instructions: instructions, Version: version, Schema: schema, MaxOutputTokens: maxOutputTokens,
		AllowedReach:   model.Reach(c.Source.GetAllowedReach()),
		AllowedRegions: c.Source.GetAllowedRegions(),
		Inputs: []model.Input{{Picture: &model.PictureInput{
			Size: c.Source.GetSize(), MediaType: c.Source.GetMediaType(),
		}}},
	}
	if c.Hints != "" {
		t.Inputs = append(t.Inputs, model.Input{Text: hintsLead + c.Hints})
	}
	return t
}

// Response is the answer of the call. textSeen over textSeenBytes is cut at a character boundary and marked; cut says that the
// model ended it early.
func (c *Call) Response(description, textSeen string, textSeenBytes uint64, cut bool, engine model.Engine, build string, usage model.Usage, shrunk []model.Shrunk) *describev1alpha1.DescribeResponse {
	if uint64(len(textSeen)) > textSeenBytes {
		textSeen, cut = strings.ToValidUTF8(textSeen[:textSeenBytes], ""), true
	}
	res := &describev1alpha1.DescribeResponse{
		Description: description, TextSeen: textSeen, TextSeenCut: cut, Language: c.Language,
		Engine: EngineProto(engine), Build: build, Usage: UsageProto(usage), HintsGiven: c.Hints != "",
	}
	if len(shrunk) > 0 {
		s := shrunk[0]
		res.Shrunk = &describev1alpha1.Shrunk{Width: s.Width, Height: s.Height, SentWidth: s.SentWidth, SentHeight: s.SentHeight}
	}
	return res
}

// EngineProto is an engine in the contract.
func EngineProto(e model.Engine) *describev1alpha1.Engine {
	return &describev1alpha1.Engine{
		Name: e.Name, Version: e.Version, Model: e.Model, Service: e.Service, Instructions: e.Instructions, Generated: e.Generated,
	}
}

// UsageProto is a usage in the contract: an unknown count stays unset.
func UsageProto(u model.Usage) *describev1alpha1.Usage {
	return &describev1alpha1.Usage{
		InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, ReasoningTokens: u.ReasoningTokens, CostMicros: u.CostMicros,
		Currency: u.Currency,
	}
}

// DataFlowProto is a data flow in the contract.
func DataFlowProto(d model.DataFlow) *describev1alpha1.DataFlow {
	return &describev1alpha1.DataFlow{
		Reach: describev1alpha1.Reach(d.Reach), Destination: d.Destination, Regions: slices.Clone(d.Regions), //nolint:gosec // 1 to 3
	}
}

// PriceProto is a price in the contract; nil stays nil.
func PriceProto(p *model.Price) *describev1alpha1.Price {
	if p == nil {
		return nil
	}
	return &describev1alpha1.Price{
		Currency: p.Currency, InputPerMillionMicros: p.InputPerMillionMicros, OutputPerMillionMicros: p.OutputPerMillionMicros,
	}
}
