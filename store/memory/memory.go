// Package memory is the memory driver of the item port in Go: the item contract over a map under a mutex, for the tests of a Go host and
// for a host that needs a store without a backend, on every installation shape and on AWS Lambda, where no second process runs beside it.
// It keeps nothing across a restart (record 0017). The Rust crate in this directory is the same driver, and is the one that is released as
// a program; both pass the same conformance kit.
package memory

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/codec"
	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/store/export"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
	"atoom.id/store/rules"
)

const (
	// DefaultSweepInterval is how often RunSweeper sweeps.
	DefaultSweepInterval = 30 * time.Second
	// DefaultRetention is how long the change log keeps a row.
	DefaultRetention = time.Hour
	// MaxRetention is the longest that it can keep one.
	MaxRetention = 7 * 24 * time.Hour

	// idempotentKeys is how many of the newest idempotency keys of an item are kept (record 0044).
	idempotentKeys = 128
	// tailBatch is the most rows one look of a tail takes, and tailPoll how often a tail looks.
	tailBatch = 500
	tailPoll  = 50 * time.Millisecond
)

// Options are the choices of a host. The zero value is a store with the defaults.
type Options struct {
	SweepInterval time.Duration // of RunSweeper; 0 is DefaultSweepInterval
	Retention     time.Duration // of the change log; 0 is DefaultRetention, at most MaxRetention
	AllowRestore  bool          // serves Restore: whoever can call it can name the version of an item
	// Clock says what time it is, for the tests of a host: by it an item ends and the change log is trimmed. nil is the real clock. The
	// store calls it with its lock held, so it must not call the store. RunSweeper still ticks by the real clock.
	Clock func() time.Time
}

// Store is the engine. It is an ItemServiceHandler.
type Store struct {
	storev1alpha1connect.UnimplementedItemServiceHandler
	options Options
	now     func() time.Time

	mu    sync.Mutex
	state state
}

var _ storev1alpha1connect.ItemServiceHandler = (*Store)(nil)

// New is an empty store.
func New(o Options) (*Store, error) {
	if o.SweepInterval == 0 {
		o.SweepInterval = DefaultSweepInterval
	}
	if o.Retention == 0 {
		o.Retention = DefaultRetention
	}
	if o.SweepInterval < 0 {
		return nil, errors.New("memory: the sweep interval is negative")
	}
	if o.Retention < 0 || o.Retention > MaxRetention {
		return nil, errors.New("memory: the retention of the change log is 0 to 7 days")
	}
	s := &Store{options: o, now: o.Clock}
	if s.now == nil {
		s.now = time.Now
	}
	s.Reset()
	return s, nil
}

// Handler is the ConnectRPC handler of the store and its path. No error of it holds a value of a request (common/codec).
func (s *Store) Handler(opts ...connect.HandlerOption) (string, http.Handler) {
	return storev1alpha1connect.NewItemServiceHandler(s, codec.HandlerOptions(opts...)...)
}

// Reset starts again with an empty store and a log with a new epoch, as a restore into a new database does.
func (s *Store) Reset() {
	var epoch uint64
	for epoch == 0 {
		var b [8]byte
		_, _ = rand.Read(b[:]) // never fails
		epoch = binary.BigEndian.Uint64(b[:])
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// The log starts with a row of its own, so that its head is never 0, which means "from now".
	s.state = state{items: map[string]*row{}, epoch: epoch, log: []logRow{{sequence: 1, at: s.nowMs()}}, nextExpiry: math.MaxInt64}
}

// Sweep is one tick of the sweeper: it frees the expired items, logs the removal of those that were logged, and trims the change log past
// its retention.
func (s *Store) Sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowMs()
	s.state.sweep(now)
	s.state.trim(now - s.options.Retention.Milliseconds())
}

// RunSweeper sweeps until ctx ends. A host runs it beside the handler.
func (s *Store) RunSweeper(ctx context.Context) {
	t := time.NewTicker(s.options.SweepInterval)
	defer t.Stop()
	for {
		s.Sweep()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Store) nowMs() int64 { return s.now().UnixMilli() }

// answer is what an add with an idempotency key answered first.
type answer struct {
	key     string
	counter int64
	version uint64
}

type row struct {
	version uint64
	value   []byte
	expires *int64 // milliseconds since the epoch
	logged  bool   // written with a change-log row, so its removal is logged too
	indexes []*commonv1alpha1.IndexEntry
	counter int64
	answers []answer // the oldest first
}

func (r *row) live(now int64) bool { return r != nil && (r.expires == nil || *r.expires > now) }

// remember records the answer of an add, and forgets the oldest beyond idempotentKeys.
func (r *row) remember(key string) {
	if key == "" {
		return
	}
	if len(r.answers) == idempotentKeys {
		r.answers = slices.Delete(r.answers, 0, 1)
	}
	r.answers = append(r.answers, answer{key, r.counter, r.version})
}

// item is a copy that shares no memory with the store.
func (r *row) item(key string) *storev1alpha1.DriverItem {
	it := &storev1alpha1.DriverItem{Key: []byte(key), Version: r.version, Value: bytes.Clone(r.value), Counter: r.counter, Indexes: rules.Entries(r.indexes)}
	if r.expires != nil {
		it.ExpiresAt = rules.Timestamp(*r.expires)
	}
	return it
}

func (r *row) is(it rules.Restored) bool {
	return r.version == it.Version && bytes.Equal(r.value, it.Value) && r.logged == it.Logged && r.counter == it.Counter &&
		(r.expires == nil) == (it.Expires == nil) && (r.expires == nil || *r.expires == *it.Expires) &&
		slices.EqualFunc(r.indexes, it.Indexes, func(a, b *commonv1alpha1.IndexEntry) bool {
			return a.GetName() == b.GetName() && bytes.Equal(a.GetValue(), b.GetValue())
		})
}

type logRow struct {
	sequence uint64
	key      string
	version  uint64
	deleted  bool
	at       int64 // when it was written
}

// state is everything the store holds. Its methods run under the mutex of the store.
type state struct {
	items map[string]*row
	keys  []string // of items, sorted
	log   []logRow
	epoch uint64
	// floor is the highest sequence that a trim removed. A tail from below it, or one that falls behind it, is expired.
	floor uint64
	// nextExpiry is a time before which no item expires, so that a tail costs no walk of the items.
	nextExpiry int64
}

func (st *state) set(key string, r *row) {
	if _, held := st.items[key]; !held {
		i, _ := slices.BinarySearch(st.keys, key)
		st.keys = slices.Insert(st.keys, i, key)
	}
	st.items[key] = r
	if r.expires != nil {
		st.nextExpiry = min(st.nextExpiry, *r.expires)
	}
}

func (st *state) remove(key string) {
	if i, held := slices.BinarySearch(st.keys, key); held {
		st.keys = slices.Delete(st.keys, i, i+1)
		delete(st.items, key)
	}
}

// next is the version of an item that is made now. Over an item past its expiry the version continues, so it never goes back.
func (st *state) next(key string) uint64 {
	if r := st.items[key]; r != nil {
		return r.version + 1
	}
	return 1
}

// under calls each with the live items under prefix whose key is after the key after, in order, until it returns false.
func (st *state) under(prefix, after string, now int64, each func(string, *row) bool) {
	i, found := slices.BinarySearch(st.keys, max(prefix, after))
	if found && after != "" {
		i++
	}
	for _, k := range st.keys[i:] {
		if !strings.HasPrefix(k, prefix) {
			return
		}
		if r := st.items[k]; r.live(now) && !each(k, r) {
			return
		}
	}
}

func (st *state) head() uint64 {
	if len(st.log) == 0 {
		return st.floor
	}
	return st.log[len(st.log)-1].sequence
}

func (st *state) record(key string, version uint64, deleted bool, now int64) {
	st.log = append(st.log, logRow{st.head() + 1, key, version, deleted, now})
}

func (st *state) sweep(now int64) {
	if st.nextExpiry > now {
		return
	}
	st.nextExpiry = math.MaxInt64
	st.keys = slices.DeleteFunc(st.keys, func(k string) bool {
		r := st.items[k]
		if r.live(now) {
			if r.expires != nil {
				st.nextExpiry = min(st.nextExpiry, *r.expires)
			}
			return false
		}
		if r.logged {
			st.record(k, r.version, true, now)
		}
		delete(st.items, k)
		return true
	})
}

// trim removes the first rows of the log that were written before cutoff. A row that the clock put out of order waits for a later trim, so
// the log has no gap.
func (st *state) trim(cutoff int64) {
	n := slices.IndexFunc(st.log, func(r logRow) bool { return r.at >= cutoff })
	if n < 0 {
		n = len(st.log)
	}
	if n > 0 {
		st.floor = st.log[n-1].sequence
		st.log = slices.Clone(st.log[n:])
	}
}

// after are the rows of the log after a sequence, at most tailBatch.
func (st *state) after(last uint64) []logRow {
	i, _ := slices.BinarySearchFunc(st.log, last+1, func(r logRow, n uint64) int {
		switch {
		case r.sequence < n:
			return -1
		case r.sequence > n:
			return 1
		}
		return 0
	})
	return slices.Clone(st.log[i:min(len(st.log), i+tailBatch)])
}

// Capabilities says what the driver offers: every call. It is lossy, because a restart loses every write.
func (s *Store) Capabilities(context.Context, *connect.Request[storev1alpha1.CapabilitiesRequest]) (*connect.Response[storev1alpha1.CapabilitiesResponse], error) {
	return connect.NewResponse(&storev1alpha1.CapabilitiesResponse{
		Store: "memory", TailLog: true, Durability: storev1alpha1.Durability_DURABILITY_LOSSY, Counter: true, CounterIdempotent: true,
		CounterIdempotentKeys: idempotentKeys, Restore: s.options.AllowRestore, Export: storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_SNAPSHOT,
	}), nil
}

// Get reads one item. One mutex makes every read linearizable.
func (s *Store) Get(_ context.Context, req *connect.Request[storev1alpha1.ItemGetRequest]) (*connect.Response[storev1alpha1.ItemGetResponse], error) {
	key := string(req.Msg.GetKey())
	if err := rules.CheckKey(req.Msg.GetKey(), "key"); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.state.items[key]
	if !r.live(s.nowMs()) {
		return nil, rules.Refuse(connect.CodeNotFound, "absent", "")
	}
	return connect.NewResponse(&storev1alpha1.ItemGetResponse{Item: r.item(key)}), nil
}

// Query lists items by key prefix, or by index entry, in key order.
func (s *Store) Query(_ context.Context, req *connect.Request[storev1alpha1.QueryRequest]) (*connect.Response[storev1alpha1.QueryResponse], error) {
	m := req.Msg
	if len(m.GetPrefix()) > 0 {
		if err := rules.CheckKey(m.GetPrefix(), "prefix"); err != nil {
			return nil, err
		}
	}
	size, err := rules.PageSize(m.GetPageSize())
	if err != nil {
		return nil, err
	}
	if err := rules.CheckToken(m.GetPageToken(), m.GetPrefix()); err != nil {
		return nil, err
	}
	if m.GetIndex() == "" && len(m.GetIndexValue()) > 0 {
		return nil, rules.Refuse(connect.CodeInvalidArgument, "index", "index")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res := &storev1alpha1.QueryResponse{LogHead: s.state.head(), LogEpoch: s.state.epoch}
	s.state.under(string(m.GetPrefix()), string(m.GetPageToken()), s.nowMs(), func(k string, r *row) bool {
		if m.GetIndex() != "" && !slices.ContainsFunc(r.indexes, func(e *commonv1alpha1.IndexEntry) bool {
			return e.GetName() == m.GetIndex() && bytes.Equal(e.GetValue(), m.GetIndexValue())
		}) {
			return true
		}
		if len(res.Items) == size {
			res.NextPageToken = res.Items[size-1].GetKey()
			return false
		}
		res.Items = append(res.Items, r.item(k))
		return true
	})
	return connect.NewResponse(res), nil
}

// Transact checks every condition, then writes; nothing after the conditions can fail.
func (s *Store) Transact(_ context.Context, req *connect.Request[storev1alpha1.TransactRequest]) (*connect.Response[storev1alpha1.TransactResponse], error) {
	m := req.Msg
	expected, err := rules.CheckTransact(m)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, now := &s.state, s.nowMs()
	for i, c := range m.GetConditions() {
		r := st.items[string(c.GetKey())]
		live := r.live(now)
		if !expected[i].Held(live, versionOf(r)) {
			return nil, rules.Unmet(i)
		}
	}
	for _, d := range m.GetDeletes() {
		key := string(d.GetKey())
		// An item that was written with a log row is logged when it is removed, expired or not.
		if r := st.items[key]; r != nil {
			st.remove(key)
			if d.GetLog() || r.logged {
				st.record(key, r.version, true, now)
			}
		}
	}
	res := &storev1alpha1.TransactResponse{}
	for _, p := range m.GetPuts() {
		key := string(p.GetKey())
		r := &row{version: st.next(key), value: bytes.Clone(p.GetValue()), expires: rules.Expiry(p.GetExpiresAt()), logged: p.GetLog(), indexes: rules.Entries(p.GetIndexes())}
		st.set(key, r)
		if r.logged {
			st.record(key, r.version, false, now)
		}
		res.Items = append(res.Items, r.item(key))
	}
	return connect.NewResponse(res), nil
}

func versionOf(r *row) uint64 {
	if r == nil {
		return 0
	}
	return r.version
}

// Add is one step under the mutex, so adds at the same time lose nothing and never pass the ceiling.
func (s *Store) Add(_ context.Context, req *connect.Request[storev1alpha1.AddRequest]) (*connect.Response[storev1alpha1.AddResponse], error) {
	m := req.Msg
	most, err := rules.CheckAdd(m)
	if err != nil {
		return nil, err
	}
	// A delta above the ceiling fits nowhere: the call is judged on its own arguments before its key (record 0044).
	if most < 0 {
		return nil, rules.CeilingRefused()
	}
	key := string(m.GetKey())
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.state.items[key]
	if !r.live(s.nowMs()) {
		r = &row{version: s.state.next(key), expires: rules.Expiry(m.GetExpiresAt()), counter: m.GetDelta()}
		s.state.set(key, r)
	} else {
		// A repeat is judged before the ceiling, so an add that was made is never refused for what the counter is now.
		if i := slices.IndexFunc(r.answers, func(a answer) bool { return a.key == m.GetIdempotencyKey() }); i >= 0 {
			return connect.NewResponse(&storev1alpha1.AddResponse{Counter: r.answers[i].counter, Version: r.answers[i].version, Replayed: true}), nil
		}
		if r.counter > most {
			return nil, rules.CeilingRefused()
		}
		r.counter += m.GetDelta()
		r.version++
	}
	r.remember(m.GetIdempotencyKey())
	return connect.NewResponse(&storev1alpha1.AddResponse{Counter: r.counter, Version: r.version}), nil
}

// Restore writes items at the versions they had, each only where the store holds nothing.
func (s *Store) Restore(_ context.Context, req *connect.Request[storev1alpha1.RestoreRequest]) (*connect.Response[storev1alpha1.RestoreResponse], error) {
	if !s.options.AllowRestore {
		return nil, rules.Refuse(connect.CodeUnimplemented, "restore", "")
	}
	items, err := rules.CheckRestore(req.Msg)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, now := &s.state, s.nowMs()
	res := &storev1alpha1.RestoreResponse{}
	for _, it := range items {
		// Whatever is held stays, an item past its expiry too: its version must not go back.
		held, outcome := st.items[it.Key], storev1alpha1.RestoreOutcome_RESTORE_OUTCOME_TAKEN
		switch {
		case it.Expires != nil && *it.Expires <= now:
			outcome = storev1alpha1.RestoreOutcome_RESTORE_OUTCOME_EXPIRED
		case held == nil:
			outcome = storev1alpha1.RestoreOutcome_RESTORE_OUTCOME_RESTORED
			st.set(it.Key, &row{version: it.Version, value: bytes.Clone(it.Value), expires: it.Expires, logged: it.Logged, indexes: it.Indexes, counter: it.Counter})
			if it.Logged {
				st.record(it.Key, it.Version, false, now)
			}
		case held.is(it):
			outcome = storev1alpha1.RestoreOutcome_RESTORE_OUTCOME_SAME
		}
		res.Outcomes = append(res.Outcomes, outcome)
	}
	return connect.NewResponse(res), nil
}

// Export copies the items under the mutex and then sends the copy, so a slow caller holds up nobody. The copy takes as much memory as the
// items, and nothing bounds how many exports run at once.
func (s *Store) Export(_ context.Context, req *connect.Request[storev1alpha1.ExportRequest], stream *connect.ServerStream[storev1alpha1.ExportResponse]) error {
	const snapshot = storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_SNAPSHOT
	prefixes, err := export.CheckRequest(req.Msg, snapshot)
	if err != nil {
		return err
	}
	if len(prefixes) == 0 {
		prefixes = [][]byte{nil}
	}
	var items []*storev1alpha1.StoredItem
	s.mu.Lock()
	now := s.nowMs()
	for _, p := range prefixes {
		s.state.under(string(p), "", now, func(k string, r *row) bool {
			items = append(items, &storev1alpha1.StoredItem{Item: r.item(k), Logged: r.logged})
			return true
		})
	}
	s.mu.Unlock()
	w := export.NewWriter(stream.Send)
	if err := w.Start(snapshot, rules.Timestamp(now)); err != nil {
		return err
	}
	for _, it := range items {
		if err := w.Add(it); err != nil {
			return err
		}
	}
	return w.EndAt(rules.Timestamp(now))
}

// TailLog streams the change log from a sequence until the caller goes away, or until the log no longer holds what the caller has not seen.
func (s *Store) TailLog(ctx context.Context, req *connect.Request[storev1alpha1.TailLogRequest], stream *connect.ServerStream[storev1alpha1.TailLogResponse]) error {
	expired := func() error { return rules.Refuse(connect.CodeFailedPrecondition, "sequence_expired", "from_sequence") }
	s.mu.Lock()
	epoch, last := s.state.epoch, s.state.head()
	if from := req.Msg.GetFromSequence(); from != 0 {
		if from < s.state.floor || from > last || req.Msg.GetLogEpoch() != epoch {
			s.mu.Unlock()
			return expired()
		}
		last = from
	}
	s.mu.Unlock()
	// The headers go now: a client waits for them, and a tail from the head may have no row for a long time.
	if err := stream.Send(nil); err != nil {
		return nil //nolint:nilerr // the caller went away
	}
	t := time.NewTicker(tailPoll)
	defer t.Stop()
	for {
		s.mu.Lock()
		if s.state.epoch != epoch || s.state.floor > last {
			s.mu.Unlock()
			return expired()
		}
		s.state.sweep(s.nowMs()) // an expiry reaches a watcher before the next tick of the sweeper
		rows := s.state.after(last)
		s.mu.Unlock()
		for _, r := range rows {
			if err := stream.Send(&storev1alpha1.TailLogResponse{Sequence: r.sequence, Key: []byte(r.key), Version: r.version, Deleted: r.deleted}); err != nil {
				return nil //nolint:nilerr // the caller went away
			}
			last = r.sequence
		}
		if len(rows) == tailBatch {
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}
