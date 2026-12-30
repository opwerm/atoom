package keep

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"time"

	"connectrpc.com/connect"

	"atoom.id/largefile"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
)

// defaultStall is how long an upload or a comparison may go on with no byte moving when nothing else says: that of blob/copies.
// The last step of a driver, after the last byte, is bounded by it too, and it hashes and syncs the whole file.
const defaultStall = 5 * time.Minute

var errStall = fmt.Errorf("keep: no byte moved for the idle time: %w", context.DeadlineExceeded)

// Upload sends the file that open reads to a store, and succeeds when the store holds exactly those bytes. A name that is taken is no
// answer: the copy is read to its end and compared, unless the store says which SHA-256 it has checked itself. Other bytes are
// [ErrDiffers], and nothing is changed. After any other error nothing is known, and the next try puts the file or hears that the
// name is taken. open may be called again after it, so it reads the file from its start each time. A store that moves no byte for
// five minutes has failed; the whole upload has no largest time here.
//
// A file that is too large for one Create of the store, and with [Resume] every file of two pieces or more, goes in pieces over an
// upload that can go on after a break, where the store has one. At its Commit a store may read the whole file, so it has the time
// for that too, at 10 MiB a second.
func Upload(ctx context.Context, client largefile.Client, f File, open func() (io.ReadCloser, error), opts ...UploadOption) error {
	var how sending
	for _, o := range opts {
		o(&how)
	}
	return upload(ctx, client, f, open, defaultStall, nil, how)
}

// upload is [Upload] with an idle time, and a pace for the bytes that go to the store and come from it; nil has none.
func upload(ctx context.Context, client largefile.Client, f File, open func() (io.ReadCloser, error), idle time.Duration, p *pace, how sending) error {
	cctx, cancel := context.WithTimeout(ctx, idle)
	pieces, err := how.inPieces(cctx, client, f)
	cancel()
	if err != nil {
		return fmt.Errorf("keep: upload: %w", err)
	}
	r, err := open()
	if err != nil {
		return fmt.Errorf("keep: the file to upload: %w", err)
	}
	defer func() { _ = r.Close() }()
	s := newStall(ctx, idle)
	defer s.stop()
	if pieces {
		err = how.send(s.ctx, client, f, s.reader(p.reader(s.ctx, r)), func() { s.timer.Reset(commitTime(idle, f.Size)) })
	} else {
		err = largefile.Put(s.ctx, client, f.File(f.Path), s.reader(p.reader(s.ctx, r)))
	}
	switch {
	case err == nil:
		return nil
	case largefile.Refused(err, "taken"):
		return compare(ctx, client, f, idle, p)
	}
	return fmt.Errorf("keep: upload: %w", s.why(err))
}

// compare says whether the copy under the name is the file: nil, or [ErrDiffers], or why that is not known.
func compare(ctx context.Context, client largefile.Client, f File, idle time.Duration, p *pace) error {
	s := newStall(ctx, idle)
	defer s.stop()
	res, err := client.Stat(s.ctx, connect.NewRequest(&largefilev1alpha1.StatRequest{Path: f.Path}))
	if err != nil {
		return fmt.Errorf("keep: the name is taken: %w", s.why(err))
	}
	// A hash that the store has checked itself needs no reading.
	if sum := res.Msg.GetSha256(); len(sum) == sha256.Size {
		if int64(res.Msg.GetSize()) != f.Size || [32]byte(sum) != f.SHA256 { //nolint:gosec // a size
			return ErrDiffers
		}
		return nil
	}
	s.moved()
	r, _, err := largefile.Open(s.ctx, client, f.Path, 0, 0)
	if err != nil {
		return fmt.Errorf("keep: the name is taken: %w", s.why(err))
	}
	defer func() { _ = r.Close() }()
	ok, err := right(s.reader(p.reader(s.ctx, r)), f.Size, f.SHA256)
	switch {
	case err != nil:
		return fmt.Errorf("keep: the name is taken, and its copy was not read: %w", s.why(err))
	case !ok:
		return ErrDiffers
	}
	return nil
}

// right reads r to its end and says whether it has that size and that SHA-256. It stops one byte past the size.
func right(r io.Reader, size int64, sum [32]byte) (bool, error) {
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(r, size+1))
	if err != nil {
		return false, err
	}
	return n == size && [32]byte(h.Sum(nil)) == sum, nil
}

// stall ends a call when no byte has moved for the idle time.
type stall struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	idle   time.Duration
	timer  *time.Timer
}

func newStall(ctx context.Context, idle time.Duration) *stall {
	ctx, cancel := context.WithCancelCause(ctx)
	return &stall{ctx: ctx, cancel: cancel, idle: idle, timer: time.AfterFunc(idle, func() { cancel(errStall) })}
}

func (s *stall) moved() { s.timer.Reset(s.idle) }

func (s *stall) stop() {
	s.timer.Stop()
	s.cancel(nil)
}

// why adds to err that the call was ended for standing still, when it was.
func (s *stall) why(err error) error {
	if errors.Is(context.Cause(s.ctx), errStall) {
		return errors.Join(errStall, err)
	}
	return err
}

func (s *stall) reader(r io.Reader) io.Reader { return &moving{r, s} }

type moving struct {
	r io.Reader
	s *stall
}

func (m *moving) Read(p []byte) (int, error) {
	n, err := m.r.Read(p)
	if n > 0 {
		m.s.moved()
	}
	return n, err
}
