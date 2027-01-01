package wrapsfile

// Read notes the SHA-256 of each chunk of the file. A later pass over the same reader gives out no octet of a chunk before the chunk has
// that sum again, so an import writes nothing that Read has not checked, also when the file changes under it.

import (
	"crypto/sha256"
	"errors"
	"hash"
	"io"
)

// chunkLen is the length of a chunk. The sums of a file of 8 GiB take about 1 MiB.
const chunkLen = 256 << 10

// errFileChanged is a later pass that finds other octets than Read did.
var errFileChanged = &Refusal{Reason: ReasonSum}

// recorder reads and notes the sums of the chunks.
type recorder struct {
	r    io.Reader
	h    hash.Hash
	n    int
	sums [][sha256.Size]byte
}

func newRecorder(r io.Reader) *recorder { return &recorder{r: r, h: sha256.New()} }

func (c *recorder) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	for b := p[:n]; len(b) > 0; {
		k := min(len(b), chunkLen-c.n)
		c.h.Write(b[:k])
		c.n += k
		b = b[k:]
		if c.n == chunkLen {
			c.close()
		}
	}
	return n, err
}

func (c *recorder) close() {
	c.sums = append(c.sums, [sha256.Size]byte(c.h.Sum(nil)))
	c.h.Reset()
	c.n = 0
}

// done returns the sums, the last chunk included, once the whole file was read.
func (c *recorder) done() [][sha256.Size]byte {
	if c.n > 0 {
		c.close()
	}
	return c.sums
}

// verified reads a file again and holds each chunk to its sum before it gives any of it.
type verified struct {
	r    io.Reader
	sums [][sha256.Size]byte
	buf  []byte
	rest []byte
}

func (v *verified) Read(p []byte) (int, error) {
	if len(v.rest) == 0 {
		n, err := io.ReadFull(v.r, v.buf)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return 0, err
		}
		switch {
		case n == 0 && len(v.sums) == 0:
			return 0, io.EOF
		case n == 0 || len(v.sums) == 0 || sha256.Sum256(v.buf[:n]) != v.sums[0]:
			return 0, errFileChanged
		}
		v.sums, v.rest = v.sums[1:], v.buf[:n]
	}
	n := copy(p, v.rest)
	v.rest = v.rest[n:]
	return n, nil
}
