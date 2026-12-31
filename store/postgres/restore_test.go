package postgres

import (
	"fmt"
	"slices"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
)

// The bounds of a Restore that the contract sets (store/rules).
const (
	maxRestore        = 100
	maxRestoreVersion = 1 << 62
)

// restoreOf is a Restore of the items, each changed by its function.
func restoreOf(changes ...func(*storev1alpha1.StoredItem)) *storev1alpha1.RestoreRequest {
	req := &storev1alpha1.RestoreRequest{}
	for i, change := range changes {
		s := &storev1alpha1.StoredItem{Item: &storev1alpha1.DriverItem{Key: fmt.Appendf(nil, "k/%d", i), Version: 7}}
		change(s)
		req.Items = append(req.Items, s)
	}
	return req
}

func same(*storev1alpha1.StoredItem) {}

func indexed(name string, value []byte) func(*storev1alpha1.StoredItem) {
	return func(s *storev1alpha1.StoredItem) {
		s.Item.Indexes = []*commonv1alpha1.IndexEntry{{Name: "by", Value: []byte("a")}, {Name: name, Value: value}}
	}
}

func TestABadRestoreIsRefusedBeforeAnythingIsRead(t *testing.T) {
	for _, c := range []struct {
		name          string
		second        func(*storev1alpha1.StoredItem)
		reason, field string
	}{
		{"no item", func(s *storev1alpha1.StoredItem) { s.Item = nil }, "address", "items[1].item.key"},
		{"a key with a space", func(s *storev1alpha1.StoredItem) { s.Item.Key = []byte("a b") }, "address", "items[1].item.key"},
		{"a key twice", func(s *storev1alpha1.StoredItem) { s.Item.Key = []byte("k/0") }, "batch", "items[1].item.key"},
		{"version 0", func(s *storev1alpha1.StoredItem) { s.Item.Version = 0 }, "version", "items[1].item.version"},
		{"a version too high", func(s *storev1alpha1.StoredItem) { s.Item.Version = maxRestoreVersion + 1 }, "version", "items[1].item.version"},
		{"a counter below 0", func(s *storev1alpha1.StoredItem) { s.Item.Counter = -1 }, "counter", "items[1].item.counter"},
		{"an index with no name", indexed("", nil), "index", "items[1].item.indexes[1].name"},
		{"an index name with a NUL", indexed("a\x00", nil), "index", "items[1].item.indexes[1].name"},
		{"an index value too long", indexed("a", make([]byte, maxIndexValue+1)), "index", "items[1].item.indexes[1].value"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := checkRestore(restoreOf(same, c.second))
			refusedAs(t, err, connect.CodeInvalidArgument, c.reason, c.field)
		})
	}
	if _, err := checkRestore(restoreOf(slices.Repeat([]func(*storev1alpha1.StoredItem){same}, maxRestore)...)); err != nil {
		t.Fatal(err)
	}
	_, err := checkRestore(restoreOf(slices.Repeat([]func(*storev1alpha1.StoredItem){same}, maxRestore+1)...))
	refusedAs(t, err, connect.CodeInvalidArgument, "batch", "items")
}

func TestARestoredItemIsKeptAsAPutKeepsIt(t *testing.T) {
	items, err := checkRestore(restoreOf(func(s *storev1alpha1.StoredItem) {
		s.Logged = true
		s.Item.Version = maxRestoreVersion
		s.Item.ExpiresAt = &timestamppb.Timestamp{Seconds: 5, Nanos: 1_999_999}
		s.Item.Indexes = []*commonv1alpha1.IndexEntry{{Name: "b", Value: []byte("2")}, {Name: "a"}, {Name: "b", Value: []byte("1")}, {Name: "a"}}
	}))
	if err != nil {
		t.Fatal(err)
	}
	it := items[0]
	if it.version != maxRestoreVersion || !it.logged || it.value == nil || *it.expires != 5001 || !slices.Equal(it.names, []string{"a", "b", "b"}) || string(it.values[2]) != "2" {
		t.Fatalf("the item is %+v", it)
	}
}
