package largefile

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
	"atoom.id/largefile/gen/atoom/largefile/v1alpha1/largefilev1alpha1connect"
)

// chunks gives a stream of the chunks, and then end.
func chunks(end error, c ...string) func() ([]byte, error) {
	return func() ([]byte, error) {
		if len(c) == 0 {
			return nil, end
		}
		next := c[0]
		c = c[1:]
		return []byte(next), nil
	}
}

func fileOf(data string) File {
	return File{Path: "a", Size: int64(len(data)), SHA256: sha256.Sum256([]byte(data))}
}

// The last byte is handed out only when the stream ended with the size and the hash that were said.
func TestTheBodyHandsOutTheEndOnlyOfTheFileThatWasSaid(t *testing.T) {
	broke := errors.New("broke")
	for name, c := range map[string]struct {
		end    error
		said   string
		sent   []string
		reason string
	}{
		"whole":                   {io.EOF, "abcdef", []string{"ab", "", "cdef"}, ""},
		"empty":                   {io.EOF, "", nil, ""},
		"short":                   {io.EOF, "abcdef", []string{"abc"}, "digest"},
		"long in a chunk":         {io.EOF, "abcdef", []string{"abc", "defg"}, "digest"},
		"long by a chunk":         {io.EOF, "abcdef", []string{"abcdef", "g"}, "digest"},
		"other bytes":             {io.EOF, "abcdef", []string{"abc", "deX"}, "digest"},
		"broken before the end":   {broke, "abcdef", []string{"abc"}, "broke"},
		"broken after all of it":  {broke, "abcdef", []string{"abcdef"}, "broke"},
		"empty with a byte":       {io.EOF, "", []string{"x"}, "digest"},
		"empty, a broken end":     {broke, "", nil, "broke"},
		"an empty chunk at last":  {io.EOF, "abc", []string{"abc", ""}, ""},
		"other bytes of one file": {io.EOF, "a", []string{"b"}, "digest"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBody(fileOf(c.said), chunks(c.end, c.sent...))
			var got bytes.Buffer
			_, err := io.CopyBuffer(&got, struct{ io.Reader }{b}, make([]byte, 2))
			read, why := b.close()
			switch {
			case c.reason == "" && (err != nil || got.String() != c.said || !read || why != nil):
				t.Fatal(got.String(), err, read, why)
			case c.reason != "":
				reason, _ := refusal.Reason(err)
				if reason != c.reason && !errors.Is(err, broke) {
					t.Fatal(err)
				}
				if read || !errors.Is(why, err) || (len(c.said) > 0 && got.Len() >= len(c.said)) {
					t.Fatalf("handed out %q of a file that was refused (%v %v)", got.String(), read, why)
				}
			}
			if _, err := b.Read(make([]byte, 1)); !errors.Is(err, errBodyClosed) {
				t.Fatal("a closed body was read:", err)
			}
		})
	}
}

// every is a store that can do everything, so that what a handler answers is the handler's choice alone.
type every struct {
	Backend
	err     error
	deleted []string
}

func (e *every) Delete(_ context.Context, path string) error {
	e.deleted = append(e.deleted, path)
	return e.err
}

// TestOnlyTheDeleteHandlerDeletes: the first handler never answers Delete, whatever its Backend can do, and a host that mounts
// only it has no delete.
func TestOnlyTheDeleteHandlerDeletes(t *testing.T) {
	store := &every{}
	del := func(path string, h http.Handler, name string) error {
		mux := http.NewServeMux()
		mux.Handle(path, h)
		server := httptest.NewServer(mux)
		defer server.Close()
		c := largefilev1alpha1connect.NewLargeFileDeleteServiceClient(server.Client(), server.URL)
		_, err := c.Delete(context.Background(), connect.NewRequest(&largefilev1alpha1.DeleteRequest{Path: name}))
		return err
	}
	first, h := NewHandler(store, Options{})
	if err := del(first, h, "a"); connect.CodeOf(err) != connect.CodeUnimplemented || len(store.deleted) != 0 {
		t.Fatalf("the first handler: %v, deleted %v", err, store.deleted)
	}
	// Also when the request is handed to the first handler itself, on the path of the delete service.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, largefilev1alpha1connect.LargeFileDeleteServiceDeleteProcedure, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || len(store.deleted) != 0 {
		t.Fatalf("the first handler, asked directly: %d, deleted %v", rec.Code, store.deleted)
	}

	var logs bytes.Buffer
	path, h := NewDeleteHandler(store, Options{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	for _, c := range []struct {
		err    error
		code   connect.Code
		reason string
	}{
		{nil, 0, ""},
		{ErrAbsent, 0, ""},
		{fmt.Errorf("wrapped secret: %w", ErrLocked), connect.CodeFailedPrecondition, "locked"},
		{ErrDenied, connect.CodePermissionDenied, "rule"},
		{ErrPath, connect.CodeInvalidArgument, "path"},
		{errors.New("secret text of the backend"), connect.CodeUnavailable, "engine"},
	} {
		store.err = c.err
		err := del(path, h, "a")
		reason, _ := refusal.Reason(err)
		switch {
		case c.reason == "" && err != nil, c.reason != "" && (connect.CodeOf(err) != c.code || reason != c.reason):
			t.Errorf("%v: %v", c.err, err)
		case err != nil && strings.Contains(err.Error(), "secret"):
			t.Errorf("%v: the answer says it: %v", c.err, err)
		}
	}
	if strings.Contains(logs.String(), "secret") {
		t.Errorf("the log: %s", logs.String())
	}
	store.deleted, store.err = nil, nil
	for _, p := range []string{"", "a/", "../a", ".a", "a/.tmp-1"} {
		if err := del(path, h, p); !Refused(err, "path") {
			t.Errorf("%q: %v", p, err)
		}
	}
	if len(store.deleted) != 0 {
		t.Errorf("the store was asked for %q", store.deleted)
	}
}

func TestPaths(t *testing.T) {
	for _, p := range []string{"a", "a/b/c", "0af3", strings.Repeat("x", SegmentMax)} {
		if !ValidPath(p) {
			t.Errorf("%q is refused", p)
		}
	}
	for _, p := range []string{"", "/a", "a/", "a//b", ".", "..", "../a", "a/..", "a/.b", "a\x00", "a\xff", strings.Repeat("x", SegmentMax+1),
		strings.Repeat("a/", DepthMax) + "a", strings.Repeat("abc/", 300)} {
		if ValidPath(p) {
			t.Errorf("%q is taken", p)
		}
	}
	for _, p := range []string{"", "a", "a/", "a/b"} {
		if !ValidPrefix(p) {
			t.Errorf("the prefix %q is refused", p)
		}
	}
}

func TestPieces(t *testing.T) {
	for size, want := range map[int64]int64{
		0: PieceBytes, 1 << 30: PieceBytes, PieceBytes * MaxPieces: PieceBytes, PieceBytes*MaxPieces + 1: PieceBytes + 1<<20,
		200 << 30: 21 << 20,
	} {
		if got := PieceSize(size); got != want || (size+got-1)/got > MaxPieces {
			t.Errorf("%d: pieces of %d, want %d", size, got, want)
		}
	}
	data := []byte("abcdefgh")
	h := NewHasher(3)
	_, _ = h.Write(data[:1])
	_, _ = h.Write(data[1:7])
	first := h.Sum()
	_, _ = h.Write(data[7:])
	s := h.Sum()
	if first.Size != 7 || len(first.Pieces) != 3 || s.Size != 8 || s.SHA256 != sha256.Sum256(data) || s.PieceBytes != 3 {
		t.Fatalf("%+v %+v", first, s)
	}
	for i, p := range []string{"abc", "def", "gh"} {
		if s.Pieces[i] != sha256.Sum256([]byte(p)) {
			t.Errorf("piece %d", i)
		}
	}
	if s := NewHasher(0).Sum(); s.Size != 0 || len(s.Pieces) != 0 || s.PieceBytes != PieceBytes {
		t.Fatalf("%+v", s)
	}
}
