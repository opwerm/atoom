package convert

import (
	"context"
	"errors"
	"fmt"
	"io"

	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
)

// ChunkBytes is the size of the chunks [Send] makes: below the 4 MiB a server reads of one message.
const ChunkBytes = 1 << 20

// MaxTextBytes is the most text_bytes a driver may be started with.
const MaxTextBytes = 16 << 20

// defaultReadBytes is the read limit of the clients that have one, such as the Rust client of connectrpc.
const defaultReadBytes = 4 << 20

// ClientReadLimit is the least read limit a client needs for the answers of a driver with these text_bytes: at least twice
// text_bytes, for the framing and a JSON codec, and never below 4 MiB. A Go client has no limit unless it sets one
// (connect.WithReadMaxBytes).
func ClientReadLimit(textBytes uint64) int {
	return int(max(defaultReadBytes, 2*min(textBytes, MaxTextBytes)))
}

// ErrSize says that the reader held fewer or more bytes than the source's size.
var ErrSize = errors.New("convert: the file is not of the size it was said to be")

// ReadError is a failure of the host's own reader, so the call was cancelled. It says nothing about the driver.
type ReadError struct{ Err error }

func (e *ReadError) Error() string { return fmt.Sprintf("convert: read the file: %v", e.Err) }

// Unwrap returns the reader's error, or [ErrSize].
func (e *ReadError) Unwrap() error { return e.Err }

// Send converts one file: the source, then the src.Size bytes of r in chunks. r is read to its end before the request is closed, so a
// reader that hashes and returns an error at its end, instead of io.EOF, on a digest that is not the expected one cancels the call.
//
// An error of r, or a size that is not src.Size, cancels the call and comes back as a *[ReadError]. Every other error is the call's:
// sort it with [Classify]. A deadline or a cancellation of ctx ends the call.
func Send(ctx context.Context, client convertv1alpha1connect.ConvertServiceClient, src *convertv1alpha1.Source, r io.Reader) (*convertv1alpha1.ConvertResponse, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream := client.Convert(ctx)
	// finish closes the request and takes the answer. A failed Send has no more to say than the answer does.
	finish := func() (*convertv1alpha1.ConvertResponse, error) {
		res, err := stream.CloseAndReceive()
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}
	// abandon gives the call up. It cancels and does not close the request: a close that came before the transport saw the
	// cancellation would end the request cleanly, and the driver would convert a file the host does not trust. The cancellation
	// releases the call.
	abandon := func(err error) (*convertv1alpha1.ConvertResponse, error) {
		cancel()
		return nil, &ReadError{Err: err}
	}

	if err := stream.Send(&convertv1alpha1.ConvertRequest{Content: &convertv1alpha1.ConvertRequest_Source{Source: src}}); err != nil {
		return finish()
	}
	buf := make([]byte, min(uint64(ChunkBytes), max(src.GetSize(), 1)))
	left := src.GetSize()
	var readErr error
	for left > 0 && readErr == nil {
		want := buf[:min(uint64(len(buf)), left)]
		n := 0
		for n < len(want) && readErr == nil {
			var m int
			m, readErr = r.Read(want[n:])
			n += m
		}
		left -= uint64(n)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return abandon(readErr)
		}
		if n > 0 {
			if err := stream.Send(&convertv1alpha1.ConvertRequest{Content: &convertv1alpha1.ConvertRequest_Chunk{Chunk: want[:n]}}); err != nil {
				return finish()
			}
		}
	}
	if left > 0 {
		return abandon(ErrSize)
	}
	// The end of the reader: nothing more, and no error of a reader that judges what it read.
	var extra [1]byte
	for readErr == nil {
		var n int
		n, readErr = r.Read(extra[:])
		if n > 0 {
			return abandon(ErrSize)
		}
	}
	if !errors.Is(readErr, io.EOF) {
		return abandon(readErr)
	}
	return finish()
}
