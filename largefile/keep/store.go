package keep

import (
	"context"
	"errors"
	"io"

	"connectrpc.com/connect"

	"atoom.id/blob/copies"
	"atoom.id/largefile"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
)

// Store is a store of blob/copies behind the large file port, a driver of it: on a socket, or mounted in this process. It holds one
// chunk of a file in memory. A break starts a file again, and a file is at most what one Create of the driver takes: a
// copies.File has no piece hashes. A [Keeper] and [Upload], which have them, send in pieces.
func Store(c largefile.Client) copies.Store { return store{c} }

type store struct{ c largefile.Client }

// Create streams the file. The driver checks the bytes against the size and the hash of f, and never replaces.
func (s store) Create(ctx context.Context, f copies.File, r io.Reader) error {
	err := largefile.Put(ctx, s.c, largefile.File{Path: f.Name, Size: f.Size, SHA256: f.SHA256}, r)
	switch {
	case largefile.Refused(err, "taken"):
		return copies.ErrTaken
	case largefile.Refused(err, "rule"):
		return errors.Join(copies.ErrReadOnly, err)
	}
	return err
}

// Open reads the file as a stream.
func (s store) Open(ctx context.Context, name string) (io.ReadCloser, error) {
	r, _, err := largefile.Open(ctx, s.c, name, 0, 0)
	if largefile.Refused(err, "absent") {
		return nil, copies.ErrAbsent
	}
	return r, err
}

// Find says whether the store holds a name, without reading it.
func (s store) Find(ctx context.Context, name string) (copies.Entry, error) {
	res, err := s.c.Stat(ctx, connect.NewRequest(&largefilev1alpha1.StatRequest{Path: name}))
	switch {
	case largefile.Refused(err, "absent"):
		return copies.Entry{}, copies.ErrAbsent
	case err != nil:
		return copies.Entry{}, err
	}
	return copies.Entry{Name: name, Size: int64(res.Msg.GetSize())}, nil //nolint:gosec // a size
}

// List answers one page of everything the store holds, with sizes.
func (s store) List(ctx context.Context, token string) ([]copies.Entry, string, error) {
	res, err := s.c.List(ctx, connect.NewRequest(&largefilev1alpha1.ListRequest{PageToken: token}))
	if err != nil {
		return nil, "", err
	}
	page := make([]copies.Entry, 0, len(res.Msg.GetFiles()))
	for _, e := range res.Msg.GetFiles() {
		page = append(page, copies.Entry{Name: e.GetPath(), Size: int64(e.GetSize())}) //nolint:gosec // a size
	}
	return page, res.Msg.GetNextPageToken(), nil
}
