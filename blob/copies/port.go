package copies

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"connectrpc.com/connect"

	blobv1alpha1 "atoom.id/blob/gen/atoom/blob/v1alpha1"
	"atoom.id/blob/gen/atoom/blob/v1alpha1/blobv1alpha1connect"
	"atoom.id/common/refusal"
)

// Port is a store behind the file port, a driver of it: on a socket, or mounted in this process. A message of the port holds a whole
// file, so a file is held in memory while it is sent or read, and one over the message limit of the other end cannot be copied.
func Port(client blobv1alpha1connect.BlobServiceClient) Store { return port{client} }

// Receiver is a receiver (atoom.id/blob/receiver) behind the file port: it takes files and compares them by itself, and cannot be
// read. The library beside it reads its directory ([Dir]) and sets the date of the reading.
func Receiver(client blobv1alpha1connect.BlobServiceClient) Store { return receiver{port{client}} }

type port struct {
	c blobv1alpha1connect.BlobServiceClient
}

// is says whether err is the refusal of that code and reason.
func is(err error, code connect.Code, reason string) bool {
	got, ok := refusal.Reason(err)
	return ok && got == reason && connect.CodeOf(err) == code
}

// create sends the file and returns the bytes it sent and the tag of the answer.
func (p port) create(ctx context.Context, name string, size int64, r io.Reader) (data []byte, tag string, err error) {
	// One byte over the size, so that a reader that holds more is seen to; a reader of the library fails before that.
	data, err = io.ReadAll(io.LimitReader(r, size+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) != size {
		return nil, "", fmt.Errorf("copies: %d bytes were to be written, and there are others", size)
	}
	res, err := p.c.Create(ctx, connect.NewRequest(&blobv1alpha1.CreateRequest{Path: name, Data: data}))
	switch {
	case err == nil:
		return data, res.Msg.GetEtag(), nil
	case is(err, connect.CodeAlreadyExists, "taken"):
		return data, "", ErrTaken
	case is(err, connect.CodeFailedPrecondition, "differs"):
		return data, "", ErrDiffers
	case is(err, connect.CodePermissionDenied, "rule"):
		return data, "", errors.Join(ErrReadOnly, err)
	default:
		return data, "", err
	}
}

func (p port) Create(ctx context.Context, name string, size int64, r io.Reader) error {
	_, _, err := p.create(ctx, name, size, r)
	return err
}

func (p port) Open(ctx context.Context, name string) (io.ReadCloser, error) {
	res, err := p.c.Get(ctx, connect.NewRequest(&blobv1alpha1.BlobGetRequest{Path: name}))
	switch {
	case is(err, connect.CodeNotFound, "absent"):
		return nil, ErrAbsent
	case err != nil:
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(res.Msg.GetData())), nil
}

func (p port) List(ctx context.Context, yield func(string) error) error {
	token := ""
	for {
		res, err := p.c.List(ctx, connect.NewRequest(&blobv1alpha1.BlobListRequest{PageToken: token}))
		if err != nil {
			return err
		}
		for _, name := range res.Msg.GetPaths() {
			if err := yield(name); err != nil {
				return err
			}
		}
		next := res.Msg.GetNextPageToken()
		switch next {
		case "":
			return nil
		case token:
			return errors.New("copies: the store answered the same page token twice")
		}
		token = next
	}
}

type receiver struct{ port }

func (p receiver) Create(ctx context.Context, name string, size int64, r io.Reader) error {
	data, tag, err := p.create(ctx, name, size, r)
	switch {
	case errors.Is(err, ErrTaken):
		return ErrThere // the receiver compared: taken is the same bytes, and other bytes are differs
	case err != nil:
		return err
	}
	if sum := sha512.Sum384(data); tag != hex.EncodeToString(sum[:]) {
		return errors.New("copies: the receiver answered the tag of other bytes")
	}
	return nil
}

func (receiver) Open(context.Context, string) (io.ReadCloser, error) { return nil, ErrAddOnly }

func (receiver) List(context.Context, func(string) error) error { return ErrAddOnly }
