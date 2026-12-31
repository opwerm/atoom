package dynamodb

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

// entriesNumbered gives an item n index entries whose values have the size given.
func entriesNumbered(n, size int) func(*storev1alpha1.StoredItem) {
	return func(s *storev1alpha1.StoredItem) {
		for i := range n {
			v := fmt.Appendf(make([]byte, 0, size+4), "%04d", i)
			s.Item.Indexes = append(s.Item.Indexes, &commonv1alpha1.IndexEntry{Name: "by", Value: append(v, make([]byte, size)...)})
		}
	}
}

func TestABadRestoreIsRefusedBeforeAnythingIsRead(t *testing.T) {
	for _, c := range []struct {
		name          string
		second        func(*storev1alpha1.StoredItem)
		code          connect.Code
		reason, field string
	}{
		{"no item", func(s *storev1alpha1.StoredItem) { s.Item = nil }, connect.CodeInvalidArgument, "address", "items[1].item.key"},
		{"a key twice", func(s *storev1alpha1.StoredItem) { s.Item.Key = []byte("k/0") }, connect.CodeInvalidArgument, "batch", "items[1].item.key"},
		{"version 0", func(s *storev1alpha1.StoredItem) { s.Item.Version = 0 }, connect.CodeInvalidArgument, "version", "items[1].item.version"},
		{"a version too high", func(s *storev1alpha1.StoredItem) { s.Item.Version = maxRestoreVersion + 1 }, connect.CodeInvalidArgument, "version", "items[1].item.version"},
		{"a counter below 0", func(s *storev1alpha1.StoredItem) { s.Item.Counter = -1 }, connect.CodeInvalidArgument, "counter", "items[1].item.counter"},
		{"a logged item", func(s *storev1alpha1.StoredItem) { s.Logged = true }, connect.CodeUnimplemented, "log", "items[1].logged"},
		{"a value too long", func(s *storev1alpha1.StoredItem) { s.Item.Value = make([]byte, maxValue+1) }, connect.CodeInvalidArgument, "batch", "items[1].item.value"},
		{"an index with no name", func(s *storev1alpha1.StoredItem) { s.Item.Indexes = []*commonv1alpha1.IndexEntry{{}} }, connect.CodeInvalidArgument, "index", "items[1].item.indexes[0].name"},
		{"an index value too long", entriesNumbered(1, maxIndexValue), connect.CodeInvalidArgument, "index", "items[1].item.indexes[0].value"},
		{"more entries than a transaction holds", entriesNumbered(maxActions, 0), connect.CodeInvalidArgument, "batch", "items[1].item.indexes"},
		{"a value and entries too large together", func(s *storev1alpha1.StoredItem) {
			entriesNumbered(maxActions-1, 1000)(s)
			s.Item.Value = make([]byte, maxValue)
		}, connect.CodeInvalidArgument, "batch", "items[1].item.value"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := checkRestore(restoreOf(same, c.second))
			wantRefusal(t, err, c.code, c.reason, c.field)
		})
	}
	if _, err := checkRestore(restoreOf(slices.Repeat([]func(*storev1alpha1.StoredItem){entriesNumbered(maxActions-1, 0)}, maxRestore)...)); err != nil {
		t.Fatal(err)
	}
	_, err := checkRestore(restoreOf(slices.Repeat([]func(*storev1alpha1.StoredItem){same}, maxRestore+1)...))
	wantRefusal(t, err, connect.CodeInvalidArgument, "batch", "items")
}

// An item that was restored compares equal to itself after the way through the table, and to nothing that differs in one field.
func TestAnItemOfTheTableIsComparedWhole(t *testing.T) {
	one := func(change func(*storev1alpha1.StoredItem)) *stored {
		items, err := checkRestore(restoreOf(func(s *storev1alpha1.StoredItem) {
			s.Item.Value = []byte("v")
			s.Item.Counter = 3
			s.Item.ExpiresAt = &timestamppb.Timestamp{Seconds: 5}
			s.Item.Indexes = []*commonv1alpha1.IndexEntry{{Name: "b"}, {Name: "a", Value: []byte("1")}, {Name: "b"}}
			change(s)
		}))
		if err != nil {
			t.Fatal(err)
		}
		return items[0]
	}
	it := one(same)
	held, err := decode(it.attributes())
	if err != nil || !held.is(it) {
		t.Fatalf("the item read back is %+v, %v", held, err)
	}
	for name, change := range map[string]func(*storev1alpha1.StoredItem){
		"version":   func(s *storev1alpha1.StoredItem) { s.Item.Version = 8 },
		"value":     func(s *storev1alpha1.StoredItem) { s.Item.Value = nil },
		"counter":   func(s *storev1alpha1.StoredItem) { s.Item.Counter = 0 },
		"expiry":    func(s *storev1alpha1.StoredItem) { s.Item.ExpiresAt.Seconds = 6 },
		"no expiry": func(s *storev1alpha1.StoredItem) { s.Item.ExpiresAt = nil },
		"indexes":   func(s *storev1alpha1.StoredItem) { s.Item.Indexes = s.Item.Indexes[1:2] },
	} {
		if held.is(one(change)) {
			t.Errorf("an item with another %s compares equal", name)
		}
	}
}
