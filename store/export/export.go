// Package export is what the two sides of an Export of the item port share (store/docs/store-port.md "Export"): the check of a request
// that every driver applies, the messages of the stream a driver sends, the digest that the last one carries, and the read of a stream that
// takes only a complete export. The Rust twin is the crate atoom-store-export and the export rules of the conformance crate.
//
// A caller reads with Read, which answers an error for a stream that stopped before its end message:
//
//	stream, err := client.Export(ctx, connect.NewRequest(&storev1alpha1.ExportRequest{}))
//	if err != nil { ... }
//	defer stream.Close()
//	end, err := export.Read(stream, nil, func(item *storev1alpha1.StoredItem) error { return keep(item) })
//	// err != nil: what keep was given is not an export, and is thrown away.
package export

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"slices"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/common/refusal"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
)

const (
	// MaxPrefixes is the most prefixes one Export names.
	MaxPrefixes = 64
	// MaxBatchItems is the most items of one batch: what one Restore takes.
	MaxBatchItems = 100
	// BatchBytes is the most bytes of items of one batch, but for a single item that is larger: a socket reads a message of 4 MiB at most.
	BatchBytes = 1 << 20
	// maxKey is the longest key of the contract.
	maxKey = 512
)

// CheckRequest checks an Export request against what the driver gives, before anything is read, and returns the prefixes to read: in order,
// none within another, so that their keys follow each other in the order of the keys. None is the whole store.
func CheckRequest(req *storev1alpha1.ExportRequest, gives storev1alpha1.ExportGuarantee) ([][]byte, error) {
	if len(req.GetPrefixes()) > MaxPrefixes {
		return nil, refusal.New(connect.CodeInvalidArgument, "batch", "prefixes")
	}
	for i, p := range req.GetPrefixes() {
		if len(p) == 0 || len(p) > maxKey || slices.ContainsFunc(p, func(b byte) bool { return b < 0x21 || b > 0x7e }) {
			return nil, refusal.New(connect.CodeInvalidArgument, "address", fmt.Sprintf("prefixes[%d]", i))
		}
	}
	switch req.GetAtLeast() {
	case storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_INTERVAL:
	case storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_UNSPECIFIED, storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_SNAPSHOT:
		if gives != storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_SNAPSHOT {
			return nil, refusal.New(connect.CodeFailedPrecondition, "guarantee", "at_least")
		}
	default:
		return nil, refusal.New(connect.CodeInvalidArgument, "guarantee", "at_least")
	}
	sorted := slices.Clone(req.GetPrefixes())
	slices.SortFunc(sorted, bytes.Compare)
	var out [][]byte
	for _, p := range sorted {
		if len(out) == 0 || !bytes.HasPrefix(p, out[len(out)-1]) {
			out = append(out, p)
		}
	}
	return out, nil
}

// Busy is the refusal of an Export of a driver that runs as many exports as it takes.
func Busy() *connect.Error { return refusal.New(connect.CodeResourceExhausted, "busy", "") }

// TooLong is the end of an Export that took longer than the driver lets one take.
func TooLong() *connect.Error { return refusal.New(connect.CodeDeadlineExceeded, "duration", "") }

// Digest is the count and the SHA-256 of the items of an export, in the order sent. The encoding of an item is the one the proto comment
// of ExportEnd.sha256 states: every number big endian, and each run of bytes with its length (4 bytes) before it.
type Digest struct {
	hash  hash.Hash
	items uint64
}

// NewDigest is the digest of no item.
func NewDigest() *Digest { return &Digest{hash: sha256.New()} }

func (d *Digest) u32(n int) {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(n)) //nolint:gosec // a length of a message that was read
	d.hash.Write(b[:])
}

func (d *Digest) u64(n uint64) {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], n)
	d.hash.Write(b[:])
}

func (d *Digest) run(b []byte) {
	d.u32(len(b))
	d.hash.Write(b)
}

// Item takes one item.
func (d *Digest) Item(stored *storev1alpha1.StoredItem) {
	it := stored.GetItem()
	d.run(it.GetKey())
	d.u64(it.GetVersion())
	d.run(it.GetValue())
	if at := it.GetExpiresAt(); at == nil {
		d.hash.Write([]byte{0})
	} else {
		d.hash.Write([]byte{1})
		d.u64(uint64(at.GetSeconds())) //nolint:gosec // the two's complement bytes of the number
		d.u32(int(at.GetNanos()))
	}
	d.u32(len(it.GetIndexes()))
	for _, e := range it.GetIndexes() {
		d.run([]byte(e.GetName()))
		d.run(e.GetValue())
	}
	d.u64(uint64(it.GetCounter())) //nolint:gosec // the two's complement bytes of the number
	logged := byte(0)
	if stored.GetLogged() {
		logged = 1
	}
	d.hash.Write([]byte{logged})
	d.items++
}

// Sum is the number of items taken, and the SHA-256 of them.
func (d *Digest) Sum() (uint64, []byte) { return d.items, d.hash.Sum(nil) }

// Writer sends the messages of an export: Start once, Add for each item in the order of the keys, and End. A stream that fails on the way
// is not ended with End.
type Writer struct {
	send   func(*storev1alpha1.ExportResponse) error
	digest *Digest
	batch  []*storev1alpha1.StoredItem
	size   int
}

// NewWriter sends through send, which may block: that is the backpressure of a slow caller.
func NewWriter(send func(*storev1alpha1.ExportResponse) error) *Writer {
	return &Writer{send: send, digest: NewDigest()}
}

// Start sends the first message: the guarantee given and the moment the reading began.
func (w *Writer) Start(guarantee storev1alpha1.ExportGuarantee, startedAt *timestamppb.Timestamp) error {
	return w.send(&storev1alpha1.ExportResponse{Part: &storev1alpha1.ExportResponse_Start{
		Start: &storev1alpha1.ExportStart{Guarantee: guarantee, StartedAt: startedAt},
	}})
}

// Add takes the next item, and sends a batch when one is full.
func (w *Writer) Add(stored *storev1alpha1.StoredItem) error {
	it := stored.GetItem()
	n := len(it.GetKey()) + len(it.GetValue()) + 48
	for _, e := range it.GetIndexes() {
		n += len(e.GetName()) + len(e.GetValue()) + 8
	}
	if len(w.batch) > 0 && (len(w.batch) == MaxBatchItems || w.size+n > BatchBytes) {
		if err := w.flush(); err != nil {
			return err
		}
	}
	w.digest.Item(stored)
	w.batch = append(w.batch, stored)
	w.size += n
	return nil
}

func (w *Writer) flush() error {
	if len(w.batch) == 0 {
		return nil
	}
	items := w.batch
	w.batch, w.size = nil, 0
	return w.send(&storev1alpha1.ExportResponse{Part: &storev1alpha1.ExportResponse_Batch{Batch: &storev1alpha1.ExportBatch{Items: items}}})
}

// End sends what is left and the last message, with the count and the digest.
func (w *Writer) End(endedAt time.Time) error {
	return w.EndAt(timestamppb.New(endedAt))
}

// EndAt is End for a moment that is a message already.
func (w *Writer) EndAt(endedAt *timestamppb.Timestamp) error {
	if err := w.flush(); err != nil {
		return err
	}
	items, sum := w.digest.Sum()
	return w.send(&storev1alpha1.ExportResponse{Part: &storev1alpha1.ExportResponse_End{
		End: &storev1alpha1.ExportEnd{EndedAt: endedAt, Items: items, Sha256: sum},
	}})
}

// Why a stream is not an export, but for the refusal it ended with.
var (
	// ErrOrder is a message out of its place: not start first, a second start, anything after end, or an empty message.
	ErrOrder = errors.New("export: a message out of its place")
	// ErrUnfinished is a stream that stopped before its end message.
	ErrUnfinished = errors.New("export: the stream stopped before its end message")
	// ErrCount is an end message that names another number of items than came.
	ErrCount = errors.New("export: another number of items than the end names")
	// ErrDigest is an end message that names another SHA-256 than that of what came.
	ErrDigest = errors.New("export: other items than the end names")
	// ErrUnknown is an item with a field this package does not know, so the digest does not cover it: the export cannot be checked. The
	// protobuf form keeps such a field; the JSON form drops it while it is read, so Read does not see it there.
	ErrUnknown = errors.New("export: an item with a field this check does not know: it cannot be checked")
)

// hasUnknown says whether the item, or a message it holds, has a field this build does not know.
func hasUnknown(stored *storev1alpha1.StoredItem) bool {
	unknown := func(m proto.Message) bool { return len(m.ProtoReflect().GetUnknown()) > 0 }
	it := stored.GetItem()
	return unknown(stored) || unknown(it) || unknown(it.GetExpiresAt()) ||
		slices.ContainsFunc(it.GetIndexes(), func(e *commonv1alpha1.IndexEntry) bool { return unknown(e) })
}

// Stream is the client's side of an Export: what *connect.ServerStreamForClient is.
type Stream interface {
	Receive() bool
	Msg() *storev1alpha1.ExportResponse
	Err() error
}

// Read reads a stream to its end, giving start the first message (when start is not nil) and item each item, and returns the end message.
// An error says that the stream is no export: a refusal or a broken call, as Err of the stream has it, or one of the errors of this
// package. The items are good only once Read has returned without an error. The caller closes the stream.
func Read(stream Stream, start func(*storev1alpha1.ExportStart) error, item func(*storev1alpha1.StoredItem) error) (*storev1alpha1.ExportEnd, error) {
	digest := NewDigest()
	var started bool
	var end *storev1alpha1.ExportEnd
	for stream.Receive() {
		m := stream.Msg()
		if end != nil {
			return nil, ErrOrder
		}
		switch part := m.GetPart().(type) {
		case *storev1alpha1.ExportResponse_Start:
			if started || part.Start.GetGuarantee() == storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_UNSPECIFIED {
				return nil, ErrOrder
			}
			started = true
			if start != nil {
				if err := start(part.Start); err != nil {
					return nil, err
				}
			}
		case *storev1alpha1.ExportResponse_Batch:
			if !started {
				return nil, ErrOrder
			}
			for _, it := range part.Batch.GetItems() {
				if hasUnknown(it) {
					return nil, ErrUnknown
				}
				digest.Item(it)
				if err := item(it); err != nil {
					return nil, err
				}
			}
		case *storev1alpha1.ExportResponse_End:
			if !started {
				return nil, ErrOrder
			}
			items, sum := digest.Sum()
			if part.End.GetItems() != items {
				return nil, ErrCount
			}
			if !bytes.Equal(part.End.GetSha256(), sum) {
				return nil, ErrDigest
			}
			end = part.End
		default:
			return nil, ErrOrder
		}
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}
	if end == nil {
		return nil, ErrUnfinished
	}
	return end, nil
}
