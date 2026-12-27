package sealedfile

import (
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"filippo.io/age"
)

// Options say what stands in a file and who can open it.
type Options struct {
	// ID is the id of the file, 1 to MaxID octets, readable by everybody. Best is a random one, made new for each sealing.
	ID string
	// Fields are what the host wants to have in a restore without its database. They are encrypted with the content.
	Fields map[string]string
	// Recovery are the keys that open the file without any service. At least one, and each opens it alone. A Service is refused here.
	Recovery []Recipient
	// Readers are everybody else, for example a key service that holds a pair, or a seal block.
	Readers []Recipient
}

// recipients are the recipients as age wants them, the id first.
func (o Options) recipients(ctx context.Context, measure bool) ([]age.Recipient, error) {
	if len(o.ID) == 0 || len(o.ID) > MaxID {
		return nil, fmt.Errorf("%w: an id has 1 to %d octets", ErrOptions, MaxID)
	}
	if len(o.Recovery) == 0 {
		return nil, fmt.Errorf("%w: no recovery key", ErrOptions)
	}
	out := []age.Recipient{idStanza(o.ID)}
	for _, r := range o.Recovery {
		if r.service != nil {
			return nil, fmt.Errorf("%w: a service is no recovery key", ErrOptions)
		}
	}
	for _, r := range slices.Concat(o.Recovery, o.Readers) {
		if err := r.check(); err != nil {
			return nil, err
		}
		out = append(out, wrapper{ctx: ctx, id: o.ID, r: r, measure: measure})
	}
	return out, nil
}

// firstLine is the form, a space, the fields as one JSON object, and a line feed.
func (o Options) firstLine() ([]byte, error) {
	for k, v := range o.Fields {
		if !utf8.ValidString(k) || !utf8.ValidString(v) {
			return nil, fmt.Errorf("%w: a field that is not text", ErrOptions)
		}
	}
	fields := o.Fields
	if fields == nil {
		fields = map[string]string{}
	}
	var b bytes.Buffer
	b.WriteString(Form + " ")
	e := json.NewEncoder(&b) // it ends with a line feed, and the names are in order
	e.SetEscapeHTML(false)
	if err := e.Encode(fields); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOptions, err)
	}
	if b.Len() > MaxFirstLine {
		return nil, fmt.Errorf("%w: the fields make a line of %d octets, more than %d", ErrOptions, b.Len(), MaxFirstLine)
	}
	return b.Bytes(), nil
}

const lastLineSize = 1 + len("end ") + 20 + 1 + 64 + 1

func lastLine(size int64, sum []byte) string {
	return fmt.Sprintf("\nend %020d %x\n", size, sum)
}

// Sum is what a host writes down about a sealed file.
type Sum struct {
	Size   int64  // octets of the content
	SHA256 string // of the content, lower-case hexadecimal
	// SealedSize and SealedSHA256 are of the sealed file. With them a host checks a copy without a key.
	SealedSize   int64
	SealedSHA256 string
	// HeaderSize and FirstLineSize are octets. With all the sizes a host reads a range of the content with one request (OpenKnown).
	HeaderSize    int64
	FirstLineSize int64
}

// SealedSize is the size that the sealed file of a content will have. It calls no service.
func SealedSize(ctx context.Context, o Options, size int64) (int64, error) {
	rs, err := o.recipients(ctx, true)
	if err != nil {
		return 0, err
	}
	first, err := o.firstLine()
	if err != nil {
		return 0, err
	}
	var b bytes.Buffer
	if _, err := age.Encrypt(&b, rs...); err != nil {
		return 0, fmt.Errorf("sealedfile: %w", err)
	}
	header, err := age.ExtractHeader(&b)
	if err != nil {
		return 0, fmt.Errorf("sealedfile: %w", err)
	}
	return sealedSize(int64(len(header)), int64(len(first)), size), nil
}

// Writer seals one file. The content may have any length, which nobody has to know before.
type Writer struct {
	in      io.WriteCloser
	content hash.Hash
	size    int64
	out     *counter
	header  int64
	first   int64
	err     error
	closed  bool
	sum     Sum
}

type counter struct {
	to   io.Writer
	hash hash.Hash
	n    int64
}

func (c *counter) Write(p []byte) (int, error) {
	n, err := c.to.Write(p)
	c.hash.Write(p[:max(n, 0)])
	c.n += int64(n)
	return n, err
}

// Create writes the header and the first line to dst, and returns the writer of the content. Close ends the file; without it the file is not complete, and every
// reader refuses it. Create does not close dst.
func Create(ctx context.Context, dst io.Writer, o Options) (*Writer, error) {
	rs, err := o.recipients(ctx, false)
	if err != nil {
		return nil, err
	}
	first, err := o.firstLine()
	if err != nil {
		return nil, err
	}
	w := &Writer{content: sha256.New(), out: &counter{to: dst, hash: sha256.New()}}
	if w.in, err = age.Encrypt(w.out, rs...); err != nil {
		return nil, fmt.Errorf("sealedfile: %w", err)
	}
	w.header, w.first = w.out.n-nonceSize, int64(len(first)) // behind the header age has written the nonce of the content
	if _, err := w.in.Write(first); err != nil {
		return nil, fmt.Errorf("sealedfile: %w", err)
	}
	return w, nil
}

// Write seals the next octets of the content. After an error the file is lost.
func (w *Writer) Write(p []byte) (int, error) {
	if w.closed {
		return 0, errors.New("sealedfile: the file is closed")
	}
	if w.err != nil {
		return 0, w.err
	}
	n, err := w.in.Write(p)
	w.content.Write(p[:n])
	w.size += int64(n)
	w.err = err
	return n, err
}

// Close writes the last line and ends the file. After an error of Write it only returns that error, so that a broken file never looks complete.
func (w *Writer) Close() error {
	if w.closed || w.err != nil {
		return w.err
	}
	w.closed = true
	sum := w.content.Sum(nil)
	if _, w.err = io.WriteString(w.in, lastLine(w.size, sum)); w.err != nil {
		return w.err
	}
	if w.err = w.in.Close(); w.err != nil {
		return w.err
	}
	w.sum = Sum{
		Size: w.size, SHA256: hex.EncodeToString(sum),
		SealedSize: w.out.n, SealedSHA256: hex.EncodeToString(w.out.hash.Sum(nil)),
		HeaderSize: w.header, FirstLineSize: w.first,
	}
	return nil
}

// Sum is what was written. It is empty before a Close without an error.
func (w *Writer) Sum() Sum { return w.sum }

// NewHeader makes a newer header for a file that is not touched: for a new recovery key, or a new reader. It opens the key of the file as Open does, from the
// header of the file and the newer ones, and seals it for the recipients of o, whose ID is the id of the file; the Fields are not used. The new header is the
// whole truth for those who read it, so o names everybody who shall open the file. IT TAKES NO KEY AWAY: the header in the file still opens with the old one.
func NewHeader(ctx context.Context, header []byte, identities []Identity, o Options, newer ...[]byte) ([]byte, error) {
	rs, err := o.recipients(ctx, false)
	if err != nil {
		return nil, err
	}
	key, err := fileKey(ctx, header, o.ID, identities, newer)
	if err != nil {
		return nil, err
	}
	defer clear(key)

	// The header of the age specification, v1. age itself makes one only with a new key.
	var b strings.Builder
	b.WriteString("age-encryption.org/v1\n")
	for _, r := range rs {
		stanzas, err := r.Wrap(key)
		if err != nil {
			return nil, fmt.Errorf("sealedfile: %w", err)
		}
		for _, s := range stanzas {
			b.WriteString("-> " + strings.Join(append([]string{s.Type}, s.Args...), " ") + "\n")
			body := b64.EncodeToString(s.Body)
			for len(body) >= 64 {
				b.WriteString(body[:64] + "\n")
				body = body[64:]
			}
			b.WriteString(body + "\n")
		}
	}
	b.WriteString("---")
	mk, err := hkdf.Key(sha256.New, key, nil, "header", 32)
	if err != nil {
		return nil, fmt.Errorf("sealedfile: %w", err)
	}
	mac := hmac.New(sha256.New, mk)
	mac.Write([]byte(b.String()))
	b.WriteString(" " + b64.EncodeToString(mac.Sum(nil)) + "\n")

	made := []byte(b.String())
	if _, err := age.DecryptHeader(made, age.NewInjectedFileKeyIdentity(bytes.Clone(key))); err != nil {
		return nil, fmt.Errorf("sealedfile: the new header does not read: %w", err)
	}
	return made, nil
}
