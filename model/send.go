package model

import (
	"context"
	"errors"
	"fmt"
	"io"

	"connectrpc.com/connect"

	modelv1alpha1 "atoom.id/model/gen/atoom/model/v1alpha1"
	"atoom.id/model/gen/atoom/model/v1alpha1/modelv1alpha1connect"
)

// ChunkBytes is the size of the chunks [Send] makes: below the 4 MiB a server reads of one message.
const ChunkBytes = 1 << 20

// maxEmptyReads is how often in a row a reader may give no byte and no error.
const maxEmptyReads = 100

// Request is one question of a host. Make it with [NewRequest] and add the material in order. The other fields of the task (the
// schema, the picture side, the regions) are set on Task.
type Request struct {
	Task     *modelv1alpha1.Task
	pictures []io.Reader
}

// NewRequest starts a question: the host's instructions and their version, the token limit and how far the input may travel.
// Instructions are the host's own words; never put text of a file or a picture into them.
func NewRequest(instructions, version string, maxOutputTokens uint32, allowed modelv1alpha1.Reach) *Request {
	return &Request{Task: &modelv1alpha1.Task{
		Instructions:    &modelv1alpha1.Instructions{Text: instructions, Version: version},
		MaxOutputTokens: maxOutputTokens,
		AllowedReach:    allowed,
	}}
}

// Text adds a text of the material.
func (r *Request) Text(s string) *Request {
	r.Task.Inputs = append(r.Task.Inputs, &modelv1alpha1.Input{Content: &modelv1alpha1.Input_Text{Text: s}})
	return r
}

// Picture adds a picture of size bytes that src gives. src is read by [Send], once.
func (r *Request) Picture(mediaType string, size uint64, src io.Reader) *Request {
	r.Task.Inputs = append(r.Task.Inputs, &modelv1alpha1.Input{Content: &modelv1alpha1.Input_Picture{
		Picture: &modelv1alpha1.Picture{Size: size, MediaType: mediaType},
	}})
	r.pictures = append(r.pictures, src)
	return r
}

// ErrSize says that a reader held fewer or more bytes than its picture's size.
var ErrSize = errors.New("model: a picture is not of the size it was said to be")

// ReadError is a failure of the host's own reader, so the call was cancelled. It says nothing about the driver.
type ReadError struct{ Err error }

func (e *ReadError) Error() string { return fmt.Sprintf("model: read a picture: %v", e.Err) }

// Unwrap returns the reader's error, or [ErrSize].
func (e *ReadError) Unwrap() error { return e.Err }

// Send asks one question: the task, then the bytes of its pictures. Each reader is read to its end before the request is closed, so
// a reader that hashes and returns an error at its end, instead of io.EOF, on a digest that is not the expected one cancels the call.
//
// An error of a reader, or a size that is not the one announced, cancels the call and comes back as a *[ReadError]. Every other
// error is the call's: sort it with [Classify], and count its [AttemptOf] against the money limit. Send sends once; it never
// retries.
//
// A deadline or a cancellation of ctx ends the call: Send looks at ctx before each read. One Read that blocks cannot be
// interrupted.
func Send(ctx context.Context, client modelv1alpha1connect.ModelServiceClient, r *Request) (*modelv1alpha1.GenerateResponse, error) {
	var sizes []uint64
	for _, in := range r.Task.GetInputs() {
		if p := in.GetPicture(); p != nil {
			sizes = append(sizes, p.GetSize())
		}
	}
	if len(sizes) != len(r.pictures) {
		return nil, &ReadError{Err: errors.New("a picture of the task has no reader: add pictures with Request.Picture")}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream := client.Generate(ctx)
	finish := func() (*modelv1alpha1.GenerateResponse, error) {
		res, err := stream.CloseAndReceive()
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}
	// early takes the answer of a driver that answered before it had the whole request. A refusal is one; a success is none.
	early := func() (*modelv1alpha1.GenerateResponse, error) {
		if _, err := finish(); err != nil {
			return nil, err
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("model: the driver answered before it had the whole request"))
	}
	// abandon cancels and does not close the request: a close could end it cleanly before the cancellation is seen, and the driver
	// would ask the model about a picture the host does not trust.
	abandon := func(err error) (*modelv1alpha1.GenerateResponse, error) {
		cancel()
		return nil, &ReadError{Err: err}
	}

	if err := stream.Send(&modelv1alpha1.GenerateRequest{Content: &modelv1alpha1.GenerateRequest_Task{Task: r.Task}}); err != nil {
		return early()
	}
	var buf []byte
	for i, src := range r.pictures {
		if buf == nil {
			buf = make([]byte, ChunkBytes)
		}
		left := sizes[i]
		var readErr error
		empty := 0
		// The loop goes on until the reader says it is at its end: once left is 0, one more byte is an error.
		for readErr == nil {
			want := buf[:min(uint64(len(buf)), max(left, 1))]
			n := 0
			for n < len(want) && readErr == nil {
				if ctx.Err() != nil {
					cancel()
					return nil, gone(ctx)
				}
				var m int
				m, readErr = src.Read(want[n:])
				n += m
				switch {
				case m > 0 || readErr != nil:
					empty = 0
				default:
					if empty++; empty >= maxEmptyReads {
						readErr = io.ErrNoProgress
					}
				}
			}
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				return abandon(readErr)
			}
			if uint64(n) > left {
				return abandon(ErrSize)
			}
			left -= uint64(n)
			if n > 0 {
				if err := stream.Send(&modelv1alpha1.GenerateRequest{Content: &modelv1alpha1.GenerateRequest_Chunk{Chunk: want[:n]}}); err != nil {
					return early()
				}
			}
		}
		if left > 0 {
			return abandon(ErrSize)
		}
	}
	return finish()
}
