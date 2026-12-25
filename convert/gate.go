package convert

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
)

// Stream is the request stream of Convert, as a handler gets it (*connect.ClientStream[convertv1alpha1.ConvertRequest]).
type Stream interface {
	Receive() bool
	Msg() *convertv1alpha1.ConvertRequest
	Err() error
}

// Job is one file in a driver's hands. The gate writes the bytes of the file to it, calls Convert when exactly the announced number of
// them arrived, and then, whatever happened, calls Close, which drops what the job holds (a staged file, a buffer).
//
// Write gets the bytes in order and must not keep the slice. Convert returns the answer, or a refusal made with [Refuse], returned
// as it is; it stops when ctx ends. Any other error of Write or Convert (a wrapped refusal too), and any error of Close, is the
// driver's and not the file's: the host is told engine, and nothing of the error.
type Job interface {
	io.Writer
	Convert(ctx context.Context) (*convertv1alpha1.ConvertResponse, error)
	Close() error
}

// Gate receives files for a driver: it holds the rules of the request stream, the input limit and the places for files at once. A
// driver has one and every call of Convert goes through [Gate.Do].
type Gate struct {
	data       *convertv1alpha1.DataFlow
	mediaTypes []string
	input      uint64
	places     chan struct{}
	drawing    *convertv1alpha1.Drawing // nil: the driver draws no pages
}

// NewGate makes the gate of a driver that reads mediaTypes under limits, and refuses limits that no driver may start with: no input
// limit, no place for a file, or a text_bytes that is not 1 to [MaxTextBytes]. Without [WithData] the driver stays on its machine.
func NewGate(mediaTypes []string, limits *convertv1alpha1.Limits, opts ...GateOption) (*Gate, error) {
	g := &Gate{data: &convertv1alpha1.DataFlow{Reach: convertv1alpha1.Reach_REACH_MACHINE}}
	for _, o := range opts {
		o(g)
	}
	switch {
	case g.data.GetReach() < convertv1alpha1.Reach_REACH_MACHINE || g.data.GetReach() > convertv1alpha1.Reach_REACH_HOSTED:
		return nil, errors.New("convert: no reach")
	case len(mediaTypes) == 0:
		return nil, errors.New("convert: no media type")
	case limits.GetInputBytes() == 0:
		return nil, errors.New("convert: no input limit")
	case limits.GetConcurrency() == 0:
		return nil, errors.New("convert: no place for a file (concurrency)")
	case limits.GetTextBytes() == 0, limits.GetTextBytes() > MaxTextBytes:
		return nil, fmt.Errorf("convert: text_bytes %d is not 1 to %d", limits.GetTextBytes(), MaxTextBytes)
	}
	if g.drawing != nil {
		if err := checkDrawing(g.drawing); err != nil {
			return nil, err
		}
	}
	g.mediaTypes, g.input = slices.Clone(mediaTypes), limits.GetInputBytes()
	g.places = make(chan struct{}, limits.GetConcurrency())
	return g, nil
}

// GateOption is a setting of a [Gate] that not every driver needs.
type GateOption func(*Gate)

// WithData says where the driver sends what it is given: its reach, and for a hosted service its regions. The driver names the same
// in Capabilities.
func WithData(data *convertv1alpha1.DataFlow) GateOption {
	return func(g *Gate) { g.data = proto.CloneOf(data) }
}

// reach holds a source to where the driver sends it. A driver that stays on its machine takes a source that names no reach, as the
// hosts of earlier releases send.
func (g *Gate) reach(src *convertv1alpha1.Source, field string) *connect.Error {
	allowed, mine := src.GetAllowedReach(), g.data.GetReach()
	switch {
	case allowed < convertv1alpha1.Reach_REACH_UNSPECIFIED || allowed > convertv1alpha1.Reach_REACH_HOSTED:
		return refuse(ReasonSchema, field+"allowed_reach")
	case mine > convertv1alpha1.Reach_REACH_MACHINE && mine > allowed:
		return refuse(ReasonReach, field+"allowed_reach")
	}
	if regions := src.GetAllowedRegions(); mine == convertv1alpha1.Reach_REACH_HOSTED && len(regions) > 0 {
		outside := func(r string) bool { return !slices.Contains(regions, r) }
		if len(g.data.GetRegions()) == 0 || slices.ContainsFunc(g.data.GetRegions(), outside) {
			return refuse(ReasonReach, field+"allowed_regions")
		}
	}
	return nil
}

// Do serves one call of Convert. It reads the source, which must come first and once; refuses a file of a media type the driver does
// not read (kind), an empty file (kind) or one over the input limit (bound), before its bytes; takes a place, or answers busy; asks
// open for a job; writes the bytes to it and holds the stream to the announced size (schema); and lets the job convert. The place is
// held until the job is closed.
//
// A call that the caller gave up, or whose deadline passed, is answered canceled or deadline_exceeded with no reason: it blames
// nobody.
func (g *Gate) Do(ctx context.Context, stream Stream, open func(*convertv1alpha1.Source) (Job, error)) (*convertv1alpha1.ConvertResponse, error) {
	if !stream.Receive() {
		return nil, streamEnd(ctx, stream, refuse(ReasonSchema, "source"))
	}
	first, ok := stream.Msg().GetContent().(*convertv1alpha1.ConvertRequest_Source)
	if !ok || first.Source == nil {
		return nil, refuse(ReasonSchema, "source")
	}
	src := proto.CloneOf(first.Source)
	chunk := func() ([]byte, bool) {
		c, ok := stream.Msg().GetContent().(*convertv1alpha1.ConvertRequest_Chunk)
		if !ok {
			return nil, false
		}
		return c.Chunk, true
	}
	return receive(ctx, g, upload{stream, chunk, src, "source."}, func() (Job, error) { return open(src) }, Job.Convert)
}

// upload is a request of a file whose source has been read: what follows it.
type upload struct {
	stream interface {
		Receive() bool
		Err() error
	}
	chunk  func() ([]byte, bool) // the bytes of the message that was received, when it is a chunk
	source *convertv1alpha1.Source
	field  string // the path of the source in the request, with its dot
}

// staged is a job as far as the gate handles it before its work.
type staged interface {
	io.Writer
	Close() error
}

// receive is what every call with a file has in common after its first message: the rules of the source, the place, the job, the
// bytes and the work.
func receive[J staged, R any](ctx context.Context, g *Gate, u upload, open func() (J, error), work func(J, context.Context) (*R, error)) (res *R, err error) {
	src := u.source
	if rerr := g.reach(src, u.field); rerr != nil {
		return nil, rerr
	}
	size := src.GetSize()
	switch {
	case src.GetMediaType() == "":
		return nil, refuse(ReasonSchema, u.field+"media_type")
	case !slices.Contains(g.mediaTypes, src.GetMediaType()):
		return nil, refuse(ReasonKind, u.field+"media_type")
	case size == 0:
		return nil, refuse(ReasonKind, u.field+"size")
	case size > g.input:
		return nil, refuse(ReasonBound, u.field+"size")
	}

	select {
	case g.places <- struct{}{}:
		defer func() { <-g.places }()
	default:
		return nil, refuse(ReasonBusy, "")
	}

	job, err := open()
	if err != nil {
		return nil, driverError(ctx, err)
	}
	defer func() {
		if cerr := job.Close(); cerr != nil && err == nil {
			res, err = nil, refuse(ReasonEngine, "")
		}
	}()

	var got uint64
	for u.stream.Receive() {
		chunk, ok := u.chunk()
		if !ok {
			return nil, refuse(ReasonSchema, "content")
		}
		if uint64(len(chunk)) > size-got {
			return nil, refuse(ReasonSchema, "chunk")
		}
		got += uint64(len(chunk))
		if _, werr := job.Write(chunk); werr != nil {
			return nil, driverError(ctx, werr)
		}
	}
	if serr := streamEnd(ctx, u.stream, nil); serr != nil {
		return nil, serr
	}
	if got != size {
		return nil, refuse(ReasonSchema, "chunk")
	}

	res, err = work(job, ctx)
	switch {
	case ctx.Err() != nil:
		return nil, gone(ctx)
	case err != nil:
		return nil, driverError(ctx, err)
	case res == nil:
		return nil, refuse(ReasonEngine, "")
	}
	return res, nil
}

// streamEnd is the error of a stream that gave no more messages: that of a caller that is gone, the stream's own, or otherwise (the
// clean end).
func streamEnd(ctx context.Context, stream interface{ Err() error }, otherwise *connect.Error) error {
	// An upload that passed a bound ([NewHandler]) is deadline_exceeded, also where the server then ends the context, as over
	// HTTP/1.1, where a read that fails cancels it.
	if err := stream.Err(); connect.CodeOf(err) == connect.CodeDeadlineExceeded {
		return connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)
	}
	if ctx.Err() != nil {
		return gone(ctx)
	}
	if err := stream.Err(); err != nil {
		return err
	}
	if otherwise != nil {
		return otherwise
	}
	return nil
}

// gone is the answer to a caller that is gone, with no reason.
func gone(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)
	}
	return connect.NewError(connect.CodeCanceled, context.Canceled)
}

// driverError keeps the reason of a refusal that the job made with [Refuse], and nothing else of a driver's error, whose text may
// hold text of the file and whose refusal may be another service's.
func driverError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return gone(ctx)
	}
	if r, ok := refusalOfJob(err); ok {
		out := refuse(r.reason, r.field)
		if r.attempt != nil {
			if d, derr := connect.NewErrorDetail(r.attempt); derr == nil {
				out.AddDetail(d)
			}
		}
		return out
	}
	return refuse(ReasonEngine, "")
}
