package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	modelv1alpha1 "atoom.id/model/gen/atoom/model/v1alpha1"
	"atoom.id/model/picture"
)

// MaxAnswerBytes is the largest answer_bytes a driver may be started with: an answer fits one message.
const MaxAnswerBytes = 3 << 20

// The bounds of a task that are not limits of the Capabilities.
const (
	maxInputs  = 1024
	maxVersion = 256
)

// Stream is the request stream of Generate, as a handler gets it (*connect.ClientStream[modelv1alpha1.GenerateRequest]).
type Stream interface {
	Receive() bool
	Msg() *modelv1alpha1.GenerateRequest
	Err() error
}

// GateConfig is what a driver takes.
type GateConfig struct {
	// Limits are the limits in force, as Capabilities shows them.
	Limits *modelv1alpha1.Limits
	// Pictures says that the model takes pictures.
	Pictures bool
	// SentPictureBytes is the most bytes of one picture the service takes; 0 is no limit. A larger one is shrunk further.
	SentPictureBytes uint64
	// Reach and Regions are the DataFlow of the driver.
	Reach   modelv1alpha1.Reach
	Regions []string
}

// Question is a task that passed the gate, ready to be asked.
type Question struct {
	// Task is the task as it came. Its pictures are in Parts.
	Task *modelv1alpha1.Task
	// Schema is nil for free text.
	Schema *Schema
	// Parts are the inputs of the task in their order.
	Parts []Part
	// Shrunk names the pictures that were made smaller.
	Shrunk []*modelv1alpha1.Shrunk
}

// Part is one input: a text, or a picture that is ready to leave the driver.
type Part struct {
	Text    string
	Picture *picture.Picture
}

// Ask asks the model one question. ctx ends when the caller goes away or when the wall time of the driver is over. It returns the
// answer, or a refusal made with [Refuse], returned as it is. Any other error is told as engine, and nothing of it.
type Ask func(ctx context.Context, q *Question) (*modelv1alpha1.GenerateResponse, error)

// Gate receives the tasks of a driver: it holds the rules of the request stream, the limits, the reach of the data and the places
// for calls at once, and prepares the pictures. A driver has one and every call of Generate goes through [Gate.Do].
type Gate struct {
	config GateConfig
	places chan struct{}
}

// NewGate makes the gate of a driver, and refuses limits that no driver may start with.
func NewGate(c GateConfig) (*Gate, error) {
	c.Limits, c.Regions = proto.CloneOf(c.Limits), slices.Clone(c.Regions)
	l := c.Limits
	switch {
	case c.Reach < modelv1alpha1.Reach_REACH_MACHINE || c.Reach > modelv1alpha1.Reach_REACH_HOSTED:
		return nil, errors.New("model: no reach")
	case l.GetTextBytes() == 0 || l.GetOutputTokens() == 0:
		return nil, errors.New("model: no limit of text_bytes or output_tokens")
	case l.GetAnswerBytes() == 0 || l.GetAnswerBytes() > MaxAnswerBytes:
		return nil, fmt.Errorf("model: answer_bytes %d is not 1 to %d", l.GetAnswerBytes(), MaxAnswerBytes)
	case l.GetWallMs() == 0 || l.GetWallMs() > uint64(24*time.Hour/time.Millisecond):
		return nil, errors.New("model: wall_ms is not above 0 and at most a day")
	case l.GetConcurrency() == 0 || l.GetConcurrency() > 1024:
		return nil, errors.New("model: concurrency is not 1 to 1024")
	case c.Pictures && (l.GetPictures() == 0 || l.GetPictureBytes() == 0 || l.GetPicturePixels() == 0 || l.GetSendPixelsSide() == 0):
		return nil, errors.New("model: a driver that takes pictures has a limit of pictures, picture_bytes, picture_pixels and send_pixels_side")
	}
	return &Gate{config: c, places: make(chan struct{}, l.GetConcurrency())}, nil
}

// Do serves one call of Generate. It reads the task, which must come first and once; refuses a wrong task (schema), one the driver
// would send further than allowed (reach), one over a limit (bound) or with a picture of another type (kind), before the bytes of
// its pictures; takes a place, or answers busy; reads and prepares the pictures, one at a time; and asks. The place is held until
// the answer is there.
//
// A call that the caller gave up, or whose deadline passed, is answered canceled or deadline_exceeded with no reason.
func (g *Gate) Do(ctx context.Context, stream Stream, ask Ask) (*modelv1alpha1.GenerateResponse, error) {
	if !stream.Receive() {
		if err := streamEnd(ctx, stream); err != nil {
			return nil, err
		}
		return nil, refuse(ReasonSchema, "task")
	}
	first, ok := stream.Msg().GetContent().(*modelv1alpha1.GenerateRequest_Task)
	if !ok || first.Task == nil {
		return nil, refuse(ReasonSchema, "task")
	}
	q := &Question{Task: proto.CloneOf(first.Task)}
	if err := g.check(q); err != nil {
		return nil, err
	}

	select {
	case g.places <- struct{}{}:
		defer func() { <-g.places }()
	default:
		return nil, refuse(ReasonBusy, "")
	}

	// The wall time starts here for the work on the pictures and for the model; the upload has its own bounds ([Upload]).
	wall := time.Duration(g.config.Limits.GetWallMs()) * time.Millisecond //nolint:gosec // at most a day
	var spent time.Duration
	if err := g.receive(ctx, stream, q, wall, &spent); err != nil {
		return nil, err
	}
	actx, cancel := context.WithTimeout(ctx, max(wall-spent, time.Millisecond))
	defer cancel()
	res, err := ask(actx, q)
	switch {
	case ctx.Err() != nil:
		return nil, gone(ctx)
	case err != nil:
		if r, ok := refusalOfJob(err); ok {
			return nil, build(r.reason, "", r.attempt)
		}
		return nil, refuse(ReasonEngine, "")
	case res == nil:
		return nil, refuse(ReasonEngine, "")
	}
	return res, nil
}

// check holds the first message to the rules, in the order: is it a task; may it travel there; is it within the limits.
func (g *Gate) check(q *Question) error {
	t, l := q.Task, g.config.Limits
	version := t.GetInstructions().GetVersion()
	switch {
	case version == "" || len(version) > maxVersion || !utf8.ValidString(version) || slices.ContainsFunc([]rune(version), unicode.IsControl):
		return refuse(ReasonSchema, "task.instructions.version")
	case len(t.GetInputs()) == 0:
		return refuse(ReasonSchema, "task.inputs")
	case t.GetMaxOutputTokens() == 0:
		return refuse(ReasonSchema, "task.max_output_tokens")
	case t.GetAllowedReach() < modelv1alpha1.Reach_REACH_MACHINE || t.GetAllowedReach() > modelv1alpha1.Reach_REACH_HOSTED:
		return refuse(ReasonSchema, "task.allowed_reach")
	}
	if g.config.Reach > t.GetAllowedReach() {
		return refuse(ReasonReach, "task.allowed_reach")
	}
	if g.config.Reach == modelv1alpha1.Reach_REACH_HOSTED && len(t.GetAllowedRegions()) > 0 {
		outside := func(r string) bool { return !slices.Contains(t.GetAllowedRegions(), r) }
		if len(g.config.Regions) == 0 || slices.ContainsFunc(g.config.Regions, outside) {
			return refuse(ReasonReach, "task.allowed_regions")
		}
	}
	if len(t.GetInputs()) > maxInputs {
		return refuse(ReasonBound, "task.inputs")
	}
	if t.GetMaxOutputTokens() > l.GetOutputTokens() {
		return refuse(ReasonBound, "task.max_output_tokens")
	}
	text := uint64(len(t.GetInstructions().GetText())) + uint64(len(t.GetAnswerSchema()))
	var pictures uint32
	for _, in := range t.GetInputs() {
		switch c := in.GetContent().(type) {
		case *modelv1alpha1.Input_Text:
			if c.Text == "" {
				return refuse(ReasonSchema, "task.inputs.text")
			}
			text += uint64(len(c.Text))
		case *modelv1alpha1.Input_Picture:
			p := c.Picture
			switch {
			case p.GetMediaType() == "":
				return refuse(ReasonSchema, "task.inputs.picture.media_type")
			case !g.config.Pictures || !slices.Contains(picture.Types(), p.GetMediaType()):
				return refuse(ReasonKind, "task.inputs.picture.media_type")
			case p.GetSize() == 0:
				return refuse(ReasonKind, "task.inputs.picture.size")
			case p.GetSize() > l.GetPictureBytes():
				return refuse(ReasonBound, "task.inputs.picture.size")
			}
			if pictures++; pictures > l.GetPictures() {
				return refuse(ReasonBound, "task.inputs")
			}
		default:
			return refuse(ReasonSchema, "task.inputs")
		}
	}
	if text > l.GetTextBytes() {
		return refuse(ReasonBound, "task")
	}
	if s := t.GetAnswerSchema(); s != "" {
		schema, err := ParseSchema(s)
		if err != nil {
			return refuse(ReasonSchema, "task.answer_schema")
		}
		q.Schema = schema
	}
	return nil
}

// receive reads the chunks and prepares each picture as soon as it is whole, so that at most one is held as it came. spent counts
// the time of that work.
func (g *Gate) receive(ctx context.Context, stream Stream, q *Question, wall time.Duration, spent *time.Duration) error {
	l := g.config.Limits
	side := l.GetSendPixelsSide()
	if s := q.Task.GetPictureSide(); s != 0 && s < side {
		side = s
	}
	rules := picture.Rules{Bytes: l.GetPictureBytes(), Pixels: l.GetPicturePixels(), Side: side, SentBytes: g.config.SentPictureBytes}

	var waiting []int // the indexes of the pictures still to come
	for i, in := range q.Task.GetInputs() {
		if p := in.GetPicture(); p != nil {
			waiting = append(waiting, i)
			q.Parts = append(q.Parts, Part{})
		} else {
			q.Parts = append(q.Parts, Part{Text: in.GetText()})
		}
	}
	var held []byte
	for stream.Receive() {
		chunk, ok := stream.Msg().GetContent().(*modelv1alpha1.GenerateRequest_Chunk)
		if !ok {
			return refuse(ReasonSchema, "content")
		}
		for b := chunk.Chunk; len(b) > 0; {
			if len(waiting) == 0 {
				return refuse(ReasonSchema, "chunk")
			}
			i := waiting[0]
			announced := q.Task.GetInputs()[i].GetPicture()
			n := int(min(uint64(len(b)), announced.GetSize()-uint64(len(held)))) //nolint:gosec // at most len(b)
			held, b = append(held, b[:n]...), b[n:]
			if uint64(len(held)) < announced.GetSize() {
				continue
			}
			start := time.Now()
			pctx, cancel := context.WithTimeout(ctx, max(wall-*spent, 0))
			p, err := picture.Prepare(pctx, held, announced.GetMediaType(), rules)
			cancel()
			*spent += time.Since(start)
			switch {
			case ctx.Err() != nil:
				return gone(ctx)
			case errors.Is(err, picture.ErrKind):
				return refuse(ReasonKind, "task.inputs.picture")
			case errors.Is(err, picture.ErrBroken):
				return refuse(ReasonBroken, "task.inputs.picture")
			case errors.Is(err, picture.ErrBound):
				return refuse(ReasonBound, "task.inputs.picture")
			case errors.Is(err, context.DeadlineExceeded):
				return refuse(ReasonSlow, "")
			case err != nil:
				return refuse(ReasonEngine, "")
			}
			q.Parts[i].Picture = &p
			if p.Shrunk() {
				q.Shrunk = append(q.Shrunk, &modelv1alpha1.Shrunk{
					Input: uint32(i), Width: p.Width, Height: p.Height, SentWidth: p.SentWidth, SentHeight: p.SentHeight, //nolint:gosec // below maxInputs
				})
			}
			held, waiting = nil, waiting[1:]
		}
	}
	if err := streamEnd(ctx, stream); err != nil {
		return err
	}
	if len(waiting) != 0 {
		return refuse(ReasonSchema, "chunk")
	}
	return nil
}

// streamEnd is the error of a stream that gave no more messages: nil for its clean end.
func streamEnd(ctx context.Context, stream Stream) error {
	if err := stream.Err(); connect.CodeOf(err) == connect.CodeDeadlineExceeded {
		return connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)
	}
	if ctx.Err() != nil {
		return gone(ctx)
	}
	return stream.Err()
}

// gone is the answer to a caller that is gone, with no reason.
func gone(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)
	}
	return connect.NewError(connect.CodeCanceled, context.Canceled)
}
