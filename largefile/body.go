package largefile

import (
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"sync"

	"connectrpc.com/connect"
)

// body is the bytes of one Create as a driver reads them. It holds one message at a time, and it hands out the last of the bytes
// only when the stream has ended with exactly the size and the hash of the header: before that it fails, so a driver that reads to
// the end holds the file that was said, and one that gets an error keeps nothing.
type body struct {
	mu sync.Mutex
	// next gives the next chunk of the stream, and io.EOF at its end.
	next    func() ([]byte, error)
	want    File
	sum     hash.Hash
	n       int64  // the bytes taken from the stream
	pending []byte // taken, checked so far, not yet handed out
	whole   bool   // the stream ended and the file is the one that was said
	err     error  // why the stream is refused or broke; it stays
	closed  bool
}

var errBodyClosed = errors.New("largefile: the call has ended")

func newBody(want File, next func() ([]byte, error)) *body {
	return &body{next: next, want: want, sum: sha256.New()}
}

func digest() error { return refused(connect.CodeInvalidArgument, "digest", "") }

func (b *body) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.closed:
		return 0, errBodyClosed
	case b.err != nil:
		return 0, b.err
	}
	if len(b.pending) == 0 && !b.whole {
		b.fill()
		if b.err != nil {
			return 0, b.err
		}
	}
	n := copy(p, b.pending)
	b.pending = b.pending[n:]
	if len(b.pending) == 0 && b.whole {
		return n, io.EOF
	}
	return n, nil
}

// fill takes the next chunk that has bytes. With the last one it reads the stream to its end first.
func (b *body) fill() {
	for len(b.pending) == 0 && b.n < b.want.Size {
		chunk, err := b.next()
		switch {
		case errors.Is(err, io.EOF):
			b.err = digest() // short
			return
		case err != nil:
			b.err = err
			return
		case int64(len(chunk)) > b.want.Size-b.n:
			b.err = digest() // long
			return
		}
		b.sum.Write(chunk)
		b.n += int64(len(chunk))
		b.pending = chunk
	}
	if b.n == b.want.Size {
		b.finish()
	}
}

// finish reads the stream to its end, where nothing may follow, and compares the hash.
func (b *body) finish() {
	for {
		chunk, err := b.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			b.err, b.pending = err, nil
			return
		}
		if len(chunk) != 0 {
			b.err, b.pending = digest(), nil
			return
		}
	}
	if [32]byte(b.sum.Sum(nil)) != b.want.SHA256 {
		b.err, b.pending = digest(), nil
		return
	}
	b.whole = true
}

// close ends the reading: a driver's client may still hold the body in a goroutine of its own when the call returns. It says
// whether the driver has read the whole file, and why the stream failed, if it did.
func (b *body) close() (read bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	return b.whole && len(b.pending) == 0, b.err
}
