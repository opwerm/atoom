package interop

// The import of a file of wraps (atoom.id/blocks/seal/wrapsfile) into a store: stopped after any call, beside another import, into a full
// store, and of a file that changes under it. The test is here because it needs a driver, which a block may not require; the engines that
// run in a container are in wrapsimport_engines_test.go.

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/wrapsfile"
	"atoom.id/common/refusal"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
)

// labelOf is the block's label of a wrapping key: the lower-case base32 of its RFC 7638 thumbprint.
func labelOf(k *ecdh.PublicKey) string {
	p, enc := k.Bytes(), base64.RawURLEncoding
	sum := sha256.Sum256([]byte(`{"crv":"P-384","kty":"EC","x":"` + enc.EncodeToString(p[1:49]) + `","y":"` + enc.EncodeToString(p[49:]) + `"}`))
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:]))
}

// dump is every item under a prefix, without its versions.
func dump(t *testing.T, items storev1alpha1connect.ItemServiceClient, prefix string) map[string]string {
	t.Helper()
	out := map[string]string{}
	var token []byte
	for {
		res, err := items.Query(context.Background(), connect.NewRequest(&storev1alpha1.QueryRequest{
			Prefix: []byte(prefix), PageSize: 500, PageToken: token, Linearizable: true,
		}))
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range res.Msg.GetItems() {
			out[string(it.GetKey())] = string(it.GetValue())
		}
		if token = res.Msg.GetNextPageToken(); len(token) == 0 {
			return out
		}
	}
}

func putItem(t *testing.T, items storev1alpha1connect.ItemServiceClient, key string, value []byte) {
	t.Helper()
	if _, err := items.Transact(context.Background(), connect.NewRequest(&storev1alpha1.TransactRequest{
		Puts: []*storev1alpha1.Put{{Key: []byte(key), Value: value}},
	})); err != nil {
		t.Fatal(err)
	}
}

func newPublic(t *testing.T) *ecdh.PublicKey {
	t.Helper()
	k, err := ecdh.P384().GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return k.PublicKey()
}

// source is a store with made-up wraps as a block writes them, the file of it and the keys that it is read with.
type source struct {
	items map[string]string // what the store holds, and what an import of the whole file gives
	file  []byte
	keys  []*ecdh.PublicKey // the recipients; the first is the maker
}

func (s *source) expect() wrapsfile.Expect {
	return wrapsfile.Expect{Installation: "site-1", Recipients: s.keys}
}

func (s *source) read(t *testing.T) *wrapsfile.File {
	t.Helper()
	f, err := wrapsfile.Read(bytes.NewReader(s.file), s.expect())
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// newSource writes scopes data keys, each for the keys, and marks for the first three, and exports them.
func newSource(t *testing.T, scopes int, recipients ...*ecdh.PublicKey) *source {
	t.Helper()
	items := memoryItems(t)
	ephemeral := newPublic(t).Bytes()
	for i := range scopes {
		scope := fmt.Sprintf("s%05d", i)
		req := &storev1alpha1.TransactRequest{}
		add := func(key string, m proto.Message) {
			b, err := proto.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			req.Puts = append(req.Puts, &storev1alpha1.Put{Key: []byte(key), Value: b})
		}
		for _, r := range recipients {
			add("seal/wrap2/"+scope+"/data/1/"+labelOf(r), &sealv1alpha1.DataKeyWrap{
				Purpose: "data", Generation: 1, Recipient: labelOf(r), Maker: labelOf(recipients[0]),
				EphemeralPublic: ephemeral, WrappedKey: bytes.Repeat([]byte{byte(i)}, 40),
			})
		}
		if i < 3 {
			add("seal/mark2/"+scope+"/data/1", &sealv1alpha1.GenerationMark{Compromised: true})
		}
		if _, err := items.Transact(context.Background(), connect.NewRequest(req)); err != nil {
			t.Fatal(err)
		}
	}
	var w bytes.Buffer
	if _, err := wrapsfile.Export(context.Background(), items, &w, wrapsfile.ExportOptions{Installation: "site-1", Keys: recipients}); err != nil {
		t.Fatal(err)
	}
	return &source{items: dump(t, items, "seal/"), file: w.Bytes(), keys: recipients}
}

// hooked is a client that counts the calls. It stops after the call number stop: that call is made and its answer lost, and no later call
// is made. before and after run around the Transact that writes items, with its number from 1.
type hooked struct {
	storev1alpha1connect.ItemServiceClient
	mu            sync.Mutex
	stop, calls   int
	writes        int
	lose          int // the number of the writing Transact whose answer is lost; the calls after it are made
	before, after func(write int)
}

var errStopped = connect.NewError(connect.CodeUnavailable, errors.New("stopped"))

func (h *hooked) gate() (run, answer bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	return h.stop == 0 || h.calls <= h.stop, h.stop == 0 || h.calls < h.stop
}

func (h *hooked) Get(ctx context.Context, req *connect.Request[storev1alpha1.ItemGetRequest]) (*connect.Response[storev1alpha1.ItemGetResponse], error) {
	run, answer := h.gate()
	if !run {
		return nil, errStopped
	}
	res, err := h.ItemServiceClient.Get(ctx, req)
	if !answer {
		return nil, errStopped
	}
	return res, err
}

func (h *hooked) Query(ctx context.Context, req *connect.Request[storev1alpha1.QueryRequest]) (*connect.Response[storev1alpha1.QueryResponse], error) {
	run, answer := h.gate()
	if !run {
		return nil, errStopped
	}
	res, err := h.ItemServiceClient.Query(ctx, req)
	if !answer {
		return nil, errStopped
	}
	return res, err
}

func (h *hooked) Transact(ctx context.Context, req *connect.Request[storev1alpha1.TransactRequest]) (*connect.Response[storev1alpha1.TransactResponse], error) {
	run, answer := h.gate()
	if !run {
		return nil, errStopped
	}
	n := 0
	if len(req.Msg.GetPuts()) > 0 && string(req.Msg.GetPuts()[0].GetKey()) != "seal/import" {
		h.mu.Lock()
		h.writes++
		n = h.writes
		h.mu.Unlock()
	}
	if n > 0 && h.before != nil {
		h.before(n)
	}
	res, err := h.ItemServiceClient.Transact(ctx, req)
	if n > 0 && h.after != nil {
		h.after(n)
	}
	if !answer || n > 0 && n == h.lose {
		return nil, errStopped
	}
	return res, err
}

func wantRefusal(t *testing.T, err error, reason wrapsfile.Reason) {
	t.Helper()
	var r *wrapsfile.Refusal
	if !errors.As(err, &r) || r.Reason != reason {
		t.Fatalf("got %v, want the refusal %q", err, reason)
	}
}

// refused says whether an error is one of the refusals.
func refused(err error, reasons ...wrapsfile.Reason) bool {
	var r *wrapsfile.Refusal
	return errors.As(err, &r) && slices.Contains(reasons, r.Reason)
}

func doImport(items storev1alpha1connect.ItemServiceClient, f *wrapsfile.File) (wrapsfile.Report, error) {
	return wrapsfile.Import(context.Background(), items, f, wrapsfile.ImportOptions{InstancesStopped: true})
}

func doAbort(items storev1alpha1connect.ItemServiceClient, f *wrapsfile.File) (wrapsfile.Report, error) {
	return wrapsfile.Abort(context.Background(), items, f, wrapsfile.AbortOptions{})
}

func state(t *testing.T, items storev1alpha1connect.ItemServiceClient) *wrapsfile.Marker {
	t.Helper()
	m, err := wrapsfile.State(context.Background(), items, wrapsfile.StateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// holds checks that the store is exactly what is wanted, with no marker.
func holds(t *testing.T, items storev1alpha1connect.ItemServiceClient, want map[string]string) {
	t.Helper()
	if got := dump(t, items, "seal/"); !maps.Equal(got, want) {
		t.Fatalf("the store holds %d items, want %d", len(got), len(want))
	}
}

// withoutMarker is what the store holds beside the marker and its fence item.
func withoutMarker(t *testing.T, items storev1alpha1connect.ItemServiceClient) map[string]string {
	t.Helper()
	got := dump(t, items, "seal/")
	maps.DeleteFunc(got, func(key, _ string) bool { return key == "seal/import" || strings.HasPrefix(key, "seal/import/") })
	return got
}

// removeItem deletes an item, as a person at the store would.
func removeItem(t *testing.T, items storev1alpha1connect.ItemServiceClient, key string) {
	t.Helper()
	if _, err := items.Transact(context.Background(), connect.NewRequest(&storev1alpha1.TransactRequest{
		Deletes: []*storev1alpha1.Delete{{Key: []byte(key)}},
	})); err != nil {
		t.Fatal(err)
	}
}

// keysOfTests are the recipients of the sources: the maker and a recovery key.
func keysOfTests(t *testing.T) []*ecdh.PublicKey {
	return []*ecdh.PublicKey{newPublic(t), newPublic(t)}
}

// importStops stops an import after each call in turn, and goes on with the same file: the store then holds what one run gives. With a
// store that was not empty, it is never changed beside the marker, which goes again.
func importStops(t *testing.T, target func(*testing.T) storev1alpha1connect.ItemServiceClient, s *source) {
	f := s.read(t)
	for stop := 1; ; stop++ {
		items := target(t)
		_, err := doImport(&hooked{ItemServiceClient: items, stop: stop}, f)
		if err == nil {
			holds(t, items, s.items)
			if stop < 5 {
				t.Fatalf("an import of %d calls", stop-1)
			}
			t.Logf("an import of %d calls", stop-1)
			return
		}
		m := state(t, items)
		report, err := doImport(items, f)
		switch {
		case err == nil:
			if report.Wraps+report.WrapsThere != f.Report.Wraps || report.Marks+report.MarksThere != f.Report.Marks {
				t.Fatalf("stop %d: report %+v of %+v", stop, report, f.Report)
			}
		case m == nil && refused(err, wrapsfile.ReasonNotEmpty):
			// The lost answer was that of the removal of the marker: the import was whole, as the store shows below.
		default:
			t.Fatalf("stop %d: going on: %v", stop, err)
		}
		holds(t, items, s.items)
	}
}

func fullStops(t *testing.T, target func(*testing.T) storev1alpha1connect.ItemServiceClient, s *source) {
	f := s.read(t)
	for stop := 1; ; stop++ {
		items := target(t)
		putItem(t, items, "seal/count2/-/data/1", []byte("a counter"))
		full := dump(t, items, "seal/")
		_, err := doImport(&hooked{ItemServiceClient: items, stop: stop}, f)
		if refused(err, wrapsfile.ReasonNotEmpty) {
			holds(t, items, full)
			return
		}
		if err == nil {
			t.Fatal("an import into a full store")
		}
		if !maps.Equal(withoutMarker(t, items), full) {
			t.Fatalf("stop %d: the full store changed", stop)
		}
		// An Abort of the marker takes the marker only, whatever the store holds.
		if m := state(t, items); m != nil {
			if m.Checked {
				t.Fatalf("stop %d: a full store is marked as checked", stop)
			}
			if stop%2 == 0 {
				if _, err := doAbort(items, f); err != nil {
					t.Fatal(err)
				}
				holds(t, items, full)
			}
		}
		_, err = doImport(items, f)
		wantRefusal(t, err, wrapsfile.ReasonNotEmpty)
		holds(t, items, full)
	}
}

// partial is a store of an import that stopped after its second transaction of lines.
func partial(t *testing.T, items storev1alpha1connect.ItemServiceClient, f *wrapsfile.File) {
	t.Helper()
	h := &hooked{ItemServiceClient: items}
	h.after = func(write int) {
		if write == 2 {
			h.mu.Lock()
			h.stop = h.calls
			h.mu.Unlock()
		}
	}
	if _, err := doImport(h, f); err == nil {
		t.Fatal("the import did not stop")
	}
	if state(t, items) == nil || len(withoutMarker(t, items)) == 0 {
		t.Fatal("no partial import")
	}
}

// abortStops stops an Abort after each call in turn; then another Abort empties the store, and an Import instead gives the whole file.
func abortStops(t *testing.T, target func(*testing.T) storev1alpha1connect.ItemServiceClient, s *source) {
	f := s.read(t)
	for stop := 1; ; stop++ {
		for _, then := range []string{"abort", "import"} {
			items := target(t)
			partial(t, items, f)
			_, err := doAbort(&hooked{ItemServiceClient: items, stop: stop}, f)
			if err == nil {
				holds(t, items, map[string]string{})
				if stop < 4 {
					t.Fatalf("an abort of %d calls", stop-1)
				}
				t.Logf("an abort of %d calls", stop-1)
				return
			}
			if then == "abort" {
				if _, err := doAbort(items, f); err != nil {
					t.Fatalf("stop %d: abort again: %v", stop, err)
				}
				holds(t, items, map[string]string{})
				continue
			}
			if _, err := doImport(items, f); err != nil {
				t.Fatalf("stop %d: import after abort: %v", stop, err)
			}
			holds(t, items, s.items)
		}
	}
}

func TestWrapsImportStopped(t *testing.T) {
	// 160 data keys of two wraps and three marks: four transactions of lines.
	s := newSource(t, 160, keysOfTests(t)...)
	t.Run("import", func(t *testing.T) { importStops(t, memoryItems, s) })
	t.Run("full store", func(t *testing.T) { fullStops(t, memoryItems, s) })
	t.Run("abort", func(t *testing.T) { abortStops(t, memoryItems, s) })
}

func TestWrapsImport(t *testing.T) {
	s := newSource(t, 60, keysOfTests(t)...)
	items := memoryItems(t)
	f := s.read(t)
	if m := state(t, items); m != nil {
		t.Fatalf("a marker on an empty store: %+v", m)
	}
	if _, err := wrapsfile.Import(context.Background(), items, f, wrapsfile.ImportOptions{}); err == nil {
		t.Fatal("an import without the statement")
	}
	holds(t, items, map[string]string{})
	report, err := doImport(items, f)
	if err != nil || report.Wraps != 120 || report.Marks != 3 || report.WrapsThere != 0 || report.Sum != f.Report.Sum {
		t.Fatal(report, err)
	}
	holds(t, items, s.items)
	// With no marker there is nothing to take back, and a second import finds the store full.
	if report, err := doAbort(items, f); err != nil || report.Wraps != 0 {
		t.Fatal(report, err)
	}
	_, err = doImport(items, f)
	wantRefusal(t, err, wrapsfile.ReasonNotEmpty)
	holds(t, items, s.items)

	// Under another prefix, beside what is under the first.
	if _, err := wrapsfile.Import(context.Background(), items, f, wrapsfile.ImportOptions{KeyPrefix: "other/", InstancesStopped: true}); err != nil {
		t.Fatal(err)
	}
	if got := dump(t, items, "other/"); len(got) != len(s.items) {
		t.Fatalf("%d items under the other prefix", len(got))
	}

	// What the expectation skips is not written: the recovery key alone, and one line erased.
	x := wrapsfile.Expect{Installation: "site-1", Recipients: s.keys[1:], FormerMakers: s.keys[:1], Erased: []wrapsfile.Line{{Scope: "s00001", Purpose: "data"}}}
	some, err := wrapsfile.Read(bytes.NewReader(s.file), x)
	if err != nil {
		t.Fatal(err)
	}
	items = memoryItems(t)
	report, err = doImport(items, some)
	if err != nil || report.Wraps != 59 || report.Marks != 2 || report.Skipped != (wrapsfile.Skipped{Erased: 3, Unlisted: 59}) {
		t.Fatal(report, err)
	}
	for key := range dump(t, items, "seal/") {
		if strings.Contains(key, "s00001") || strings.Contains(key, "wrap2/") && !strings.HasSuffix(key, labelOf(s.keys[1])) {
			t.Fatal("an item that was to be skipped")
		}
	}

	// Nothing to take.
	x.Erased = nil
	for i := range 60 {
		x.Erased = append(x.Erased, wrapsfile.Line{Scope: fmt.Sprintf("s%05d", i), Purpose: "data"})
	}
	none, err := wrapsfile.Read(bytes.NewReader(s.file), x)
	if err != nil {
		t.Fatal(err)
	}
	items = memoryItems(t)
	_, err = doImport(items, none)
	wantRefusal(t, err, wrapsfile.ReasonNothing)
	holds(t, items, map[string]string{})
}

// Abort takes every item of a line of the file, also of one that the expectation of this read would skip.
func TestWrapsAbortWithAnotherExpectation(t *testing.T) {
	s := newSource(t, 160, keysOfTests(t)...)
	items := memoryItems(t)
	partial(t, items, s.read(t))
	x := s.expect()
	x.Erased = []wrapsfile.Line{{Scope: "s00000", Purpose: "data"}}
	f, err := wrapsfile.Read(bytes.NewReader(s.file), x)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := doAbort(items, f); err != nil {
		t.Fatal(err)
	}
	holds(t, items, map[string]string{})
}

func TestWrapsImportOtherFileAndMarker(t *testing.T) {
	keys := keysOfTests(t)
	s, other := newSource(t, 160, keys...), newSource(t, 5, keys...)
	items := memoryItems(t)
	partial(t, items, s.read(t))
	m := state(t, items)
	if m == nil || !m.Checked || m.File != s.read(t).Report.Sum || m.Wraps != 320 || m.Marks != 3 {
		t.Fatalf("marker %+v", m)
	}
	// A half-imported store is no backup: no export of it, from a snapshot or from pages.
	for _, pages := range []bool{false, true} {
		var w bytes.Buffer
		_, err := wrapsfile.Export(context.Background(), items, &w, wrapsfile.ExportOptions{
			Installation: "site-1", Keys: keys, Require: keys[1:], NoChanges: true, Pages: pages,
		})
		wantRefusal(t, err, wrapsfile.ReasonImporting)
		if w.Len() != 0 {
			t.Fatal("something was handed out")
		}
	}
	before := dump(t, items, "seal/")
	_, err := doImport(items, other.read(t))
	wantRefusal(t, err, wrapsfile.ReasonOtherFile)
	_, err = doAbort(items, other.read(t))
	wantRefusal(t, err, wrapsfile.ReasonOtherFile)
	holds(t, items, before)

	// A marker of another form: nothing is done.
	putItem(t, items, "seal/import", []byte(`{"format":"atoom.seal.import.v9"}`))
	before = dump(t, items, "seal/")
	if m := state(t, items); m == nil || *m != (wrapsfile.Marker{}) {
		t.Fatalf("marker %+v", m)
	}
	_, err = doImport(items, s.read(t))
	wantRefusal(t, err, wrapsfile.ReasonImporting)
	_, err = doAbort(items, s.read(t))
	wantRefusal(t, err, wrapsfile.ReasonImporting)
	holds(t, items, before)
}

// onQuery runs on before each first page of a prefix, with how often that prefix was asked for.
type onQuery struct {
	storev1alpha1connect.ItemServiceClient
	asked map[string]int
	on    func(prefix string, time int)
}

func (q *onQuery) Query(ctx context.Context, req *connect.Request[storev1alpha1.QueryRequest]) (*connect.Response[storev1alpha1.QueryResponse], error) {
	if len(req.Msg.GetPageToken()) == 0 {
		prefix := string(req.Msg.GetPrefix())
		q.asked[prefix]++
		q.on(prefix, q.asked[prefix])
	}
	return q.ItemServiceClient.Query(ctx, req)
}

// An import that begins while a two-pass Export runs, and ends before its last look for the marker, hands out no part of itself: with an
// item in the first pass no import can begin, and with none there is no file.
func TestWrapsExportAcrossAnImport(t *testing.T) {
	s := newSource(t, 160, keysOfTests(t)...)
	// The import begins before the first page of the first pass, stops in its middle while the first pass and the first look run, and
	// ends before the second pass.
	for _, beginAfter := range []string{"seal/wrap2/", "seal/mark2/"} {
		items := memoryItems(t)
		half, release, ended := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		h := &hooked{ItemServiceClient: items, before: func(write int) {
			if write == 3 {
				close(half)
				<-release
			}
		}}
		began, done := false, false
		finish := func() {
			if began && !done {
				done = true
				close(release)
				if err := <-ended; err != nil {
					t.Error(err)
				}
			}
		}
		q := &onQuery{ItemServiceClient: items, asked: map[string]int{}, on: func(prefix string, time int) {
			switch {
			case prefix == beginAfter && time == 1:
				began = true
				f := s.read(t)
				go func() { _, err := doImport(h, f); ended <- err }()
				<-half
			case prefix == "seal/wrap2/" && time == 2:
				finish()
			}
		}}
		var w bytes.Buffer
		report, err := wrapsfile.Export(context.Background(), q, &w, wrapsfile.ExportOptions{
			Installation: "site-1", Keys: s.keys, Require: s.keys[1:], NoChanges: true, Pages: true,
		})
		finish()
		if err == nil && report.Wraps != 320 {
			t.Fatalf("a file of %d wraps of 320, without an error", report.Wraps)
		}
		if err != nil && (!refused(err, wrapsfile.ReasonImporting, wrapsfile.ReasonNothing) || w.Len() != 0) {
			t.Fatal(err)
		}
		t.Logf("an import from the first page of %s: %v, %d wraps", beginAfter, err, report.Wraps)
	}
}

// An import that is half-way at both passes of an Export and ends before its last look for the marker: the look between the passes sees it.
func TestWrapsExportBesideAnImportAtBothPasses(t *testing.T) {
	s := newSource(t, 160, keysOfTests(t)...)
	items := memoryItems(t)
	partial(t, items, s.read(t))
	q := &onQuery{ItemServiceClient: items, asked: map[string]int{}, on: func(prefix string, time int) {
		if prefix == "seal/wrap/" && time == 1 { // after the second pass, before the last look
			if _, err := doImport(items, s.read(t)); err != nil {
				t.Error(err)
			}
		}
	}}
	var w bytes.Buffer
	report, err := wrapsfile.Export(context.Background(), q, &w, wrapsfile.ExportOptions{
		Installation: "site-1", Keys: s.keys, Require: s.keys[1:], NoChanges: true, Pages: true,
	})
	if err == nil {
		t.Fatalf("a file of %d wraps of 320, without an error", report.Wraps)
	}
	wantRefusal(t, err, wrapsfile.ReasonImporting)
	if w.Len() != 0 {
		t.Fatalf("%d octets handed out", w.Len())
	}
}

// A marker whose fence item somebody removed by hand: nothing shows which call holds it, so Import and Abort change nothing.
func TestWrapsImportMarkerWithoutFence(t *testing.T) {
	s := newSource(t, 160, keysOfTests(t)...)
	items := memoryItems(t)
	partial(t, items, s.read(t))
	for k := range dump(t, items, "seal/import/") {
		removeItem(t, items, k)
	}
	before := dump(t, items, "seal/")
	_, err := doImport(items, s.read(t))
	wantRefusal(t, err, wrapsfile.ReasonFenced)
	_, err = doAbort(items, s.read(t))
	wantRefusal(t, err, wrapsfile.ReasonFenced)
	holds(t, items, before)
	if m := state(t, items); m == nil || !m.Checked {
		t.Fatalf("marker %+v", m)
	}
}

// An answer that is lost after the store took the write: the call ends, and the next one finds the lines there.
func TestWrapsImportLostAnswer(t *testing.T) {
	s := newSource(t, 160, keysOfTests(t)...)
	f := s.read(t)
	for lose := 1; lose <= 3; lose++ {
		items := memoryItems(t)
		_, err := doImport(&hooked{ItemServiceClient: items, lose: lose}, f)
		wantRefusal(t, err, wrapsfile.ReasonStore)
		there := len(withoutMarker(t, items))
		report, err := doImport(items, f)
		if err != nil || report.WrapsThere+report.MarksThere != uint64(there) || there == 0 {
			t.Fatalf("%d there, report %+v, %v", there, report, err)
		}
		holds(t, items, s.items)
	}
}

func TestWrapsImportForeign(t *testing.T) {
	s := newSource(t, 160, keysOfTests(t)...)
	f := s.read(t)
	// A key of one of the file's later lines, with another value.
	taken := slices.Sorted(maps.Keys(s.items))
	later := taken[len(taken)-1]
	for _, c := range []struct {
		name, key string
		reason    wrapsfile.Reason
		named     []wrapsfile.DataKey // of a foreign item
	}{
		{"an item of no line", "seal/wrap2/zzz/data/1/x", wrapsfile.ReasonForeign, []wrapsfile.DataKey{{Scope: "zzz", Purpose: "data", Generation: 1}}},
		{"a counter", "seal/count2/-/data/1", wrapsfile.ReasonForeign, nil},
		{"a wrap of the first form", "seal/wrap/-/data/1/x", wrapsfile.ReasonForeign, []wrapsfile.DataKey{{Purpose: "data", Generation: 1}}},
		{"another value of a line", later, wrapsfile.ReasonDiffers, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			items := memoryItems(t)
			h := &hooked{ItemServiceClient: items, before: func(write int) {
				if write == 2 {
					putItem(t, items, c.key, []byte("foreign"))
				}
			}}
			_, err := doImport(h, f)
			wantRefusal(t, err, c.reason)
			if state(t, items) == nil {
				t.Fatal("the marker is gone")
			}
			wantStray(t, err, c.reason, c.named)
			// Abort takes what is of the file and leaves the other item, with the marker. An item at a line's key with another value is
			// foreign to it, and its data key is the line's.
			_, err = doAbort(items, f)
			wantRefusal(t, err, wrapsfile.ReasonForeign)
			if c.reason == wrapsfile.ReasonForeign {
				wantStray(t, err, c.reason, c.named)
			}
			left := dump(t, items, "seal/")
			if len(left) != 3 || left[c.key] != "foreign" || left["seal/import"] == "" {
				t.Fatalf("%d items left", len(left))
			}
		})
	}

	// A line that is removed behind the import: the end check sees it.
	t.Run("a line removed", func(t *testing.T) {
		items := memoryItems(t)
		h := &hooked{ItemServiceClient: items, after: func(write int) {
			if write == 4 {
				if _, err := items.Transact(context.Background(), connect.NewRequest(&storev1alpha1.TransactRequest{
					Deletes: []*storev1alpha1.Delete{{Key: []byte(later)}},
				})); err != nil {
					t.Error(err)
				}
			}
		}}
		_, err := doImport(h, f)
		var r *wrapsfile.Refusal
		if !errors.As(err, &r) || r.Reason != wrapsfile.ReasonForeign || r.Count != 1 || len(r.Keys) != 1 || !strings.Contains(later, r.Keys[0].Scope) {
			t.Fatal(err)
		}
		if _, err := doImport(items, f); err != nil {
			t.Fatal(err)
		}
		holds(t, items, s.items)
	})
}

// wantStray holds a foreign refusal to name the one item in its members and not in its text.
func wantStray(t *testing.T, err error, reason wrapsfile.Reason, keys []wrapsfile.DataKey) {
	t.Helper()
	var r *wrapsfile.Refusal
	if !errors.As(err, &r) || r.Reason != reason {
		t.Fatal(err)
	}
	if reason == wrapsfile.ReasonForeign && (r.Count != 1 || !slices.Equal(r.Keys, keys) || strings.Contains(r.Error(), "zzz")) {
		t.Fatalf("%d items, keys %v: %v", r.Count, r.Keys, r)
	}
}

// A store call that fails keeps its cause, outside the text.
func TestWrapsImportStoreCause(t *testing.T) {
	s := newSource(t, 5, keysOfTests(t)...)
	f := s.read(t)
	_, err := doImport(&hooked{ItemServiceClient: memoryItems(t), lose: 1}, f)
	wantRefusal(t, err, wrapsfile.ReasonStore)
	if !errors.Is(err, errStopped) || strings.Contains(err.Error(), "stopped") {
		t.Fatal(err)
	}
}

// A later call takes over: the earlier one is fenced.
func TestWrapsImportFenced(t *testing.T) {
	s := newSource(t, 160, keysOfTests(t)...)
	for _, c := range []struct {
		name string
		call func(storev1alpha1connect.ItemServiceClient, *wrapsfile.File) (wrapsfile.Report, error)
		want map[string]string
	}{
		{"an import", doImport, s.items},
		{"an abort", doAbort, map[string]string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			items := memoryItems(t)
			second := s.read(t)
			h := &hooked{ItemServiceClient: items, before: func(write int) {
				if write == 2 {
					if _, err := c.call(items, second); err != nil {
						t.Error(err)
					}
				}
			}}
			_, err := doImport(h, s.read(t))
			wantRefusal(t, err, wrapsfile.ReasonFenced)
			holds(t, items, c.want)
		})
	}
}

// Two imports at once, with one file and with two.
func TestWrapsImportTwoAtOnce(t *testing.T) {
	keys := keysOfTests(t)
	s, other := newSource(t, 120, keys...), newSource(t, 70, keys...)
	for _, second := range []*source{s, other} {
		for range 20 {
			items := memoryItems(t)
			sources := []*source{s, second}
			files := []*wrapsfile.File{s.read(t), second.read(t)}
			errs := make([]error, 2)
			var wg sync.WaitGroup
			for i := range 2 {
				wg.Go(func() { _, errs[i] = doImport(items, files[i]) })
			}
			wg.Wait()
			won := 0
			for i, err := range errs {
				if err == nil {
					won++
					holds(t, items, sources[i].items)
				} else if !refused(err, wrapsfile.ReasonFenced, wrapsfile.ReasonNotEmpty, wrapsfile.ReasonOtherFile) {
					t.Fatal(err)
				}
			}
			if won != 1 && (second != s || won != 2) {
				t.Fatalf("%d imports went through: %v", won, errs)
			}
		}
	}
}

// changing is a file that another one replaces while it is used.
type changing struct {
	*bytes.Reader
}

func TestWrapsImportChangedFile(t *testing.T) {
	// More than two chunks of the reader, so that a change late in the file is found after lines of it were written.
	s := newSource(t, 1100, keysOfTests(t)...)
	if len(s.file) < 3*256<<10 {
		t.Fatalf("a file of %d octets", len(s.file))
	}
	flip := func(at int) []byte {
		b := bytes.Clone(s.file)
		b[at] ^= 1
		return b
	}
	for _, c := range []struct {
		name    string
		file    []byte
		written bool // lines were written before the change was found
	}{
		{"an early octet", flip(1000), false},
		{"a late octet", flip(len(s.file) - 1000), true},
		{"cut", s.file[:len(s.file)-1], true},
		{"cut at a chunk", s.file[:512<<10], true},
		{"longer", append(bytes.Clone(s.file), '\n'), true},
		{"empty", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			items := memoryItems(t)
			r := &changing{bytes.NewReader(s.file)}
			f, err := wrapsfile.Read(r, s.expect())
			if err != nil {
				t.Fatal(err)
			}
			r.Reader = bytes.NewReader(c.file)
			_, err = doImport(items, f)
			wantRefusal(t, err, wrapsfile.ReasonSum)
			if state(t, items) == nil {
				t.Fatal("the marker is gone")
			}
			there := withoutMarker(t, items)
			if (len(there) > 0) != c.written {
				t.Fatalf("%d lines written", len(there))
			}
			// Each line that was written is one of the file that was checked.
			for key, value := range there {
				if s.items[key] != value {
					t.Fatal("a line that Read did not check")
				}
			}
			if _, err := doAbort(items, s.read(t)); err != nil {
				t.Fatal(err)
			}
			holds(t, items, map[string]string{})
		})
	}
	// The same when the file changes between the last write and the comparison.
	t.Run("before the comparison", func(t *testing.T) {
		items := memoryItems(t)
		r := &changing{bytes.NewReader(s.file)}
		f, err := wrapsfile.Read(r, s.expect())
		if err != nil {
			t.Fatal(err)
		}
		// 2200 wraps and 3 marks are 23 transactions.
		h := &hooked{ItemServiceClient: items, after: func(write int) {
			if write == 23 {
				r.Reader = bytes.NewReader(flip(1000))
			}
		}}
		_, err = doImport(h, f)
		wantRefusal(t, err, wrapsfile.ReasonSum)
		if state(t, items) == nil {
			t.Fatal("the marker is gone")
		}
	})
}

var _ io.ReadSeeker = (*changing)(nil)

// manyKeys are n recipients.
func manyKeys(t *testing.T, n int) []*ecdh.PublicKey {
	keys := make([]*ecdh.PublicKey, n)
	for i := range keys {
		keys[i] = newPublic(t)
	}
	return keys
}

// A data key's wraps go into one transaction: 99 are taken, and a data key with more is refused before anything is written.
func TestWrapsImportManyRecipients(t *testing.T) {
	s := newSource(t, 4, manyKeys(t, 99)...)
	items := memoryItems(t)
	report, err := doImport(items, s.read(t))
	if err != nil || report.Wraps != 4*99 {
		t.Fatal(report, err)
	}
	holds(t, items, s.items)

	keys := manyKeys(t, 100)
	source := memoryItems(t)
	ephemeral := newPublic(t).Bytes()
	for _, r := range keys {
		b, err := proto.Marshal(&sealv1alpha1.DataKeyWrap{
			Purpose: "data", Generation: 1, Recipient: labelOf(r), Maker: labelOf(keys[0]), EphemeralPublic: ephemeral, WrappedKey: make([]byte, 40),
		})
		if err != nil {
			t.Fatal(err)
		}
		putItem(t, source, "seal/wrap2/-/data/1/"+labelOf(r), b)
	}
	var w bytes.Buffer
	_, err = wrapsfile.Export(context.Background(), source, &w, wrapsfile.ExportOptions{Installation: "site-1", Keys: keys})
	wantRefusal(t, err, wrapsfile.ReasonLimit)
	if w.Len() != 0 {
		t.Fatal("a file that no import takes")
	}
}

// No error text holds a key, which would name a scope.
func TestWrapsImportErrorTexts(t *testing.T) {
	s := newSource(t, 5, keysOfTests(t)...)
	items := memoryItems(t)
	h := &hooked{ItemServiceClient: items, before: func(int) { putItem(t, items, slices.Sorted(maps.Keys(s.items))[0], []byte("foreign")) }}
	_, err := doImport(h, s.read(t))
	var r *wrapsfile.Refusal
	if !errors.As(err, &r) || r.Reason != wrapsfile.ReasonDiffers || r.Line == 0 || strings.Contains(err.Error(), "s0000") {
		t.Fatal(err)
	}
	if _, ok := refusal.Reason(err); ok {
		t.Fatal("the store's error")
	}
}
