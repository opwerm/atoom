package rules

import (
	"math"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/common/refusal"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
)

func refusedAs(t *testing.T, name string, err error, code connect.Code, reason, field string) {
	t.Helper()
	r, _ := refusal.Reason(err)
	f, _ := refusal.FieldPath(err)
	if err == nil || connect.CodeOf(err) != code || r != reason || f != field {
		t.Errorf("%s: %v with the reason %q at %q, want %v, %q at %q", name, err, r, f, code, reason, field)
	}
}

func TestAKeyIsPrintableASCIIWithoutASpace(t *testing.T) {
	for _, k := range []string{"a", "a/b:c", strings.Repeat("x", maxKey)} {
		if err := CheckKey([]byte(k), "key"); err != nil {
			t.Errorf("%q: %v", k, err)
		}
	}
	for _, k := range []string{"", "a b", "a\x00", "a\x00b", "é", strings.Repeat("x", maxKey+1)} {
		refusedAs(t, k, CheckKey([]byte(k), "key"), connect.CodeInvalidArgument, "address", "key")
	}
}

func TestAPage(t *testing.T) {
	for in, want := range map[int32]int{0: 100, 1: 1, 500: 500, 501: 500} {
		if got, err := PageSize(in); err != nil || got != want {
			t.Errorf("%d: %d, %v", in, got, err)
		}
	}
	_, err := PageSize(-1)
	refusedAs(t, "a negative size", err, connect.CodeInvalidArgument, "argument", "page_size")
	for _, token := range []string{"", "a/1"} {
		if err := CheckToken([]byte(token), []byte("a/")); err != nil {
			t.Errorf("%q: %v", token, err)
		}
	}
	for _, token := range []string{"b/1", "a b"} {
		refusedAs(t, token, CheckToken([]byte(token), []byte("a/")), connect.CodeInvalidArgument, "address", "page_token")
	}
	refusedAs(t, "a bad token of no prefix", CheckToken([]byte("a /x"), nil), connect.CodeInvalidArgument, "address", "page_token")
}

func TestATransactIsCheckedWhole(t *testing.T) {
	type (
		req  = storev1alpha1.TransactRequest
		cond = storev1alpha1.Condition
		put  = storev1alpha1.Put
		del  = storev1alpha1.Delete
	)
	k := []byte("k")
	many := &req{}
	for range maxOps + 1 {
		many.Deletes = append(many.Deletes, &del{Key: k})
	}
	for _, c := range []struct {
		name          string
		req           *req
		reason, field string
	}{
		{"a condition that expects nothing", &req{Conditions: []*cond{{Key: k}}}, "batch", "conditions[0].expect"},
		{"absent: false", &req{Conditions: []*cond{{Key: k, Expect: &storev1alpha1.Condition_Absent{}}}}, "batch", "conditions[0].expect"},
		{"a condition on a bad key", &req{Conditions: []*cond{{Expect: &storev1alpha1.Condition_Absent{Absent: true}}}}, "address", "conditions[0].key"},
		{"a key put twice", &req{Puts: []*put{{Key: k}, {Key: k}}}, "batch", "puts[1].key"},
		{"a key put and deleted", &req{Puts: []*put{{Key: k}}, Deletes: []*del{{Key: k}}}, "batch", "deletes[0].key"},
		{"an entry with no name", &req{Puts: []*put{{Key: k, Indexes: []*commonv1alpha1.IndexEntry{{Value: k}}}}}, "index", "puts[0].indexes[0].name"},
		{"a bad key", &req{Deletes: []*del{{Key: []byte("a b")}}}, "address", "deletes[0].key"},
		{"too many", many, "batch", "conditions"},
	} {
		_, err := CheckTransact(c.req)
		refusedAs(t, c.name, err, connect.CodeInvalidArgument, c.reason, c.field)
	}
	got, err := CheckTransact(&req{Conditions: []*cond{
		{Key: k, Expect: &storev1alpha1.Condition_Absent{Absent: true}}, {Key: k, Expect: &storev1alpha1.Condition_Version{Version: 3}},
	}, Puts: []*put{{Key: k, Log: true}}})
	if err != nil || len(got) != 2 || got[0] != (Expectation{Absent: true}) || got[1] != (Expectation{Version: 3}) {
		t.Errorf("%v, %v", got, err)
	}
	refusedAs(t, "unmet", Unmet(1), connect.CodeAborted, "version", "conditions[1]")
}

// What an engine adds is checked where the operation or the entry is: the first fault in the order of the request is the one refused.
func TestWhatAnEngineAddsKeepsTheOrderOfTheRequest(t *testing.T) {
	k, j := []byte("k"), []byte("j")
	no := func(field string) error { return Refuse(connect.CodeInvalidArgument, "batch", field) }
	en := Engine{
		Put: func(_ int, p *storev1alpha1.Put) error {
			if len(p.GetValue()) > 0 {
				return no("put")
			}
			return nil
		},
		Delete:   func(int, *storev1alpha1.Delete) error { return no("delete") },
		Entry:    func(e *commonv1alpha1.IndexEntry, path string) error { return CheckEntry(e, path, 2, 2) },
		Item:     func(int, *storev1alpha1.StoredItem) error { return nil },
		Restored: func(int, Restored) error { return no("restored") },
	}
	entry := func(name, value string) *commonv1alpha1.IndexEntry {
		return &commonv1alpha1.IndexEntry{Name: name, Value: []byte(value)}
	}
	for _, c := range []struct {
		name          string
		req           *storev1alpha1.TransactRequest
		reason, field string
	}{
		{"the engine's before a later put's", &storev1alpha1.TransactRequest{Puts: []*storev1alpha1.Put{{Key: k, Value: k}, {}}}, "batch", "put"},
		{"a later put's before the engine's", &storev1alpha1.TransactRequest{Puts: []*storev1alpha1.Put{{Key: k}, {Value: k}}}, "address", "puts[1].key"},
		{"a long value of an entry before a later entry with no name", &storev1alpha1.TransactRequest{Puts: []*storev1alpha1.Put{{Key: k, Indexes: []*commonv1alpha1.IndexEntry{entry("a", "abc"), entry("", "")}}}}, "index", "puts[0].indexes[0].value"},
		{"a long name", &storev1alpha1.TransactRequest{Puts: []*storev1alpha1.Put{{Key: k, Indexes: []*commonv1alpha1.IndexEntry{entry("abc", "abc")}}}}, "index", "puts[0].indexes[0].name"},
		{"a delete", &storev1alpha1.TransactRequest{Deletes: []*storev1alpha1.Delete{{Key: j}}}, "batch", "delete"},
	} {
		_, err := CheckTransactFor(c.req, en)
		refusedAs(t, c.name, err, connect.CodeInvalidArgument, c.reason, c.field)
	}
	_, err := CheckRestoreFor(&storev1alpha1.RestoreRequest{Items: []*storev1alpha1.StoredItem{{Item: &storev1alpha1.DriverItem{Key: k, Version: 1}}, {}}}, en)
	refusedAs(t, "an item the engine refuses before a later bad one", err, connect.CodeInvalidArgument, "batch", "restored")
}

func TestAConditionHolds(t *testing.T) {
	for _, c := range []struct {
		e       Expectation
		live    bool
		version uint64
		want    bool
	}{
		{Expectation{Absent: true}, false, 0, true},
		{Expectation{Absent: true}, false, 4, true}, // expired and not yet freed
		{Expectation{Absent: true}, true, 4, false},
		{Expectation{Version: 4}, true, 4, true},
		{Expectation{Version: 4}, true, 5, false},
		{Expectation{Version: 4}, false, 4, false},
		{Expectation{}, false, 0, false}, // version 0 is not another word for absent
	} {
		if got := c.e.Held(c.live, c.version); got != c.want {
			t.Errorf("%+v over live=%v version=%d: %v", c.e, c.live, c.version, got)
		}
	}
}

func TestAnAddIsBoundedBeforeAnythingIsRead(t *testing.T) {
	add := func(key string, delta, ceiling int64) *storev1alpha1.AddRequest {
		return &storev1alpha1.AddRequest{Key: []byte(key), Delta: delta, Ceiling: ceiling}
	}
	for _, c := range []struct {
		req  *storev1alpha1.AddRequest
		most int64
	}{
		{add("k", 1, 10), 9}, {add("k", 3, 0), -3}, {add("k", math.MaxInt64, 0), -math.MaxInt64}, {add("k", 1, math.MaxInt64), math.MaxInt64 - 1},
	} {
		if most, err := CheckAdd(c.req); err != nil || most != c.most {
			t.Errorf("%v: %d, %v, want %d", c.req, most, err, c.most)
		}
	}
	long, spaced := add("k", 1, 1), add("k", 1, 1)
	long.IdempotencyKey, spaced.IdempotencyKey = strings.Repeat("x", maxIdempotencyKey+1), "a b"
	for _, c := range []struct {
		name          string
		req           *storev1alpha1.AddRequest
		reason, field string
	}{
		{"a bad key", add("a b", 1, 1), "address", "key"},
		{"no delta", add("k", 0, 1), "counter", "delta"},
		{"a negative delta", add("k", -1, 1), "counter", "delta"},
		{"a negative ceiling", add("k", 1, -1), "counter", "ceiling"},
		{"a long idempotency key", long, "idempotency_key", "idempotency_key"},
		{"a space in the idempotency key", spaced, "idempotency_key", "idempotency_key"},
	} {
		_, err := CheckAdd(c.req)
		refusedAs(t, c.name, err, connect.CodeInvalidArgument, c.reason, c.field)
	}
	refusedAs(t, "the ceiling", CeilingRefused(), connect.CodeResourceExhausted, "ceiling", "ceiling")
}

func TestARestoreIsCheckedWhole(t *testing.T) {
	stored := func(change func(*storev1alpha1.DriverItem)) *storev1alpha1.StoredItem {
		it := &storev1alpha1.DriverItem{Key: []byte("k"), Version: 1}
		change(it)
		return &storev1alpha1.StoredItem{Item: it, Logged: true}
	}
	same := func(*storev1alpha1.DriverItem) {}
	many := make([]*storev1alpha1.StoredItem, maxRestore+1)
	for _, c := range []struct {
		name          string
		items         []*storev1alpha1.StoredItem
		reason, field string
	}{
		{"too many", many, "batch", "items"},
		{"nothing in an item", []*storev1alpha1.StoredItem{{}}, "address", "items[0].item.key"},
		{"a key twice", []*storev1alpha1.StoredItem{stored(same), stored(same)}, "batch", "items[1].item.key"},
		{"no version", []*storev1alpha1.StoredItem{stored(func(i *storev1alpha1.DriverItem) { i.Version = 0 })}, "version", "items[0].item.version"},
		{"a version at the end of the range", []*storev1alpha1.StoredItem{stored(func(i *storev1alpha1.DriverItem) { i.Version = maxRestoreVersion + 1 })}, "version", "items[0].item.version"},
		{"a negative counter", []*storev1alpha1.StoredItem{stored(func(i *storev1alpha1.DriverItem) { i.Counter = -1 })}, "counter", "items[0].item.counter"},
		{"an entry with no name", []*storev1alpha1.StoredItem{stored(func(i *storev1alpha1.DriverItem) { i.Indexes = []*commonv1alpha1.IndexEntry{{Name: "a"}, {}} })}, "index", "items[0].item.indexes[1].name"},
	} {
		_, err := CheckRestore(&storev1alpha1.RestoreRequest{Items: c.items})
		refusedAs(t, c.name, err, connect.CodeInvalidArgument, c.reason, c.field)
	}
	got, err := CheckRestore(&storev1alpha1.RestoreRequest{Items: []*storev1alpha1.StoredItem{stored(func(i *storev1alpha1.DriverItem) {
		i.Version, i.Counter, i.ExpiresAt = maxRestoreVersion, 7, Timestamp(1500)
	})}})
	if err != nil || len(got) != 1 || got[0].Key != "k" || got[0].Version != maxRestoreVersion || got[0].Counter != 7 || !got[0].Logged || *got[0].Expires != 1500 {
		t.Errorf("%+v, %v", got, err)
	}
}

func TestEntriesAreSortedWithoutRepeatsInMemoryOfTheirOwn(t *testing.T) {
	e := func(name, value string) *commonv1alpha1.IndexEntry {
		return &commonv1alpha1.IndexEntry{Name: name, Value: []byte(value)}
	}
	in := []*commonv1alpha1.IndexEntry{e("b", "1"), e("a", "2"), e("b", "1"), e("a", "1")}
	out := Entries(in)
	in[1].Value[0] = 'x'
	var text []string
	for _, e := range out {
		text = append(text, e.GetName()+string(e.GetValue()))
	}
	if got := strings.Join(text, " "); got != "a1 a2 b1" {
		t.Errorf("the entries are %q", got)
	}
}

// Millis is rules::ts_to_ms of the Rust engines: it saturates, and it rounds down. A form that wraps would store an expiry far in the future
// as one in the past.
func TestTimestampsSaturateAndRoundDown(t *testing.T) {
	for _, tc := range []struct {
		seconds int64
		nanos   int32
		want    int64
	}{
		{math.MaxInt64 / 1000, 807_000_000, math.MaxInt64},
		{math.MaxInt64 / 1000, 807_999_999, math.MaxInt64},
		{math.MaxInt64 / 1000, 808_000_000, math.MaxInt64},
		{math.MaxInt64/1000 + 1, 0, math.MaxInt64},
		{math.MaxInt64, math.MaxInt32, math.MaxInt64},
		{math.MinInt64 / 1000, -808_000_000, math.MinInt64},
		{math.MinInt64 / 1000, -809_000_000, math.MinInt64},
		{math.MinInt64/1000 - 1, 0, math.MinInt64},
		{math.MinInt64, math.MinInt32, math.MinInt64},
		{0, -1, -1},
		{0, -1_000_000, -1},
		{0, -1_000_001, -2},
		{-1, 500_000_000, -500},
		{0, 1_999_999, 1},
		{1_700_000_000, 123_456_789, 1_700_000_000_123},
	} {
		if got := Millis(&timestamppb.Timestamp{Seconds: tc.seconds, Nanos: tc.nanos}); got != tc.want {
			t.Errorf("(%d s, %d ns) is %d ms, want %d", tc.seconds, tc.nanos, got, tc.want)
		}
	}
	if got := Timestamp(math.MinInt64); got.GetSeconds() != math.MinInt64/1000-1 || got.GetNanos() != 192_000_000 {
		t.Errorf("the least time is %d s %d ns", got.GetSeconds(), got.GetNanos())
	}
	if got := Timestamp(math.MaxInt64); got.GetSeconds() != math.MaxInt64/1000 || got.GetNanos() != 807_000_000 {
		t.Errorf("the greatest time is %d s %d ns", got.GetSeconds(), got.GetNanos())
	}
	for _, ms := range []int64{-1, 0, 1, 999, 1000, 1_700_000_000_123, math.MaxInt64} {
		if got := Millis(Timestamp(ms)); got != ms {
			t.Errorf("%d comes back as %d", ms, got)
		}
	}
	if Expiry(nil) != nil || *Expiry(Timestamp(5)) != 5 {
		t.Error("an expiry")
	}
}
