package export_test

import (
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/store/export"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
)

func twoItems() []*storev1alpha1.StoredItem {
	return []*storev1alpha1.StoredItem{
		{Logged: true, Item: &storev1alpha1.DriverItem{
			Key: []byte("a"), Version: 3, Value: []byte("v"), ExpiresAt: &timestamppb.Timestamp{Seconds: 7, Nanos: 5_000_000},
			Indexes: []*commonv1alpha1.IndexEntry{{Name: "n", Value: []byte{0xff}}}, Counter: 2,
		}},
		{Item: &storev1alpha1.DriverItem{Key: []byte("b"), Version: 1}},
	}
}

// The vector that the Rust crate checks too (store/export/src/lib.rs), so that the two languages hash the same bytes.
func TestTheDigestOfTwoItemsAndOfNone(t *testing.T) {
	d := export.NewDigest()
	_, sum := d.Sum()
	if got := hex.EncodeToString(sum); got != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Fatalf("the digest of none: %s", got)
	}
	for _, it := range twoItems() {
		d.Item(it)
	}
	items, sum := d.Sum()
	if got := hex.EncodeToString(sum); items != 2 || got != "de77ad627703a90304fb1653fbe664a48ed7c12a9bc1ab2eb3b56283a9200d9c" {
		t.Fatalf("%d items, %s", items, got)
	}
}

type stream struct {
	messages []*storev1alpha1.ExportResponse
	at       int
}

func (s *stream) Receive() bool {
	s.at++
	return s.at <= len(s.messages)
}
func (s *stream) Msg() *storev1alpha1.ExportResponse { return s.messages[s.at-1] }
func (s *stream) Err() error                         { return nil }

func written(t *testing.T, items []*storev1alpha1.StoredItem) []*storev1alpha1.ExportResponse {
	t.Helper()
	var out []*storev1alpha1.ExportResponse
	w := export.NewWriter(func(m *storev1alpha1.ExportResponse) error { out = append(out, m); return nil })
	if err := w.Start(storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_SNAPSHOT, timestamppb.New(time.Unix(1, 0))); err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if err := w.Add(it); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.End(time.Unix(2, 0)); err != nil {
		t.Fatal(err)
	}
	return out
}

func read(messages []*storev1alpha1.ExportResponse) (int, error) {
	n := 0
	_, err := export.Read(&stream{messages: messages}, nil, func(*storev1alpha1.StoredItem) error { n++; return nil })
	return n, err
}

func TestAnItemWithAnUnknownFieldCannotBeChecked(t *testing.T) {
	// Field 99, a varint: what a later version of the contract may add.
	field := protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1)
	for name, in := range map[string]func(*storev1alpha1.StoredItem) proto.Message{
		"stored item": func(s *storev1alpha1.StoredItem) proto.Message { return s },
		"item":        func(s *storev1alpha1.StoredItem) proto.Message { return s.GetItem() },
		"expiry":      func(s *storev1alpha1.StoredItem) proto.Message { return s.GetItem().GetExpiresAt() },
		"index entry": func(s *storev1alpha1.StoredItem) proto.Message { return s.GetItem().GetIndexes()[0] },
	} {
		items := twoItems()
		in(items[0]).ProtoReflect().SetUnknown(field)
		if _, err := read(written(t, items)); !errors.Is(err, export.ErrUnknown) {
			t.Errorf("a field of the %s: %v", name, err)
		}
	}
}

func TestAStreamWithoutItsEndIsNoExport(t *testing.T) {
	var many []*storev1alpha1.StoredItem
	for range 2*export.MaxBatchItems + 1 {
		many = append(many, twoItems()[0])
	}
	messages := written(t, many)
	if len(messages) != 5 { // start, three batches, end
		t.Fatalf("%d messages", len(messages))
	}
	if n, err := read(messages); err != nil || n != len(many) {
		t.Fatalf("%d items: %v", n, err)
	}
	for _, c := range []struct {
		messages []*storev1alpha1.ExportResponse
		want     error
	}{
		{nil, export.ErrUnfinished},
		{messages[:4], export.ErrUnfinished},
		{messages[1:], export.ErrOrder},
		{append(slices.Clone(messages), messages[1]), export.ErrOrder},
		{[]*storev1alpha1.ExportResponse{messages[0], messages[1], messages[4]}, export.ErrCount},
		{[]*storev1alpha1.ExportResponse{messages[0], messages[2], messages[1], messages[3], messages[4]}, nil},
	} {
		if _, err := read(c.messages); !errors.Is(err, c.want) {
			t.Errorf("%d messages: %v, want %v", len(c.messages), err, c.want)
		}
	}
	other := written(t, twoItems())
	swapped := written(t, []*storev1alpha1.StoredItem{twoItems()[1], twoItems()[0]})
	if _, err := read([]*storev1alpha1.ExportResponse{other[0], swapped[1], other[2]}); !errors.Is(err, export.ErrDigest) {
		t.Errorf("items in another order: %v", err)
	}
}

func TestARequestIsCheckedBeforeAnythingIsRead(t *testing.T) {
	const (
		snapshot = storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_SNAPSHOT
		interval = storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_INTERVAL
		unset    = storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_UNSPECIFIED
	)
	for _, gives := range []storev1alpha1.ExportGuarantee{snapshot, interval} {
		for _, asked := range []storev1alpha1.ExportGuarantee{unset, snapshot, interval} {
			_, err := export.CheckRequest(&storev1alpha1.ExportRequest{AtLeast: asked}, gives)
			if refused := gives == interval && asked != interval; (err != nil) != refused {
				t.Errorf("asked %v of %v: %v", asked, gives, err)
			}
		}
	}
	got, err := export.CheckRequest(&storev1alpha1.ExportRequest{Prefixes: [][]byte{
		[]byte("c/"), []byte("a/b/"), []byte("a/"), []byte("a/"), []byte("b"),
	}}, snapshot)
	var joined []string
	for _, p := range got {
		joined = append(joined, string(p))
	}
	if err != nil || strings.Join(joined, " ") != "a/ b c/" {
		t.Errorf("%q: %v", joined, err)
	}
	for _, bad := range [][][]byte{{{}}, {[]byte("a b")}, make([][]byte, export.MaxPrefixes+1)} {
		if _, err := export.CheckRequest(&storev1alpha1.ExportRequest{Prefixes: bad}, snapshot); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
}
