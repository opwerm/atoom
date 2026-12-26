package openai

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"atoom.id/model"
)

// piecesOf are the pieces of a client of the server f, whose answers of status 200 are read by read.
func piecesOf(t *testing.T, f http.HandlerFunc, read func([]int)) *pieces[int] {
	t.Helper()
	s := httptest.NewServer(f)
	t.Cleanup(s.Close)
	e, err := NewEmbedder(Options{
		Address: s.URL, Model: "m", EngineVersion: "1", Service: "test", Reach: model.ReachNetwork,
		AllowPlainHTTP: true, Logger: slog.New(slog.DiscardHandler),
	}, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	return &pieces[int]{
		c:       e.c,
		request: func(at []int) any { return at },
		limit:   func([]int, int) int64 { return pieceRoom },
		read:    func(_ []byte, at []int) ([]int, string) { read(at); return at, "" },
		refused: func(string) int { return -1 },
	}
}

// The caller cancels once the first piece is answered and read: no further piece leaves.
func TestCancelBetweenPieces(t *testing.T) {
	var n atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	k := piecesOf(t, func(w http.ResponseWriter, _ *http.Request) {
		n.Add(1)
		_, _ = io.WriteString(w, `{}`)
	}, func([]int) { cancel() })
	// Sent once, so killed, not engine: the server was not found to be away.
	if why := k.run(ctx, make([]int, 3), []int{0, 1, 2}, 1); why != model.ReasonKilled || n.Load() != 1 || k.spent.requests != 1 {
		t.Errorf("%q, %d requests", why, n.Load())
	}
}

func TestTheLargestRetryAfterIsKept(t *testing.T) {
	var n atomic.Int32
	k := piecesOf(t, func(w http.ResponseWriter, _ *http.Request) {
		after := "9"
		if n.Add(1) > 1 {
			after = "3"
		}
		w.Header().Set("Retry-After", after)
		w.WriteHeader(http.StatusTooManyRequests)
	}, func([]int) {})
	for range 2 {
		k.send(t.Context(), []int{0})
	}
	if k.retryAfter != 9*time.Second {
		t.Errorf("%v", k.retryAfter)
	}
}

// An array of a server's answer is not decoded past what was asked for, however many elements it has.
func TestLongArraysAreNotDecoded(t *testing.T) {
	many := "[" + strings.Repeat(`1,`, 100_000) + "1]"
	objects := "[" + strings.Repeat(`{},`, 100_000) + "{}]"
	e := &Embedder{c: &Client{o: Options{Logger: slog.New(slog.DiscardHandler)}}, dimensions: 4}
	for name, read := range map[string]func(){
		"a vector": func() {
			if _, n, reason := unit([]byte(many), 4); n != 5 || reason != model.ReasonDenied {
				t.Errorf("%d values, %q", n, reason)
			}
		},
		"data":    func() { e.read(t.Context(), []byte(`{"data":`+objects+`}`), 4) },
		"results": func() { readScores([]byte(`{"results":`+objects+`}`), 4) },
	} {
		if a := testing.AllocsPerRun(1, read); a > 1000 {
			t.Errorf("%s: %v allocations", name, a)
		}
	}
}
