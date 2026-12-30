package keep

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"
	"time"

	"connectrpc.com/connect"

	"atoom.id/largefile"
)

// DefaultIdle is the idle time of a [Reader] that sets none.
const DefaultIdle = 30 * time.Second

// Reader reads a file that several stores hold (record 0093): from the nearest store, and when that one fails, from the next one
// at the same place. It keeps no state between calls, and may be used by several goroutines; what it returns may not.
type Reader struct {
	// Stores are the stores, nearest first. Required.
	Stores []Copy
	// Idle is the longest that a store may take to answer, or to send its next chunk; 0 is [DefaultIdle]. The time the caller of
	// Read takes is not counted.
	Idle time.Duration
	// Failed, when set, hears of each failure of a store, so that the host can order a repair. It is called by the goroutine that
	// reads, before the next store is asked, so it must not block, and readings side by side call it side by side.
	Failed func(Failure)
	// Cache, when set, is asked for each piece of a checked read before the stores, and is given what they gave. See [NewCache].
	Cache *Cache
}

// Copy is one store that may hold the file.
type Copy struct {
	Name   string // names the store in failures and errors
	Client largefile.Client
}

// File is a file as the host recorded it: all of it from the host's own record, never from a store. [largefile.Hasher] gives the
// sums. A file recorded without the hashes of its pieces has no Pieces.
type File struct {
	Path string
	largefile.Sums
}

// Fault is how a store failed.
type Fault string

// The faults.
const (
	WrongBytes  Fault = "wrong bytes" // other bytes, another size, too few or too many
	Gone        Fault = "gone"        // the store says that it has no such file
	Unreachable Fault = "unreachable" // no answer, an answer that broke off or stalled, or a refusal other than that of an absent file
)

// Failure is one store that failed at one place of one file.
type Failure struct {
	Store  string
	Path   string
	Offset int64 // where in the file: the start of the piece of a checked read, else the next byte that was wanted
	Piece  int   // the piece at Offset; -1 for a file recorded without piece hashes
	Fault  Fault
}

// ReadError says that no store gave the bytes at one place. It holds the last failure of each store there.
type ReadError struct{ Failures []Failure }

func (e *ReadError) Error() string {
	var b strings.Builder
	b.WriteString("keep: no store gives the file")
	if len(e.Failures) > 0 {
		fmt.Fprintf(&b, " at offset %d", e.Failures[0].Offset)
	}
	for i, f := range e.Failures {
		sep := "; "
		if i == 0 {
			sep = ": "
		}
		fmt.Fprintf(&b, "%s%s: %s", sep, f.Store, f.Fault)
	}
	return b.String()
}

// ErrNoPieces refuses a checked read of a part of a file that was recorded without the hashes of its pieces.
var ErrNoPieces = errors.New("keep: the file has no piece hashes, so a part of it cannot be checked: read it whole, or as it is")

var (
	errClosed = errors.New("keep: read after close")
	errRecord = errors.New("keep: the record of the file does not fit together: its size, piece size and number of piece hashes")
	errSize   = errors.New("keep: the store has another size")
	errHash   = errors.New("keep: the piece has another hash")
)

// Open reads length bytes of the file from offset, 0 for all that follow, and no more than there are. It asks for whole pieces,
// checks each against its hash, and only then gives out its bytes, holding one piece in memory. A read of the whole file also
// checks its SHA-256: when that is wrong, the last piece is not given out and the error is [largefile.ErrDigest]. A file without
// piece hashes is read whole as [Reader.OpenAsIs] reads it, so its bytes go out before they are proven; a part of it is
// [ErrNoPieces].
//
// Open returns when a store has given the first bytes, so an error of it is that no store could. ctx bounds the whole reading.
// The reader is closed by the caller.
func (r Reader) Open(ctx context.Context, f File, offset, length int64) (io.ReadCloser, error) {
	return r.open(ctx, f, offset, length, true)
}

// OpenAsIs is [Reader.Open] for a caller that proves the bytes itself: it gives the exact range as the stores send it, and when
// one fails in the middle, the next one goes on at the same byte. A read of the whole file still ends in [largefile.ErrDigest]
// instead of io.EOF when its SHA-256 is wrong, and the last bytes are then not given out.
func (r Reader) OpenAsIs(ctx context.Context, f File, offset, length int64) (io.ReadCloser, error) {
	return r.open(ctx, f, offset, length, false)
}

func (r Reader) open(ctx context.Context, f File, offset, length int64, checked bool) (io.ReadCloser, error) {
	switch {
	case len(r.Stores) == 0:
		return nil, errors.New("keep: no store to read from")
	case !largefile.ValidPath(f.Path) || f.Size < 0:
		return nil, errors.New("keep: not a path of the port, or a negative size")
	case offset < 0 || length < 0 || offset > f.Size:
		return nil, errors.New("keep: the range is not in the file")
	}
	end := f.Size
	if length > 0 && length < f.Size-offset {
		end = offset + length
	}
	whole := offset == 0 && end == f.Size
	if checked && f.Size > 0 {
		switch {
		case len(f.Pieces) == 0 && !whole:
			return nil, ErrNoPieces
		case len(f.Pieces) == 0:
			checked = false // proven at its end
		case f.PieceBytes <= 0 || int64(len(f.Pieces)) != (f.Size-1)/f.PieceBytes+1:
			return nil, errRecord
		}
	}
	if r.Idle <= 0 {
		r.Idle = DefaultIdle
	}
	n := len(r.Stores)
	d := &reading{
		Reader: r, ctx: ctx, file: f, checked: checked, pos: offset, end: end,
		down: make([]bool, n), dry: make([]bool, n), last: make([]*Failure, n), gave: noStore,
	}
	if whole {
		d.sum = sha256.New()
	}
	switch {
	case offset < end && checked:
		if err := d.piece(); err != nil {
			return nil, err
		}
	case offset < end:
		if err := d.dial(); err != nil {
			return nil, err
		}
	case !d.proven():
		d.err = largefile.ErrDigest // an empty file, recorded with a hash that is not that of no bytes
	}
	return d, nil
}

// The values of reading.gave that are not a store.
const (
	noStore       = -1
	severalStores = -2
)

// reading is one read of one range.
type reading struct {
	Reader
	ctx      context.Context
	file     File
	checked  bool
	pos, end int64 // pos is the next byte to take from a store
	sum      hash.Hash
	err      error // it stays

	// down are the stores that are asked only after all others: they did not answer, do not have the file, or have another size.
	down []bool
	last []*Failure // the last failure of each store

	// Checked: the one piece in memory, and the part of it that is checked and not yet given out.
	buf, pending []byte

	// As it is: the stream that is open, the stores that gave not one byte from pos, and which store gave the bytes so far.
	cur  *stream
	from int
	dry  []bool
	gave int
}

func (d *reading) Read(p []byte) (int, error) {
	for {
		if d.err == nil && d.ctx.Err() != nil {
			d.fail(d.ctx.Err())
		}
		switch {
		case d.err != nil:
			return 0, d.err
		case len(p) == 0:
			return 0, nil
		case len(d.pending) > 0:
			n := copy(p, d.pending)
			d.pending = d.pending[n:]
			return n, nil
		case d.pos == d.end:
			d.fail(io.EOF)
		case d.checked:
			if err := d.piece(); err != nil {
				d.fail(err)
			}
		default:
			if n := d.asItIs(p); n > 0 {
				return n, nil
			}
		}
	}
}

// Close ends the reading, also in the middle.
func (d *reading) Close() error {
	d.fail(errClosed)
	d.err = errClosed
	return nil
}

// fail ends the reading with err: nothing is held any more.
func (d *reading) fail(err error) {
	d.hangUp()
	d.err, d.buf, d.pending = err, nil, nil
}

// proven says whether the hash of what was taken is that of the file; true when the read is not of the whole file.
func (d *reading) proven() bool {
	return d.sum == nil || [32]byte(d.sum.Sum(nil)) == d.file.SHA256
}

// order is the stores in the order in which they are asked: nearest first, those that are down last.
func (d *reading) order() []int {
	order := make([]int, 0, len(d.Stores))
	for _, down := range []bool{false, true} {
		for i := range d.Stores {
			if d.down[i] == down {
				order = append(order, i)
			}
		}
	}
	return order
}

// report notes the failure of a store at offset and tells the host.
func (d *reading) report(store int, offset int64, fault Fault) {
	f := Failure{Store: d.Stores[store].Name, Path: d.file.Path, Offset: offset, Piece: -1, Fault: fault}
	if len(d.file.Pieces) > 0 && d.file.PieceBytes > 0 {
		f.Piece = int(offset / d.file.PieceBytes)
	}
	d.last[store] = &f
	if d.Failed != nil {
		d.Failed(f)
	}
}

func (d *reading) noneGives() error {
	e := &ReadError{}
	for _, f := range d.last {
		if f != nil {
			e.Failures = append(e.Failures, *f)
		}
	}
	return e
}

// faultOf is what an error of a store means, and whether it is about the whole copy and not about one place in it. The text of
// the error is dropped: it can hold what a backend answered.
func faultOf(err error) (fault Fault, lasting bool) {
	var refusedOrBroke *connect.Error
	switch {
	case largefile.Refused(err, "absent"):
		return Gone, true
	case largefile.Refused(err, "bound"), errors.Is(err, errSize): // bound: the copy ends before the offset
		return WrongBytes, true
	case errors.As(err, &refusedOrBroke), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return Unreachable, true
	}
	return WrongBytes, false // what largefile.Open says of a stream that ends early or runs long, and errHash
}

// piece takes the piece that holds pos from the first store that has it right, and keeps the part of it that was asked for.
func (d *reading) piece() error {
	k := d.pos / d.file.PieceBytes
	start := k * d.file.PieceBytes
	if d.buf == nil {
		d.buf = make([]byte, min(d.file.PieceBytes, d.file.Size))
	}
	buf := d.buf[:min(d.file.PieceBytes, d.file.Size-start)]
	if d.Cache != nil && d.Cache.get(d.file.Pieces[k], buf) {
		return d.take(start, buf)
	}
	for _, i := range d.order() {
		err := d.fetch(i, start, buf, d.file.Pieces[k])
		if cerr := d.ctx.Err(); cerr != nil {
			return cerr // not the store's fault
		}
		if err == nil {
			if d.Cache != nil {
				d.Cache.put(d.file.Pieces[k], buf)
			}
			return d.take(start, buf)
		}
		fault, lasting := faultOf(err)
		d.down[i] = d.down[i] || lasting
		d.report(i, start, fault)
	}
	return d.noneGives()
}

// take gives out the part of a checked piece at start that was asked for.
func (d *reading) take(start int64, buf []byte) error {
	stop := min(int64(len(buf)), d.end-start)
	if d.sum != nil {
		d.sum.Write(buf)
	}
	from := d.pos - start
	d.pos = start + stop
	// Every piece is right and the whole is not: the record is wrong, and no store is to blame.
	if d.pos == d.end && !d.proven() {
		return largefile.ErrDigest
	}
	d.pending = buf[from:stop]
	return nil
}

// fetch fills buf with the piece at start from one store and checks it.
func (d *reading) fetch(store int, start int64, buf []byte, want [32]byte) error {
	s, err := d.request(store, start, int64(len(buf)))
	if err != nil {
		return err
	}
	defer s.close()
	for n := 0; n < len(buf); {
		m, err := s.Read(buf[n:])
		if n += m; err != nil && n < len(buf) {
			return err
		}
	}
	if sha256.Sum256(buf) != want {
		return errHash
	}
	return nil
}

// dial opens the stream of a read as it is at pos, in the first store that answers.
func (d *reading) dial() error {
	for _, i := range d.order() {
		if d.dry[i] {
			continue
		}
		s, err := d.request(i, d.pos, d.end-d.pos)
		if cerr := d.ctx.Err(); cerr != nil {
			if err == nil {
				s.close()
			}
			return cerr
		}
		if err == nil {
			d.cur, d.from = s, i
			return nil
		}
		fault, _ := faultOf(err)
		d.down[i], d.dry[i] = true, true
		d.report(i, d.pos, fault)
	}
	return d.noneGives()
}

// asItIs takes the next bytes of the stream into p and says how many.
func (d *reading) asItIs(p []byte) int {
	if d.cur == nil {
		if err := d.dial(); err != nil {
			d.fail(err)
			return 0
		}
	}
	n, err := d.cur.Read(p[:min(int64(len(p)), d.end-d.pos)])
	if n > 0 {
		d.pos += int64(n)
		clear(d.dry)
		if d.gave == noStore || d.gave == d.from {
			d.gave = d.from
		} else {
			d.gave = severalStores
		}
		if d.sum != nil {
			d.sum.Write(p[:n])
		}
	}
	switch {
	case d.pos == d.end:
		d.hangUp()
		if !d.proven() {
			// One store gave it all: that copy is wrong. Of several, none can be named.
			if d.gave >= 0 {
				d.report(d.gave, 0, WrongBytes)
			}
			d.fail(largefile.ErrDigest)
			return 0
		}
	case err != nil:
		start := d.cur.start
		d.hangUp()
		if cerr := d.ctx.Err(); cerr != nil {
			d.fail(cerr)
			return n
		}
		// The next store goes on. This one is asked again only if no other answers, and not at all for a byte it gave nothing from.
		fault, _ := faultOf(err)
		d.down[d.from], d.dry[d.from] = true, d.pos == start
		d.report(d.from, d.pos, fault)
	}
	return n
}

func (d *reading) hangUp() {
	if d.cur != nil {
		d.cur.close()
		d.cur = nil
	}
}

// stream is one answer of a store, bounded by the idle time: the timer runs only while the store is waited for.
type stream struct {
	r      io.ReadCloser
	start  int64
	idle   time.Duration
	timer  *time.Timer
	cancel context.CancelFunc
}

// request asks a store for length bytes at offset, and checks the size that it says.
func (d *reading) request(store int, offset, length int64) (*stream, error) {
	ctx, cancel := context.WithCancel(d.ctx)
	s := &stream{start: offset, idle: d.Idle, cancel: cancel, timer: time.AfterFunc(d.Idle, cancel)}
	r, size, err := largefile.Open(ctx, d.Stores[store].Client, d.file.Path, offset, length)
	s.timer.Stop()
	if err == nil && size != d.file.Size {
		_ = r.Close()
		err = errSize
	}
	if err != nil {
		cancel()
		return nil, err
	}
	s.r = r
	return s, nil
}

func (s *stream) Read(p []byte) (int, error) {
	s.timer.Reset(s.idle)
	defer s.timer.Stop()
	return s.r.Read(p)
}

func (s *stream) close() {
	s.timer.Stop()
	s.cancel()
	_ = s.r.Close()
}
