// Package rules holds what every engine of the item port applies in the same way: the checks of a request before anything is read, and the
// form of an expiry. The Rust twin is store/conformance/src/rules.rs. An engine with limits of its own (a value, an index entry) gives
// them to the checks as an Engine.
package rules

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/common/refusal"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
)

const (
	// maxPage is the most items a page of Query holds, and defaultPage the page size of a Query that names none.
	maxPage     = 500
	defaultPage = 100
	// maxOps is the most operations (conditions, puts and deletes together) one Transact carries.
	maxOps = 256
	// maxKey is the longest key.
	maxKey = 512
	// maxIdempotencyKey is the longest idempotency key of an Add (record 0044).
	maxIdempotencyKey = 64
	// maxRestore is the most items one Restore carries.
	maxRestore = 100
	// maxRestoreVersion is the highest version a Restore takes: each change adds one, so an item restored at the end of the range could
	// never be changed again.
	maxRestoreVersion = 1 << 62
)

// Refuse is a refusal with a reason of the contract and the path of the field at fault, never a value.
func Refuse(code connect.Code, reason, field string) *connect.Error {
	return refusal.New(code, reason, field)
}

func batch(field string) *connect.Error { return Refuse(connect.CodeInvalidArgument, "batch", field) }

// CheckKey holds a key to the contract: printable ASCII without a space, 1 to 512 bytes.
func CheckKey(key []byte, path string) error {
	if len(key) == 0 || len(key) > maxKey {
		return Refuse(connect.CodeInvalidArgument, "address", path)
	}
	for _, b := range key {
		if b < 0x21 || b > 0x7e {
			return Refuse(connect.CodeInvalidArgument, "address", path)
		}
	}
	return nil
}

// PageSize is the page size of a Query: 0 is the default, more than the maximum is the maximum, a negative size is refused.
func PageSize(n int32) (int, error) {
	switch {
	case n < 0:
		return 0, Refuse(connect.CodeInvalidArgument, "argument", "page_size")
	case n == 0:
		return defaultPage, nil
	case int(n) > maxPage:
		return maxPage, nil
	}
	return int(n), nil
}

// CheckToken holds a page token to the contract: a key under the prefix, of an item or not; the last key of the previous page is one.
func CheckToken(token, prefix []byte) error {
	if len(token) == 0 {
		return nil
	}
	if err := CheckKey(token, "page_token"); err != nil {
		return err
	}
	if !bytes.HasPrefix(token, prefix) {
		return Refuse(connect.CodeInvalidArgument, "address", "page_token")
	}
	return nil
}

// Expectation is what a condition expects of its key: that it is absent, or that it is at Version.
type Expectation struct {
	Absent  bool
	Version uint64
}

// Held says whether the condition holds for a live item at version, or for none.
func (e Expectation) Held(live bool, version uint64) bool {
	if e.Absent {
		return !live
	}
	return live && version == e.Version
}

// Engine is what one engine checks besides the contract. Each function is called after the contract's checks of the same operation or
// entry, so that the fault that is refused is the first one in the order of the request. A nil function checks nothing.
type Engine struct {
	// Put is called for each put of a Transact, after its key and before its index entries.
	Put func(i int, p *storev1alpha1.Put) error
	// Delete is called for each delete of a Transact, after its key.
	Delete func(i int, d *storev1alpha1.Delete) error
	// Entry is called for each index entry, of a put or of a restored item, that has a name. The path is that of the entry.
	Entry func(e *commonv1alpha1.IndexEntry, path string) error
	// Item is called for each item of a Restore, after its key, version and counter and before its index entries.
	Item func(i int, it *storev1alpha1.StoredItem) error
	// Restored is called for each item of a Restore that passed every other check, as CheckRestoreFor returns it.
	Restored func(i int, r Restored) error
}

// entries holds the index entries of one put or restored item to the contract, and to what the engine adds. The path is that of the
// put or the item.
func (en Engine) entries(in []*commonv1alpha1.IndexEntry, path string) error {
	for j, e := range in {
		p := fmt.Sprintf("%s.indexes[%d]", path, j)
		if e.GetName() == "" {
			return Refuse(connect.CodeInvalidArgument, "index", p+".name")
		}
		if en.Entry != nil {
			if err := en.Entry(e, p); err != nil {
				return err
			}
		}
	}
	return nil
}

// EntryFits says whether an index entry is within the bounds of an engine that has them: a name of at most maxName bytes with no NUL, and
// a value of at most maxValue bytes. The contract sets no bound.
func EntryFits(name string, value []byte, maxName, maxValue int) bool {
	return nameFits(name, maxName) && len(value) <= maxValue
}

func nameFits(name string, maxName int) bool {
	return len(name) <= maxName && !strings.ContainsRune(name, 0)
}

// CheckEntry refuses an index entry that EntryFits does not take, with the path of its name or of its value.
func CheckEntry(e *commonv1alpha1.IndexEntry, path string, maxName, maxValue int) error {
	switch {
	case !nameFits(e.GetName(), maxName):
		return Refuse(connect.CodeInvalidArgument, "index", path+".name")
	case len(e.GetValue()) > maxValue:
		return Refuse(connect.CodeInvalidArgument, "index", path+".value")
	}
	return nil
}

// CheckTransact checks a Transact request before anything is read and returns what each condition expects, in order.
func CheckTransact(req *storev1alpha1.TransactRequest) ([]Expectation, error) {
	return CheckTransactFor(req, Engine{})
}

// CheckTransactFor is CheckTransact with what an engine checks besides.
func CheckTransactFor(req *storev1alpha1.TransactRequest, en Engine) ([]Expectation, error) {
	if len(req.GetConditions())+len(req.GetPuts())+len(req.GetDeletes()) > maxOps {
		return nil, batch("conditions")
	}
	expected := make([]Expectation, 0, len(req.GetConditions()))
	for i, c := range req.GetConditions() {
		if err := CheckKey(c.GetKey(), fmt.Sprintf("conditions[%d].key", i)); err != nil {
			return nil, err
		}
		switch e := c.GetExpect().(type) {
		case *storev1alpha1.Condition_Absent:
			if !e.Absent {
				// absent: false says nothing a driver could enforce.
				return nil, batch(fmt.Sprintf("conditions[%d].expect", i))
			}
			expected = append(expected, Expectation{Absent: true})
		case *storev1alpha1.Condition_Version:
			expected = append(expected, Expectation{Version: e.Version})
		default:
			return nil, batch(fmt.Sprintf("conditions[%d].expect", i))
		}
	}
	written := map[string]bool{}
	for i, p := range req.GetPuts() {
		if err := CheckKey(p.GetKey(), fmt.Sprintf("puts[%d].key", i)); err != nil {
			return nil, err
		}
		if written[string(p.GetKey())] {
			return nil, batch(fmt.Sprintf("puts[%d].key", i))
		}
		written[string(p.GetKey())] = true
		if en.Put != nil {
			if err := en.Put(i, p); err != nil {
				return nil, err
			}
		}
		if err := en.entries(p.GetIndexes(), fmt.Sprintf("puts[%d]", i)); err != nil {
			return nil, err
		}
	}
	for i, d := range req.GetDeletes() {
		if err := CheckKey(d.GetKey(), fmt.Sprintf("deletes[%d].key", i)); err != nil {
			return nil, err
		}
		if written[string(d.GetKey())] {
			return nil, batch(fmt.Sprintf("deletes[%d].key", i))
		}
		written[string(d.GetKey())] = true
		if en.Delete != nil {
			if err := en.Delete(i, d); err != nil {
				return nil, err
			}
		}
	}
	return expected, nil
}

// CheckAdd holds an Add to the contract before anything is read and returns the most the counter
// may hold before the add: ceiling - delta. With delta at least 1 and ceiling at least 0 the subtraction cannot overflow, and a counter at
// most that bound plus delta cannot either; below 0, no add fits, an absent item's included.
func CheckAdd(req *storev1alpha1.AddRequest) (int64, error) {
	if err := CheckKey(req.GetKey(), "key"); err != nil {
		return 0, err
	}
	if err := checkIdempotencyKey(req.GetIdempotencyKey()); err != nil {
		return 0, err
	}
	if req.GetDelta() < 1 {
		return 0, Refuse(connect.CodeInvalidArgument, "counter", "delta")
	}
	if req.GetCeiling() < 0 {
		return 0, Refuse(connect.CodeInvalidArgument, "counter", "ceiling")
	}
	return req.GetCeiling() - req.GetDelta(), nil
}

// checkIdempotencyKey holds the idempotency key of an Add (record 0044) to the contract: none (empty), or 1 to maxIdempotencyKey bytes of
// printable ASCII without a space.
func checkIdempotencyKey(key string) error {
	if len(key) > maxIdempotencyKey {
		return Refuse(connect.CodeInvalidArgument, "idempotency_key", "idempotency_key")
	}
	for i := range len(key) {
		if key[i] < 0x21 || key[i] > 0x7e {
			return Refuse(connect.CodeInvalidArgument, "idempotency_key", "idempotency_key")
		}
	}
	return nil
}

// CeilingRefused is the refusal of an Add whose sum would pass its ceiling: nothing is written.
func CeilingRefused() *connect.Error {
	return Refuse(connect.CodeResourceExhausted, "ceiling", "ceiling")
}

// Restored is an item of a Restore, checked.
type Restored struct {
	Key     string
	Version uint64
	Value   []byte
	Expires *int64 // milliseconds since the epoch; nil for none
	Counter int64
	Logged  bool
	Indexes []*commonv1alpha1.IndexEntry // sorted, without repeats
}

// CheckRestore checks a Restore request whole, before anything is read, and returns its items in order.
func CheckRestore(req *storev1alpha1.RestoreRequest) ([]Restored, error) {
	return CheckRestoreFor(req, Engine{})
}

// CheckRestoreFor is CheckRestore with what an engine checks besides.
func CheckRestoreFor(req *storev1alpha1.RestoreRequest, en Engine) ([]Restored, error) {
	if len(req.GetItems()) > maxRestore {
		return nil, batch("items")
	}
	seen := make(map[string]bool, len(req.GetItems()))
	items := make([]Restored, 0, len(req.GetItems()))
	for i, stored := range req.GetItems() {
		it := stored.GetItem()
		path := fmt.Sprintf("items[%d].item", i)
		if err := CheckKey(it.GetKey(), path+".key"); err != nil {
			return nil, err
		}
		if seen[string(it.GetKey())] {
			return nil, batch(path + ".key")
		}
		seen[string(it.GetKey())] = true
		if it.GetVersion() == 0 || it.GetVersion() > maxRestoreVersion {
			return nil, Refuse(connect.CodeInvalidArgument, "version", path+".version")
		}
		if it.GetCounter() < 0 {
			return nil, Refuse(connect.CodeInvalidArgument, "counter", path+".counter")
		}
		if en.Item != nil {
			if err := en.Item(i, stored); err != nil {
				return nil, err
			}
		}
		if err := en.entries(it.GetIndexes(), path); err != nil {
			return nil, err
		}
		r := Restored{Key: string(it.GetKey()), Version: it.GetVersion(), Value: it.GetValue(), Expires: Expiry(it.GetExpiresAt()),
			Counter: it.GetCounter(), Logged: stored.GetLogged(), Indexes: Entries(it.GetIndexes())}
		if en.Restored != nil {
			if err := en.Restored(i, r); err != nil {
				return nil, err
			}
		}
		items = append(items, r)
	}
	return items, nil
}

// Expiry is an expiry in milliseconds, nil for none.
func Expiry(t *timestamppb.Timestamp) *int64 {
	if t == nil {
		return nil
	}
	ms := Millis(t)
	return &ms
}

// Entries are index entries as an item keeps them: sorted by name and value, without repeats, in memory of their own.
func Entries(in []*commonv1alpha1.IndexEntry) []*commonv1alpha1.IndexEntry {
	out := make([]*commonv1alpha1.IndexEntry, 0, len(in))
	for _, e := range in {
		out = append(out, &commonv1alpha1.IndexEntry{Name: e.GetName(), Value: bytes.Clone(e.GetValue())})
	}
	compare := func(a, b *commonv1alpha1.IndexEntry) int {
		if c := strings.Compare(a.GetName(), b.GetName()); c != 0 {
			return c
		}
		return bytes.Compare(a.GetValue(), b.GetValue())
	}
	slices.SortFunc(out, compare)
	return slices.CompactFunc(out, func(a, b *commonv1alpha1.IndexEntry) bool { return compare(a, b) == 0 })
}

// Timestamp is the timestamp of a number of milliseconds since the epoch; Millis is the other way (the engines keep expiry in milliseconds).
func Timestamp(ms int64) *timestamppb.Timestamp { return timestamppb.New(time.UnixMilli(ms).UTC()) }

// Millis is the seconds times 1000 plus the nanoseconds divided by 1,000,000 rounded
// down (towards minus infinity), each step saturating at the bounds of int64 instead of wrapping. A timestamp beyond what milliseconds in
// 64 bits hold is the bound, never a value on the other side of zero.
func Millis(t *timestamppb.Timestamp) int64 {
	s := t.GetSeconds()
	var ms int64
	switch {
	case s > math.MaxInt64/1000:
		ms = math.MaxInt64
	case s < math.MinInt64/1000:
		ms = math.MinInt64
	default:
		ms = s * 1000
	}
	n := int64(t.GetNanos())
	sub := n / 1_000_000
	if n%1_000_000 < 0 {
		sub-- // floor, as div_euclid by a positive divisor
	}
	switch {
	case sub > 0 && ms > math.MaxInt64-sub:
		return math.MaxInt64
	case sub < 0 && ms < math.MinInt64-sub:
		return math.MinInt64
	}
	return ms + sub
}

// Unmet is the refusal of a Transact whose condition i does not hold: nothing is written.
func Unmet(i int) *connect.Error {
	return Refuse(connect.CodeAborted, "version", fmt.Sprintf("conditions[%d]", i))
}
