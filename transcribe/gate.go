package transcribe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/model"
	transcribev1alpha1 "atoom.id/transcribe/gen/atoom/transcribe/v1alpha1"
)

// MaxTextBytes is the most text_bytes a driver may be started with.
const MaxTextBytes = 16 << 20

// Stream is the request stream of Transcribe, as a handler gets it (*connect.ClientStream[transcribev1alpha1.TranscribeRequest]).
type Stream interface {
	Receive() bool
	Msg() *transcribev1alpha1.TranscribeRequest
	Err() error
}

// Job is one recording in a driver's hands. The gate writes the bytes of the recording to it, calls Transcribe when exactly the
// announced number of them arrived, and then, whatever happened, calls Close, which drops what the job holds.
//
// Write gets the bytes in order and must not keep the slice. Transcribe returns the answer, or a refusal made with [Refuse],
// returned as it is; it stops when ctx ends. Any other error of Write or Transcribe (a wrapped refusal too), and any error of
// Close, is the driver's and not the recording's: the host is told engine, and nothing of the error.
type Job interface {
	io.Writer
	Transcribe(ctx context.Context) (*transcribev1alpha1.TranscribeResponse, error)
	Close() error
}

// Gate receives recordings for a driver: it holds the rules of the request stream, the input limit and the places for recordings at
// once. A driver has one and every call of Transcribe goes through [Gate.Do].
type Gate struct {
	data       *transcribev1alpha1.DataFlow
	mediaTypes []string
	input      uint64
	places     chan struct{}
}

// NewGate makes the gate of a driver that takes mediaTypes under limits, and refuses limits that no driver may start with: no input
// limit, no place for a recording, or a text_bytes that is not 1 to [MaxTextBytes]. Without [WithData] the driver stays on its
// machine.
func NewGate(mediaTypes []string, limits *transcribev1alpha1.Limits, opts ...GateOption) (*Gate, error) {
	g := &Gate{data: &transcribev1alpha1.DataFlow{Reach: transcribev1alpha1.Reach_REACH_MACHINE}}
	for _, o := range opts {
		o(g)
	}
	switch {
	case g.data.GetReach() < transcribev1alpha1.Reach_REACH_MACHINE || g.data.GetReach() > transcribev1alpha1.Reach_REACH_HOSTED:
		return nil, errors.New("transcribe: no reach")
	case len(mediaTypes) == 0:
		return nil, errors.New("transcribe: no media type")
	case limits.GetInputBytes() == 0:
		return nil, errors.New("transcribe: no input limit")
	case limits.GetConcurrency() == 0:
		return nil, errors.New("transcribe: no place for a recording (concurrency)")
	case limits.GetTextBytes() == 0, limits.GetTextBytes() > MaxTextBytes:
		return nil, fmt.Errorf("transcribe: text_bytes %d is not 1 to %d", limits.GetTextBytes(), MaxTextBytes)
	}
	g.mediaTypes, g.input = slices.Clone(mediaTypes), limits.GetInputBytes()
	g.places = make(chan struct{}, limits.GetConcurrency())
	return g, nil
}

// GateOption is a setting of a [Gate] that not every driver needs.
type GateOption func(*Gate)

// WithData says where the driver sends what it is given: its reach, and for a hosted service its regions. The driver names the same
// in Capabilities.
func WithData(data *transcribev1alpha1.DataFlow) GateOption {
	return func(g *Gate) { g.data = proto.CloneOf(data) }
}

// reach holds a source to where the driver sends it. A driver that stays on its machine takes a source that names no reach.
func (g *Gate) reach(src *transcribev1alpha1.Source) *connect.Error {
	allowed, mine := src.GetAllowedReach(), g.data.GetReach()
	switch {
	case allowed < transcribev1alpha1.Reach_REACH_UNSPECIFIED || allowed > transcribev1alpha1.Reach_REACH_HOSTED:
		return refuse(ReasonSchema, "source.allowed_reach")
	case mine > transcribev1alpha1.Reach_REACH_MACHINE && mine > allowed:
		return refuse(ReasonReach, "source.allowed_reach")
	}
	if regions := src.GetAllowedRegions(); mine == transcribev1alpha1.Reach_REACH_HOSTED && len(regions) > 0 {
		outside := func(r string) bool { return !slices.Contains(regions, r) }
		if len(g.data.GetRegions()) == 0 || slices.ContainsFunc(g.data.GetRegions(), outside) {
			return refuse(ReasonReach, "source.allowed_regions")
		}
	}
	return nil
}

// Do serves one call of Transcribe. It reads the source, which must come first and once; refuses a recording of a media type the
// driver does not take (kind), an empty one (kind) or one over the input limit (bound), before its bytes; takes a place, or answers
// busy; asks open for a job; writes the bytes to it and holds the stream to the announced size (schema); and lets the job work. The
// place is held until the job is closed.
//
// A call that the caller gave up, or whose deadline passed, is answered canceled or deadline_exceeded with no reason: it blames
// nobody.
func (g *Gate) Do(ctx context.Context, stream Stream, open func(*transcribev1alpha1.Source) (Job, error)) (res *transcribev1alpha1.TranscribeResponse, err error) {
	if !stream.Receive() {
		if serr := model.StreamError(ctx, stream.Err()); serr != nil {
			return nil, serr
		}
		return nil, refuse(ReasonSchema, "source")
	}
	first, ok := stream.Msg().GetContent().(*transcribev1alpha1.TranscribeRequest_Source)
	if !ok || first.Source == nil {
		return nil, refuse(ReasonSchema, "source")
	}
	src := proto.CloneOf(first.Source)
	if rerr := g.reach(src); rerr != nil {
		return nil, rerr
	}
	size := src.GetSize()
	switch {
	case src.GetMediaType() == "":
		return nil, refuse(ReasonSchema, "source.media_type")
	case !slices.Contains(g.mediaTypes, src.GetMediaType()):
		return nil, refuse(ReasonKind, "source.media_type")
	case size == 0:
		return nil, refuse(ReasonKind, "source.size")
	case size > g.input:
		return nil, refuse(ReasonBound, "source.size")
	}

	select {
	case g.places <- struct{}{}:
		defer func() { <-g.places }()
	default:
		return nil, refuse(ReasonBusy, "")
	}

	job, err := open(src)
	if err != nil {
		return nil, driverError(ctx, err)
	}
	defer func() {
		if cerr := job.Close(); cerr != nil && err == nil {
			res, err = nil, refuse(ReasonEngine, "")
		}
	}()

	var got uint64
	for stream.Receive() {
		chunk, ok := stream.Msg().GetContent().(*transcribev1alpha1.TranscribeRequest_Chunk)
		if !ok {
			return nil, refuse(ReasonSchema, "content")
		}
		if uint64(len(chunk.Chunk)) > size-got {
			return nil, refuse(ReasonSchema, "chunk")
		}
		got += uint64(len(chunk.Chunk))
		if _, werr := job.Write(chunk.Chunk); werr != nil {
			return nil, driverError(ctx, werr)
		}
	}
	if serr := model.StreamError(ctx, stream.Err()); serr != nil {
		return nil, serr
	}
	if got != size {
		return nil, refuse(ReasonSchema, "chunk")
	}

	res, err = job.Transcribe(ctx)
	switch {
	case ctx.Err() != nil:
		return nil, model.StreamError(ctx, ctx.Err())
	case err != nil:
		return nil, driverError(ctx, err)
	case res == nil:
		return nil, refuse(ReasonEngine, "")
	}
	return res, nil
}

// driverError keeps the reason of a refusal that the job made with [Refuse], and nothing else of a driver's error, whose text may
// hold words of the recording and whose refusal may be another service's.
func driverError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return model.StreamError(ctx, ctx.Err())
	}
	if reason, attempt, ok := refusalOfJob(err); ok {
		out := refuse(reason, "")
		if attempt != nil {
			if d, derr := connect.NewErrorDetail(attempt); derr == nil {
				out.AddDetail(d)
			}
		}
		return out
	}
	return refuse(ReasonEngine, "")
}
