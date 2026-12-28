package embed

import (
	"context"
	"errors"
	"io"

	"connectrpc.com/connect"

	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
	"atoom.id/embed/gen/atoom/embed/v1alpha1/embedv1alpha1connect"
	"atoom.id/model"
)

// ReadError is a failure of the host's own reader, or a picture of another size than announced, so the call was cancelled. It
// says nothing about the driver.
type ReadError = model.ReadError

// ErrSize says that the reader held fewer or more bytes than the source's size.
var ErrSize = model.ErrSize

// SendPicture embeds one picture: the source, then the src.Size bytes of r in chunks. r is read to its end before the request is
// closed, so a reader that hashes and returns an error at its end, instead of io.EOF, on a digest that is not the expected one
// cancels the call.
//
// An error of r, or a size that is not src.Size, cancels the call and comes back as a *[ReadError]. Every other error is the
// call's: sort it with [Classify], and count its [AttemptOf] against the money limit. SendPicture sends once; it never retries.
//
// A deadline or a cancellation of ctx ends the call: SendPicture looks at ctx before each read. One Read that blocks cannot be
// interrupted.
func SendPicture(ctx context.Context, client embedv1alpha1connect.EmbedServiceClient, src *embedv1alpha1.Source, r io.Reader) (*embedv1alpha1.EmbedPictureResponse, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream := client.EmbedPicture(ctx)
	finish := func() (*embedv1alpha1.EmbedPictureResponse, error) {
		res, err := stream.CloseAndReceive()
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}
	// early takes the answer of a driver that answered before it had the whole picture. A refusal is one, and so is an item that
	// is refused; a vector is none.
	early := func() (*embedv1alpha1.EmbedPictureResponse, error) {
		res, err := finish()
		if err != nil || res.GetItem().GetRefused() != "" {
			return res, err
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("embed: the driver answered before it had the whole picture"))
	}

	if err := stream.Send(&embedv1alpha1.EmbedPictureRequest{Content: &embedv1alpha1.EmbedPictureRequest_Source{Source: src}}); err != nil {
		return early()
	}
	err := model.SendChunks(ctx, []uint64{src.GetSize()}, []io.Reader{r}, func(b []byte) error {
		return stream.Send(&embedv1alpha1.EmbedPictureRequest{Content: &embedv1alpha1.EmbedPictureRequest_Chunk{Chunk: b}})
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
