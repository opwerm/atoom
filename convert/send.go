package convert

import (
	"context"
	"errors"
	"fmt"
	"io"

	"connectrpc.com/connect"

	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
)

// ChunkBytes is the size of the chunks [Send] makes: below the 4 MiB a server reads of one message.
const ChunkBytes = 1 << 20

// MaxTextBytes is the most text_bytes a driver may be started with.
const MaxTextBytes = 16 << 20

// defaultReadBytes is the read limit of the clients that have one, such as the Rust client of connectrpc.
const defaultReadBytes = 4 << 20

// answerBytes is the room for what an answer holds besides its pieces: the extent, the engine and the build.
const answerBytes = 64 << 10

// ClientReadLimit is the least read limit a client needs for the answers of a driver with these text_bytes: twice text_bytes, for
// the framing and a JSON codec, and 64 KiB more, and never below 4 MiB. A Go client has no limit unless it sets one
// (connect.WithReadMaxBytes).
func ClientReadLimit(textBytes uint64) int {
	return int(max(defaultReadBytes, 2*min(textBytes, MaxTextBytes)+answerBytes))
}

// maxEmptyReads is how often in a row a reader may give no byte and no error.
const maxEmptyReads = 100

// ErrSize says that the reader held fewer or more bytes than the source's size.
var ErrSize = errors.New("convert: the file is not of the size it was said to be")

// ErrFirstPage says that the driver did not read from the Source.first_page asked: it does not know the field, and its answer, which
// [Send] does not give back, is of the pages from 1. It blames no file; the host uses another driver or converts from page 1.
var ErrFirstPage = errors.New("convert: the driver did not read from the first page asked")

// ReadError is a failure of the host's own reader, so the call was cancelled. It says nothing about the driver.
type ReadError struct{ Err error }

func (e *ReadError) Error() string { return fmt.Sprintf("convert: read the file: %v", e.Err) }

// Unwrap returns the reader's error, or [ErrSize].
func (e *ReadError) Unwrap() error { return e.Err }

// Send converts one file: the source, then the src.Size bytes of r in chunks. r is read to its end before the request is closed, so a
// reader that hashes and returns an error at its end, instead of io.EOF, on a digest that is not the expected one cancels the call.
//
// An error of r, or a size that is not src.Size, cancels the call and comes back as a *[ReadError]; so does a reader that keeps
// giving no byte and no error (io.ErrNoProgress). Every other error is the call's: sort it with [Classify].
//
// A deadline or a cancellation of ctx ends the call: Send looks at ctx before each read. One Read that blocks cannot be interrupted,
// and Send returns only when it does; a host whose reader can block gives it a deadline of its own, or closes it when ctx ends.
//
// With a src.FirstPage above 1, an answer whose extent.first_page is not it is [ErrFirstPage]: a host never takes the pages from 1
// for those it asked for.
func Send(ctx context.Context, client convertv1alpha1connect.ConvertServiceClient, src *convertv1alpha1.Source, r io.Reader) (*convertv1alpha1.ConvertResponse, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	res, err := send(ctx, cancel, client.Convert(ctx),
		&convertv1alpha1.ConvertRequest{Content: &convertv1alpha1.ConvertRequest_Source{Source: src}},
		func(b []byte) *convertv1alpha1.ConvertRequest {
			return &convertv1alpha1.ConvertRequest{Content: &convertv1alpha1.ConvertRequest_Chunk{Chunk: b}}
		}, src.GetSize(), r)
	if err == nil && src.GetFirstPage() > 1 && res.GetExtent().GetFirstPage() != src.GetFirstPage() {
		return nil, ErrFirstPage
	}
	return res, err
}

// outgoing is the stream of a call that takes a file, as a client has it.
type outgoing[Req, Res any] interface {
	Send(*Req) error
	CloseAndReceive() (*connect.Response[Res], error)
}

// send sends first and then the size bytes of r as chunks, under the rules of [Send]. cancel ends ctx, the context of the stream.
func send[Req, Res any](ctx context.Context, cancel context.CancelFunc, stream outgoing[Req, Res], first *Req, chunk func([]byte) *Req, size uint64, r io.Reader) (*Res, error) {
	// finish closes the request and takes the answer. A failed Send has no more to say than the answer does.
	finish := func() (*Res, error) {
		res, err := stream.CloseAndReceive()
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}
	// early takes the answer of a driver that answered before it had the whole file. A refusal is one; a success is none, because the
	// reader was not read to its end.
	early := func() (*Res, error) {
		if _, err := finish(); err != nil {
			return nil, err
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("convert: the driver answered before it had the whole file"))
	}
	// abandon gives the call up. It cancels and does not close the request: a close that came before the transport saw the
	// cancellation would end the request cleanly, and the driver would convert a file the host does not trust. The cancellation
	// releases the call.
	abandon := func(err error) (*Res, error) {
		cancel()
		return nil, &ReadError{Err: err}
	}

	if err := stream.Send(first); err != nil {
		return early()
	}
	buf := make([]byte, min(uint64(ChunkBytes), max(size, 1)))
	left := size
	var readErr error
	empty := 0
	read := func(p []byte) (n int, err error) {
		n, err = r.Read(p)
		switch {
		case n > 0 || err != nil:
			empty = 0
		default:
			if empty++; empty >= maxEmptyReads {
				err = io.ErrNoProgress
			}
		}
		return n, err
	}
	for left > 0 && readErr == nil {
		want := buf[:min(uint64(len(buf)), left)]
		n := 0
		for n < len(want) && readErr == nil {
			if ctx.Err() != nil {
				cancel()
				return nil, gone(ctx)
			}
			var m int
			m, readErr = read(want[n:])
			n += m
		}
		left -= uint64(n)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return abandon(readErr)
		}
		if n > 0 {
			if err := stream.Send(chunk(want[:n])); err != nil {
				return early()
			}
		}
	}
	if left > 0 {
		return abandon(ErrSize)
	}
	// The end of the reader: nothing more, and no error of a reader that judges what it read.
	var extra [1]byte
	for readErr == nil {
		if ctx.Err() != nil {
			cancel()
			return nil, gone(ctx)
		}
		var n int
		n, readErr = read(extra[:])
		if n > 0 {
			return abandon(ErrSize)
		}
	}
	if !errors.Is(readErr, io.EOF) {
		return abandon(readErr)
	}
	return finish()
}
