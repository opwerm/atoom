package dynamodb

import (
	"bytes"
	"fmt"
	"math"
	"strings"
	"testing"

	"connectrpc.com/connect"

	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/common/refusal"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/rules"
)

func wantRefusal(t *testing.T, err error, code connect.Code, reason, field string) {
	t.Helper()
	if err == nil {
		t.Fatalf("want %s/%s at %q, got success", code, reason, field)
	}
	if got := connect.CodeOf(err); got != code {
		t.Fatalf("want code %s, got %s", code, got)
	}
	if got, _ := refusal.Reason(err); got != reason {
		t.Fatalf("want reason %q, got %q", reason, got)
	}
	if got, _ := refusal.FieldPath(err); got != field {
		t.Fatalf("want field %q, got %q", field, got)
	}
}

func put(key string) *storev1alpha1.Put {
	return &storev1alpha1.Put{Key: []byte(key), Value: []byte("v")}
}

func absent(key string) *storev1alpha1.Condition {
	return &storev1alpha1.Condition{Key: []byte(key), Expect: &storev1alpha1.Condition_Absent{Absent: true}}
}

func TestCheckTransact(t *testing.T) {
	good := &storev1alpha1.TransactRequest{
		Conditions: []*storev1alpha1.Condition{absent("a/1"), {Key: []byte("a/2"), Expect: &storev1alpha1.Condition_Version{Version: 3}}},
		Puts:       []*storev1alpha1.Put{put("a/1")},
		Deletes:    []*storev1alpha1.Delete{{Key: []byte("a/3")}},
	}
	exp, err := checkTransact(good)
	if err != nil || len(exp) != 2 || !exp[0].Absent || exp[1].Version != 3 {
		t.Fatalf("a good request: %v %v", exp, err)
	}
	tooMany := &storev1alpha1.TransactRequest{}
	for i := range 257 {
		tooMany.Deletes = append(tooMany.Deletes, &storev1alpha1.Delete{Key: []byte(fmt.Sprintf("k/%04d", i))})
	}
	_, err = checkTransact(tooMany)
	wantRefusal(t, err, connect.CodeInvalidArgument, "batch", "conditions")

	for name, tc := range map[string]struct {
		req    *storev1alpha1.TransactRequest
		code   connect.Code
		reason string
		field  string
	}{
		"a condition that expects nothing": {&storev1alpha1.TransactRequest{Conditions: []*storev1alpha1.Condition{{Key: []byte("a")}}}, connect.CodeInvalidArgument, "batch", "conditions[0].expect"},
		"absent false":                     {&storev1alpha1.TransactRequest{Conditions: []*storev1alpha1.Condition{{Key: []byte("a"), Expect: &storev1alpha1.Condition_Absent{}}}}, connect.CodeInvalidArgument, "batch", "conditions[0].expect"},
		"a bad condition key":              {&storev1alpha1.TransactRequest{Conditions: []*storev1alpha1.Condition{absent("a b")}}, connect.CodeInvalidArgument, "address", "conditions[0].key"},
		"a key written twice":              {&storev1alpha1.TransactRequest{Puts: []*storev1alpha1.Put{put("a"), put("a")}}, connect.CodeInvalidArgument, "batch", "puts[1].key"},
		"a key put and deleted":            {&storev1alpha1.TransactRequest{Puts: []*storev1alpha1.Put{put("a")}, Deletes: []*storev1alpha1.Delete{{Key: []byte("a")}}}, connect.CodeInvalidArgument, "batch", "deletes[0].key"},
		"an index with no name":            {&storev1alpha1.TransactRequest{Puts: []*storev1alpha1.Put{{Key: []byte("a"), Indexes: []*commonv1alpha1.IndexEntry{{Value: []byte("x")}}}}}, connect.CodeInvalidArgument, "index", "puts[0].indexes[0].name"},
		"an index name with a NUL":         {&storev1alpha1.TransactRequest{Puts: []*storev1alpha1.Put{{Key: []byte("a"), Indexes: []*commonv1alpha1.IndexEntry{{Name: "a\x00b"}}}}}, connect.CodeInvalidArgument, "index", "puts[0].indexes[0].name"},
		"an index name too long":           {&storev1alpha1.TransactRequest{Puts: []*storev1alpha1.Put{{Key: []byte("a"), Indexes: []*commonv1alpha1.IndexEntry{{Name: strings.Repeat("n", maxIndexName+1)}}}}}, connect.CodeInvalidArgument, "index", "puts[0].indexes[0].name"},
		"an index value too long":          {&storev1alpha1.TransactRequest{Puts: []*storev1alpha1.Put{{Key: []byte("a"), Indexes: []*commonv1alpha1.IndexEntry{{Name: "n", Value: make([]byte, maxIndexValue+1)}}}}}, connect.CodeInvalidArgument, "index", "puts[0].indexes[0].value"},
		"a value too long":                 {&storev1alpha1.TransactRequest{Puts: []*storev1alpha1.Put{{Key: []byte("a"), Value: make([]byte, maxValue+1)}}}, connect.CodeInvalidArgument, "batch", "puts[0].value"},
		"a put that asks for a log row":    {&storev1alpha1.TransactRequest{Puts: []*storev1alpha1.Put{{Key: []byte("a"), Log: true}}}, connect.CodeUnimplemented, "log", "puts[0].log"},
		"a delete that asks for a log row": {&storev1alpha1.TransactRequest{Deletes: []*storev1alpha1.Delete{{Key: []byte("a"), Log: true}}}, connect.CodeUnimplemented, "log", "deletes[0].log"},
		"a log row before a long value":    {&storev1alpha1.TransactRequest{Puts: []*storev1alpha1.Put{{Key: []byte("a"), Log: true, Value: make([]byte, maxValue+1)}}}, connect.CodeUnimplemented, "log", "puts[0].log"},
		"a long value before a later bad key": {&storev1alpha1.TransactRequest{Puts: []*storev1alpha1.Put{{Key: []byte("a"), Value: make([]byte, maxValue+1)}, put("a b")}},
			connect.CodeInvalidArgument, "batch", "puts[0].value"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := checkTransact(tc.req)
			wantRefusal(t, err, tc.code, tc.reason, tc.field)
		})
	}
}

func TestAnItemRoundTripsThroughItsAttributes(t *testing.T) {
	in := &stored{
		key: []byte("a/b"), version: 7, value: []byte{0, 1, 2, 255}, hasExp: true, expMs: 1_700_000_123_456,
		indexes: sortEntries([]entry{{"owner", []byte("bob")}, {"kind", []byte{0, 255}}, {"owner", []byte("alice")}, {"owner", []byte("bob")}}),
	}
	if len(in.indexes) != 3 || in.indexes[0].name != "kind" || string(in.indexes[1].value) != "alice" {
		t.Fatalf("entries sorted by name, then value, without repeats: %v", in.indexes)
	}
	out, err := decode(in.attributes())
	if err != nil {
		t.Fatal(err)
	}
	if string(out.key) != "a/b" || out.version != 7 || !bytes.Equal(out.value, in.value) || !out.hasExp || out.expMs != in.expMs || len(out.indexes) != 3 {
		t.Fatalf("round trip: %+v", out)
	}
	di := out.driverItem()
	if di.GetExpiresAt().AsTime().UnixMilli() != in.expMs || di.GetIndexes()[0].GetName() != "kind" {
		t.Fatalf("driver item: %v", di)
	}
	// An empty value and no expiry stay as they were.
	bare, err := decode((&stored{key: []byte("k"), version: 1}).attributes())
	if err != nil || bare.hasExp || len(bare.value) != 0 || bare.driverItem().GetExpiresAt() != nil {
		t.Fatalf("bare item: %+v %v", bare, err)
	}
	// The time an item shows is the milliseconds it holds.
	for _, ms := range []int64{0, 1, 999, 1000, 1_700_000_123_456} {
		if got := rules.Millis((&stored{key: []byte("k"), version: 1, hasExp: true, expMs: ms}).driverItem().GetExpiresAt()); got != ms {
			t.Errorf("%d came back as %d", ms, got)
		}
	}
}

func TestTheTimeToLiveNeverComesBeforeTheExpiry(t *testing.T) {
	for ms, want := range map[int64]int64{1000: 1, 1001: 2, 1999: 2, 2000: 2, 0: 0, -5: 0} {
		if got := ttlSeconds(ms); got != want {
			t.Errorf("ttlSeconds(%d) = %d, want %d", ms, got, want)
		}
	}
	s := &stored{hasExp: true, expMs: 1500}
	if !s.live(1499) || s.live(1500) || s.live(2000) {
		t.Error("an item is live strictly before its expiry")
	}
	var none *stored
	if none.live(0) {
		t.Error("no item is not live")
	}
}

func TestTheTimeToLiveOfTheLargestExpiryDoesNotOverflow(t *testing.T) {
	if got, want := ttlSeconds(math.MaxInt64), int64(math.MaxInt64/1000+1); got != want {
		t.Fatalf("ttlSeconds(MaxInt64) = %d, want %d", got, want)
	}
}

func TestIndexEntriesOfAnItemAndOfAValueAreInDifferentPartitions(t *testing.T) {
	a := entryPKBytes(entry{"n", []byte("v")})
	b := entryPKBytes(entry{"n", []byte("w")})
	c := entryPKBytes(entry{"nv", nil})
	if bytes.Equal(a, b) || bytes.Equal(a, c) || a[0] != partEntry {
		t.Fatal("two entries share a partition")
	}
}
