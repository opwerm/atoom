package copies_test

import (
	"context"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/blob/copies"
	blobv1alpha1 "atoom.id/blob/gen/atoom/blob/v1alpha1"
	"atoom.id/blob/gen/atoom/blob/v1alpha1/blobv1alpha1connect"
	"atoom.id/common/refusal"
)

// server is a file port in memory: a driver as the port says, or a receiver (adds only, and it compares). The receiver itself is
// tried in its own module, which this one may not require.
type server struct {
	blobv1alpha1connect.UnimplementedBlobServiceHandler
	mu       sync.Mutex
	files    map[string]string
	receiver bool
	page     int
	wrongTag bool
}

func (s *server) client(t testing.TB) blobv1alpha1connect.BlobServiceClient {
	t.Helper()
	_, h := blobv1alpha1connect.NewBlobServiceHandler(s)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return blobv1alpha1connect.NewBlobServiceClient(http.DefaultClient, srv.URL)
}

func (s *server) Create(_ context.Context, req *connect.Request[blobv1alpha1.CreateRequest]) (*connect.Response[blobv1alpha1.CreateResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, data := req.Msg.GetPath(), req.Msg.GetData()
	if have, ok := s.files[path]; ok {
		if s.receiver && have != string(data) {
			return nil, refusal.New(connect.CodeFailedPrecondition, "differs", "path")
		}
		return nil, refusal.New(connect.CodeAlreadyExists, "taken", "path")
	}
	s.files[path] = string(data)
	if s.wrongTag {
		data = []byte("x")
	}
	sum := sha512.Sum384(data)
	return connect.NewResponse(&blobv1alpha1.CreateResponse{Etag: hex.EncodeToString(sum[:])}), nil
}

func (s *server) Get(_ context.Context, req *connect.Request[blobv1alpha1.BlobGetRequest]) (*connect.Response[blobv1alpha1.BlobGetResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.receiver {
		return nil, refusal.New(connect.CodePermissionDenied, "rule", "")
	}
	data, ok := s.files[req.Msg.GetPath()]
	if !ok {
		return nil, refusal.New(connect.CodeNotFound, "absent", "path")
	}
	return connect.NewResponse(&blobv1alpha1.BlobGetResponse{Data: []byte(data)}), nil
}

func (s *server) List(_ context.Context, req *connect.Request[blobv1alpha1.BlobListRequest]) (*connect.Response[blobv1alpha1.BlobListResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.receiver {
		return nil, refusal.New(connect.CodePermissionDenied, "rule", "")
	}
	names := slices.Sorted(maps.Keys(s.files))
	i, found := slices.BinarySearch(names, req.Msg.GetPageToken())
	if found {
		i++
	}
	names = names[i:]
	res := &blobv1alpha1.BlobListResponse{}
	if s.page > 0 && len(names) > s.page {
		names = names[:s.page]
		res.NextPageToken = names[len(names)-1]
	}
	res.Paths = names
	return connect.NewResponse(res), nil
}

func TestADriverOfThePort(t *testing.T) {
	s := &server{files: map[string]string{}, page: 2}
	out := copies.Port(s.client(t))
	b := newBench(t, "a", "1", "b", "2", "c", "", "d", "4", "e", "5")
	l := line("log", "a", "1", "b", "2", "c", "", "d", "4", "e", "5")
	open := func(state copies.State, alerts *[]copies.Alert) *copies.Copier {
		t.Helper()
		c, err := copies.New(copies.Options{
			Source: b.src, State: state, Alert: func(a copies.Alert) { *alerts = append(*alerts, a) },
			Targets: []copies.Target{{Name: "out", Word: copies.Outside, Store: out, ReadBack: 1}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	var alerts []copies.Alert
	c := open(copies.NewMemoryState(), &alerts)
	if err := errors.Join(c.Copy(ctx, []copies.Line{l}), c.ReadBack(ctx, "out", []copies.Line{l})); err != nil {
		t.Fatal(err)
	}
	// Lost state, three pages of listing, and one name whose bytes are others.
	s.files["d"] = "other"
	c = open(copies.NewMemoryState(), &alerts)
	if err := c.Copy(ctx, []copies.Line{l}); err != nil {
		t.Fatal(err)
	}
	wantAlerts(t, alerts, alert(copies.Differs, "out", "log", "d"))
	r, err := c.Report(ctx, []copies.Line{l})
	if err != nil || !r.Has("log", "c", copies.Outside) || r.Has("log", "d", copies.Outside) {
		t.Fatalf("%v %+v", err, r.Files)
	}
}

// A receiver takes and compares. A sender that lost its state sends its files again, and is told which are there.
func TestAReceiver(t *testing.T) {
	s := &server{files: map[string]string{}, receiver: true}
	src := newFake("a", "1", "b", "2")
	l := line("log", "a", "1", "b", "2")
	var alerts []copies.Alert
	store := copies.Receiver(s.client(t))
	open := func() *copies.Copier {
		t.Helper()
		c, err := copies.New(copies.Options{
			Source: src, State: copies.NewMemoryState(), Alert: func(a copies.Alert) { alerts = append(alerts, a) },
			Targets: []copies.Target{{Name: "house", Word: copies.Home, Store: store, ReadBack: 1}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	lines := []copies.Line{l}
	for range 2 {
		c := open()
		// A receiver is not read back: the library beside it does that.
		if err := errors.Join(c.Copy(ctx, lines), c.ReadBack(ctx, "house", lines)); err != nil {
			t.Fatal(err)
		}
		r, err := c.Report(ctx, lines)
		if err != nil || !r.Has("log", "b", copies.Home) || !r.Files[0].Found.IsZero() {
			t.Fatalf("%v %+v", err, r.Files)
		}
		// Looking again sends the file again.
		delete(s.files, "b")
		if err := c.LookAgain(ctx, "house", l, "b"); err != nil || s.files["b"] != "2" {
			t.Fatalf("%v %v", err, s.files)
		}
	}
	wantAlerts(t, alerts)
	s.files["b"] = "other"
	if err := open().Copy(ctx, lines); err != nil {
		t.Fatal(err)
	}
	wantAlerts(t, alerts, alert(copies.Differs, "house", "log", "b"))

	s.wrongTag = true
	delete(s.files, "a")
	if err := open().Copy(ctx, lines); err == nil || !strings.Contains(err.Error(), "tag") {
		t.Fatalf("the tag of other bytes: %v", err)
	}
}
