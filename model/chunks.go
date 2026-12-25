package model

import (
	"context"
	"errors"
	"fmt"
	"io"
)

// ChunkBytes is the size of the chunks [SendChunks] makes: below the 4 MiB a server reads of one message.
const ChunkBytes = 1 << 20

// maxEmptyReads is how often in a row a reader may give no byte and no error.
const maxEmptyReads = 100

// ErrSize says that a reader held fewer or more bytes than the size of its input.
var ErrSize = errors.New("model: an input is not of the size it was said to be")

// ErrStopped says that the driver no longer takes the request: the answer of the call says why.
var ErrStopped = errors.New("model: the driver stopped taking the request")

// ReadError is a failure of the host's own reader. It says nothing about the driver.
type ReadError struct{ Err error }

func (e *ReadError) Error() string { return fmt.Sprintf("model: read an input: %v", e.Err) }

// Unwrap returns the reader's error, or [ErrSize].
func (e *ReadError) Unwrap() error { return e.Err }

// SendChunks reads srcs, one after another, each of the size at its place in sizes, and gives their bytes to send, for a host's
// side of a port. Each reader is read to its end before SendChunks returns, so a reader that hashes and returns an error at its
// end, instead of io.EOF, on a digest that is not the expected one is heard.
//
// On a *[ReadError], or when ctx ends, the caller cancels the call and does not close the request: a close could end it cleanly
// before the cancellation is seen, and the driver would ask the model about bytes the host does not trust. On [ErrStopped], which
// is what an error of send becomes, the caller takes the answer of the call. A buffer given to send is used again after it.
//
// SendChunks looks at ctx before each read. One Read that blocks cannot be interrupted.
func SendChunks(ctx context.Context, sizes []uint64, srcs []io.Reader, send func([]byte) error) error {
	if len(sizes) != len(srcs) {
		return &ReadError{Err: errors.New("an input of the task has no reader")}
	}
	var buf []byte
	for i, src := range srcs {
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
					return gone(ctx)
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
				return &ReadError{Err: readErr}
			}
			if uint64(n) > left {
				return &ReadError{Err: ErrSize}
			}
			left -= uint64(n)
			if n > 0 {
				if err := send(want[:n]); err != nil {
					return ErrStopped
				}
			}
		}
		if left > 0 {
			return &ReadError{Err: ErrSize}
		}
	}
	return nil
}
