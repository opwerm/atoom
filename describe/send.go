package describe

import (
	"context"
	"errors"
	"io"

	"connectrpc.com/connect"

	describev1alpha1 "atoom.id/describe/gen/atoom/describe/v1alpha1"
	"atoom.id/describe/gen/atoom/describe/v1alpha1/describev1alpha1connect"
	"atoom.id/model"
)

// ReadError is a failure of the host's own reader, or a picture of another size than announced, so the call was cancelled. It
// says nothing about the driver.
type ReadError = model.ReadError

// ErrSize says that the reader held fewer or more bytes than the source's size.
var ErrSize = model.ErrSize

// Send describes one picture: the source, then the src.Size bytes of r in chunks. r is read to its end before the request is
// closed, so a reader that hashes and returns an error at its end, instead of io.EOF, on a digest that is not the expected one
// cancels the call.
//
// An error of r, or a size that is not src.Size, cancels the call and comes back as a *[ReadError]. Every other error is the
// call's: sort it with [Classify], and count its [AttemptOf] against the money limit. Send sends once; it never retries.
//
// A deadline or a cancellation of ctx ends the call: Send looks at ctx before each read. One Read that blocks cannot be
// interrupted.
func Send(ctx context.Context, client describev1alpha1connect.DescribeServiceClient, src *describev1alpha1.Source, r io.Reader) (*describev1alpha1.DescribeResponse, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream := client.Describe(ctx)
	finish := func() (*describev1alpha1.DescribeResponse, error) {
		res, err := stream.CloseAndReceive()
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}
	// early takes the answer of a driver that answered before it had the whole picture. A refusal is one; a success is none.
	early := func() (*describev1alpha1.DescribeResponse, error) {
		if _, err := finish(); err != nil {
			return nil, err
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("describe: the driver answered before it had the whole picture"))
	}

	if err := stream.Send(&describev1alpha1.DescribeRequest{Content: &describev1alpha1.DescribeRequest_Source{Source: src}}); err != nil {
		return early()
	}
	err := model.SendChunks(ctx, []uint64{src.GetSize()}, []io.Reader{r}, func(b []byte) error {
		return stream.Send(&describev1alpha1.DescribeRequest{Content: &describev1alpha1.DescribeRequest_Chunk{Chunk: b}})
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
