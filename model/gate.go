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

	"atoom.id/model/picture"
)

// MaxAnswerBytes is the largest answer_bytes a driver may be started with: an answer fits one message.
const MaxAnswerBytes = 3 << 20

// The bounds of a task that are not limits.
const (
	maxInputs  = 1024
	maxVersion = 256
)

// Chunks is the rest of a request stream after its first message: the bytes of the pictures. A port's handler gives it.
type Chunks interface {
	// Receive reads the next message and says whether there is one.
	Receive() bool
	// Chunk is the bytes of that message; false says that it is no message of bytes.
	Chunk() ([]byte, bool)
	// Err is why Receive said no; nil for the clean end of the stream.
	Err() error
}

// GateConfig is what a driver takes.
type GateConfig struct {
	// Limits are the limits in force.
	Limits Limits
	// Pictures says that the model takes pictures.
	Pictures bool
	// SentPictureBytes is the most bytes of one picture the service takes; 0 is no limit. A larger one is shrunk further.
	SentPictureBytes uint64
	// Reach and Regions are the [DataFlow] of the driver.
	Reach   Reach
	Regions []string
}

// Question is a task that passed the gate, ready to be asked.
type Question struct {
	// Task is the task as it came. Its pictures are in Parts.
	Task Task
	// Schema is nil for free text.
	Schema *Schema
	// Parts are the inputs of the task in their order.
	Parts []Part
	// Shrunk names the pictures that were made smaller.
	Shrunk []Shrunk
}

// Part is one input: a text, or a picture that is ready to leave the driver.
type Part struct {
	Text    string
	Picture *picture.Picture
}

// Gate receives the tasks of a driver: it holds the reach of the data, the limits and the places for calls at once, and prepares
// the pictures. A driver has one, and every call goes through [Do].
type Gate struct {
	config GateConfig
	places chan struct{}
}

// NewGate makes the gate of a driver, and refuses limits that no driver may start with.
func NewGate(c GateConfig) (*Gate, error) {
	c.Regions = slices.Clone(c.Regions)
	l := c.Limits
	switch {
	case c.Reach < ReachMachine || c.Reach > ReachHosted:
		return nil, errors.New("model: no reach")
	case l.TextBytes == 0 || l.OutputTokens == 0:
		return nil, errors.New("model: no limit of text_bytes or output_tokens")
	case l.AnswerBytes == 0 || l.AnswerBytes > MaxAnswerBytes:
		return nil, fmt.Errorf("model: answer_bytes %d is not 1 to %d", l.AnswerBytes, MaxAnswerBytes)
	case l.WallMs == 0 || l.WallMs > uint64(24*time.Hour/time.Millisecond):
		return nil, errors.New("model: wall_ms is not above 0 and at most a day")
	case l.Concurrency == 0 || l.Concurrency > 1024:
		return nil, errors.New("model: concurrency is not 1 to 1024")
	case c.Pictures && (l.Pictures == 0 || l.PictureBytes == 0 || l.PicturePixels == 0 || l.SendPixelsSide == 0):
		return nil, errors.New("model: a driver that takes pictures has a limit of pictures, picture_bytes, picture_pixels and send_pixels_side")
	}
	return &Gate{config: c, places: make(chan struct{}, l.Concurrency)}, nil
}

// Do serves one call. The port's handler has read the first message and made the task of it, nil when the message was not the one
// that starts a call ([StreamError] is for a stream that gave none). Do refuses a wrong task (schema), one the driver would send
// further than allowed (reach), one over a limit (bound) or with a picture of another type (kind), before the bytes of its
// pictures; takes a place, or answers busy; reads and prepares the pictures, one at a time; and asks. The place is held until the
// answer is there.
//
// ask is given a ctx that ends when the caller goes away or when the wall time of the driver is over. It returns the answer, or a
// refusal made with [Refuse], returned as it is. Any other error is told as killed, and nothing of it.
//
// A call that the caller gave up, or whose deadline passed, is answered canceled or deadline_exceeded with no reason.
func Do[T any](ctx context.Context, g *Gate, task *Task, chunks Chunks, ask func(context.Context, *Question) (*T, error)) (*T, error) {
	if task == nil {
		return nil, refuse(ReasonSchema, "task")
	}
	q := &Question{Task: clone(task)}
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
	wall := time.Duration(g.config.Limits.WallMs) * time.Millisecond //nolint:gosec // at most a day
	var spent time.Duration
	if err := g.receive(ctx, chunks, q, wall, &spent); err != nil {
		return nil, err
	}
	actx, cancel := context.WithTimeout(ctx, max(wall-spent, time.Millisecond))
	defer cancel()
	res, err := ask(actx, q)
	switch {
	case ctx.Err() != nil:
		return nil, gone(ctx)
	case err != nil:
		if _, ok := refusalOfJob(err); ok {
			return nil, err
		}
		return nil, refuse(ReasonKilled, "")
	case res == nil:
		return nil, refuse(ReasonKilled, "")
	}
	return res, nil
}

func clone(t *Task) Task {
	c := *t
	c.Inputs, c.AllowedRegions = slices.Clone(t.Inputs), slices.Clone(t.AllowedRegions)
	for i, in := range c.Inputs {
		if in.Picture != nil {
			p := *in.Picture
			c.Inputs[i].Picture = &p
		}
	}
	return c
}

// check holds a task to the rules, in the order: is it a task; may it travel there; is it within the limits.
func (g *Gate) check(q *Question) error {
	t, l := &q.Task, g.config.Limits
	version := t.Version
	switch {
	case version == "" || len(version) > maxVersion || !utf8.ValidString(version) || slices.ContainsFunc([]rune(version), unicode.IsControl):
		return refuse(ReasonSchema, "version")
	case len(t.Inputs) == 0:
		return refuse(ReasonSchema, "inputs")
	case t.MaxOutputTokens == 0:
		return refuse(ReasonSchema, "max_output_tokens")
	case t.AllowedReach < ReachMachine || t.AllowedReach > ReachHosted:
		return refuse(ReasonSchema, "allowed_reach")
	}
	if g.config.Reach > t.AllowedReach {
		return refuse(ReasonReach, "allowed_reach")
	}
	if g.config.Reach == ReachHosted && len(t.AllowedRegions) > 0 {
		outside := func(r string) bool { return !slices.Contains(t.AllowedRegions, r) }
		if len(g.config.Regions) == 0 || slices.ContainsFunc(g.config.Regions, outside) {
			return refuse(ReasonReach, "allowed_regions")
		}
	}
	if len(t.Inputs) > maxInputs {
		return refuse(ReasonBound, "inputs")
	}
	if t.MaxOutputTokens > l.OutputTokens {
		return refuse(ReasonBound, "max_output_tokens")
	}
	text := uint64(len(t.Instructions)) + uint64(len(t.Schema))
	var pictures uint32
	for _, in := range t.Inputs {
		p := in.Picture
		if p == nil {
			if in.Text == "" {
				return refuse(ReasonSchema, "inputs.text")
			}
			text += uint64(len(in.Text))
			continue
		}
		switch {
		case in.Text != "":
			return refuse(ReasonSchema, "inputs")
		case p.MediaType == "":
			return refuse(ReasonSchema, "picture.media_type")
		case !g.config.Pictures || !slices.Contains(picture.Types(), p.MediaType):
			return refuse(ReasonKind, "picture.media_type")
		case p.Size == 0:
			return refuse(ReasonKind, "picture.size")
		case p.Size > l.PictureBytes:
			return refuse(ReasonBound, "picture.size")
		}
		if pictures++; pictures > l.Pictures {
			return refuse(ReasonBound, "inputs")
		}
	}
	if text > l.TextBytes {
		return refuse(ReasonBound, "task")
	}
	if s := t.Schema; s != "" {
		schema, err := ParseSchema(s)
		if err != nil {
			return refuse(ReasonSchema, "schema")
		}
		q.Schema = schema
	}
	return nil
}

// receive reads the chunks and prepares each picture as soon as it is whole, so that at most one is held as it came. spent counts
// the time of that work.
func (g *Gate) receive(ctx context.Context, chunks Chunks, q *Question, wall time.Duration, spent *time.Duration) error {
	l := g.config.Limits
	side := l.SendPixelsSide
	if s := q.Task.PictureSide; s != 0 && s < side {
		side = s
	}
	rules := picture.Rules{Bytes: l.PictureBytes, Pixels: l.PicturePixels, Side: side, SentBytes: g.config.SentPictureBytes}

	var waiting []int // the indexes of the pictures still to come
	for i, in := range q.Task.Inputs {
		if in.Picture != nil {
			waiting = append(waiting, i)
			q.Parts = append(q.Parts, Part{})
		} else {
			q.Parts = append(q.Parts, Part{Text: in.Text})
		}
	}
	var held []byte
	for chunks.Receive() {
		chunk, ok := chunks.Chunk()
		if !ok {
			return refuse(ReasonSchema, "content")
		}
		for b := chunk; len(b) > 0; {
			if len(waiting) == 0 {
				return refuse(ReasonSchema, "chunk")
			}
			i := waiting[0]
			announced := q.Task.Inputs[i].Picture
			n := int(min(uint64(len(b)), announced.Size-uint64(len(held)))) //nolint:gosec // at most len(b)
			held, b = append(held, b[:n]...), b[n:]
			if uint64(len(held)) < announced.Size {
				continue
			}
			start := time.Now()
			pctx, cancel := context.WithTimeout(ctx, max(wall-*spent, 0))
			p, err := picture.Prepare(pctx, held, announced.MediaType, rules)
			cancel()
			*spent += time.Since(start)
			switch {
			case ctx.Err() != nil:
				return gone(ctx)
			case errors.Is(err, picture.ErrKind):
				return refuse(ReasonKind, "picture")
			case errors.Is(err, picture.ErrBroken):
				return refuse(ReasonBroken, "picture")
			case errors.Is(err, picture.ErrBound):
				return refuse(ReasonBound, "picture")
			case errors.Is(err, context.DeadlineExceeded):
				return refuse(ReasonSlow, "")
			case err != nil:
				return refuse(ReasonKilled, "")
			}
			q.Parts[i].Picture = &p
			if p.Shrunk() {
				q.Shrunk = append(q.Shrunk, Shrunk{Input: i, Width: p.Width, Height: p.Height, SentWidth: p.SentWidth, SentHeight: p.SentHeight})
			}
			held, waiting = nil, waiting[1:]
		}
	}
	if err := StreamError(ctx, chunks.Err()); err != nil {
		return err
	}
	if len(waiting) != 0 {
		return refuse(ReasonSchema, "chunk")
	}
	return nil
}

// StreamError is the error of a request stream that gave no more messages, from the stream's own: nil for its clean end.
func StreamError(ctx context.Context, err error) error {
	if connect.CodeOf(err) == connect.CodeDeadlineExceeded {
		return connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)
	}
	if ctx.Err() != nil {
		return gone(ctx)
	}
	return err
}

// gone is the answer to a caller that is gone, with no reason.
func gone(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)
	}
	return connect.NewError(connect.CodeCanceled, context.Canceled)
}
