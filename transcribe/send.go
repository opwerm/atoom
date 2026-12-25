package transcribe

import (
	"context"
	"errors"
	"io"

	"connectrpc.com/connect"

	"atoom.id/model"
	transcribev1alpha1 "atoom.id/transcribe/gen/atoom/transcribe/v1alpha1"
	"atoom.id/transcribe/gen/atoom/transcribe/v1alpha1/transcribev1alpha1connect"
)

// defaultReadBytes is the read limit of the clients that have one, such as the Rust client of connectrpc.
const defaultReadBytes = 4 << 20

// answerBytes is the room for what an answer holds besides its segments.
const answerBytes = 64 << 10

// ClientReadLimit is the least read limit a client needs for the answers of a driver with these text_bytes: twice text_bytes, for
// the framing and a JSON codec, and 64 KiB more, and never below 4 MiB. A Go client has no limit unless it sets one
// (connect.WithReadMaxBytes).
func ClientReadLimit(textBytes uint64) int {
	return int(max(defaultReadBytes, 2*min(textBytes, MaxTextBytes)+answerBytes))
}

// ReadError is a failure of the host's own reader, or a recording of another size than announced, so the call was cancelled. It
// says nothing about the driver.
type ReadError = model.ReadError

// ErrSize says that the reader held fewer or more bytes than the source's size.
var ErrSize = model.ErrSize

// Send writes down one recording: the source, then the src.Size bytes of r in chunks. r is read to its end before the request is
// closed, so a reader that hashes and returns an error at its end, instead of io.EOF, on a digest that is not the expected one
// cancels the call.
//
// An error of r, or a size that is not src.Size, cancels the call and comes back as a *[ReadError]. Every other error is the
// call's: sort it with [Classify], and count its [AttemptOf] against the money limit. Send sends once; it never retries.
//
// A deadline or a cancellation of ctx ends the call: Send looks at ctx before each read. One Read that blocks cannot be
// interrupted.
func Send(ctx context.Context, client transcribev1alpha1connect.TranscribeServiceClient, src *transcribev1alpha1.Source, r io.Reader) (*transcribev1alpha1.TranscribeResponse, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream := client.Transcribe(ctx)
	finish := func() (*transcribev1alpha1.TranscribeResponse, error) {
		res, err := stream.CloseAndReceive()
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}
	// early takes the answer of a driver that answered before it had the whole recording. A refusal is one; a success is none.
	early := func() (*transcribev1alpha1.TranscribeResponse, error) {
		if _, err := finish(); err != nil {
			return nil, err
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("transcribe: the driver answered before it had the whole recording"))
	}

	if err := stream.Send(&transcribev1alpha1.TranscribeRequest{Content: &transcribev1alpha1.TranscribeRequest_Source{Source: src}}); err != nil {
		return early()
	}
	err := model.SendChunks(ctx, []uint64{src.GetSize()}, []io.Reader{r}, func(b []byte) error {
		return stream.Send(&transcribev1alpha1.TranscribeRequest{Content: &transcribev1alpha1.TranscribeRequest_Chunk{Chunk: b}})
	})
	switch {
	case errors.Is(err, model.ErrStopped):
		return early()
	case err != nil:
		// The request is not closed: a close could end it cleanly before the cancellation is seen.
		cancel()
		return nil, err
	}
	return finish()
}
