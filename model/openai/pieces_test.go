package openai_test

// What a failure inside a call of texts does to the whole call, and what is sent after it.

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"atoom.id/model/modeltest"
	"atoom.id/model/openai"
)

// spoil answers with f each request whose body holds match, and passes every other on.
func spoil(match string, f http.HandlerFunc) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if bytes.Contains(body, []byte(match)) {
				f(w, r)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			next.ServeHTTP(w, r)
		})
	}
}

func status(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

// The requests that are known to be good, by their end.
const (
	embedProbe  = `"input":["a"]`
	rerankProbe = `"documents":["a"]`
)

// An answer that is not 200 and longer than what is read of it leaves no connection open.
func TestALongErrorBodyLeavesNoConnection(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusInternalServerError} {
		var arrived, closed atomic.Int32
		url, _ := server(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			arrived.Add(1)
			w.WriteHeader(code)
			_, _ = io.WriteString(w, strings.Repeat("x", 80<<10))
			_ = http.NewResponseController(w).Flush()
			select {
			case <-r.Context().Done():
				closed.Add(1)
			case <-time.After(10 * time.Second):
			}
		})
		// A context that outlives the call: one that ends with it would close the connections itself.
		if _, err := embedder(t, options(url), 0).Embed(t.Context(), []string{"one", "two"}); reasonOf(err) != "killed" {
			t.Errorf("%d: %v", code, err)
		}
		for end := time.Now().Add(3 * time.Second); closed.Load() < arrived.Load() && time.Now().Before(end); {
			time.Sleep(10 * time.Millisecond)
		}
		if a, c := arrived.Load(), closed.Load(); a == 0 || a != c {
			t.Errorf("%d: %d of %d connections are closed", code, c, a)
		}
	}
}

// A server that dies half way gives no partial result: the request that is known to be good fails too, and nothing follows.
func TestAServerThatDiesHalfWay(t *testing.T) {
	for name, fail := range map[string]http.HandlerFunc{
		"500":    status(http.StatusInternalServerError),
		"closes": func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
	} {
		var n atomic.Int32
		wrap := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if n.Add(1) > 1 {
					_, _ = io.Copy(io.Discard, r.Body)
					fail(w, r)
					return
				}
				next.ServeHTTP(w, r)
			})
		}
		// The piece that is answered, the piece that fails, its first text and the request that is known to be good.
		_, url := stand(t, wrap)
		got, err := embed(t, embedder(t, options(url), 2), "a1", "b", "c", "d", "e", "f")
		if reasonOf(err) != "killed" || got.Items != nil || got.Requests != 4 || n.Load() != 4 {
			t.Errorf("%s, embed: %v, %d requests", name, err, got.Requests)
		}
		n.Store(0)
		ranking, err := rerank(t, url, 2, "q", "a1", "b", "c", "d", "e", "f")
		if reasonOf(err) != "killed" || ranking.Scores != nil || ranking.Requests != 4 || n.Load() != 4 {
			t.Errorf("%s, rerank: %v, %d requests", name, err, ranking.Requests)
		}
	}
}

// The call that the failed good request ends has its reason, where that says more than killed.
func TestTheReasonOfAGoodRequestThatFails(t *testing.T) {
	const message = "input (9 tokens) is too large to process. increase the physical batch size (current batch size: 8)"
	tooLarge := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"`+message+`"}}`)
	}
	for _, tc := range []struct {
		fail http.HandlerFunc
		want string
	}{
		{status(http.StatusInternalServerError), "killed"},
		{status(http.StatusServiceUnavailable), "killed"},
		{status(http.StatusTooManyRequests), "quota"},
		{status(http.StatusUnauthorized), "denied"},
		{tooLarge, "bound"},
	} {
		broken := modeltest.Mark(modeltest.Broken, "")
		_, url := stand(t, spoil(rerankProbe, tc.fail))
		got, err := rerank(t, url, 1, "q", broken, "second")
		if reasonOf(err) != tc.want || got.Scores != nil || got.Requests != 3 {
			t.Errorf("rerank: %v, %d requests, want %s", err, got.Requests, tc.want)
		}
		_, url = stand(t, spoil(embedProbe, tc.fail))
		vectors, err := embed(t, embedder(t, options(url), 1), broken, "second")
		if reasonOf(err) != tc.want || vectors.Items != nil || vectors.Requests != 3 {
			t.Errorf("embed: %v, %d requests, want %s", err, vectors.Requests, tc.want)
		}
	}
}

// Each text that is killed costs one good request, counted in the call.
func TestAGoodRequestForEachKilledText(t *testing.T) {
	s, url := stand(t, nil)
	broken := modeltest.Mark(modeltest.Broken, "")
	got, err := embed(t, embedder(t, options(url), 0), broken, "b", broken)
	if err != nil {
		t.Fatal(err)
	}
	var probes int
	for _, seen := range s.Since(0) {
		if bytes.Contains(seen.Body, []byte(embedProbe)) {
			probes++
		}
	}
	if probes != 2 || got.Requests != 6 || s.Count() != 6 {
		t.Errorf("%d good requests of %d", probes, got.Requests)
	}
}

// A failure that was recovered from says nothing about a server that is away later.
func TestAFailureThatWasRecoveredFrom(t *testing.T) {
	var n atomic.Int32
	_, url := stand(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch i := n.Add(1); {
			case i == 1:
				w.WriteHeader(http.StatusInternalServerError)
			case i > 5:
				w.WriteHeader(http.StatusServiceUnavailable)
			default:
				next.ServeHTTP(w, r)
			}
		})
	})
	got, err := embed(t, embedder(t, options(url), 2), "a1", "b", "c", "d", "e", "f", "g", "h")
	if reasonOf(err) != "engine" || got.Requests != 6 {
		t.Errorf("%v, %d requests", err, got.Requests)
	}
}

func TestTheQuestionIsAskedAboutEarly(t *testing.T) {
	s, url := stand(t, nil)
	s.BatchBytes = 40

	// A question that is too long by itself: the piece, its first candidate, the question with a letter.
	candidates := slices.Repeat([]string{"x"}, 50)
	got, err := rerank(t, url, 0, strings.Repeat("why ", 20), candidates...)
	if reasonOf(err) != "bound" || got.Requests != 3 {
		t.Errorf("a long question: %v, %d requests", err, got.Requests)
	}

	broken := modeltest.Mark(modeltest.Broken, "")
	s2, url2 := stand(t, nil)
	s2.BatchBytes = 90 // a mark is under 60 bytes
	long := strings.Repeat("long ", 30)
	for name, tc := range map[string]struct {
		candidates []string
		want       []string
		requests   int
	}{
		// Asked once, after the first.
		"all too long": {[]string{long, long, long}, []string{"bound", "bound", "bound"}, 4},
		// And again before the killed one is blamed.
		"too long, then killed": {[]string{long, broken, long}, []string{"bound", "killed", "bound"}, 6},
		// The good request of the killed one has answered for the question.
		"killed, then too long": {[]string{broken, long}, []string{"killed", "bound"}, 4},
		// A score has answered for it.
		"good, then too long": {[]string{"short", long}, []string{"", "bound"}, 2},
	} {
		got, err := rerank(t, url2, 1, "q", tc.candidates...)
		if err != nil || got.Requests != tc.requests {
			t.Errorf("%s: %v, %d requests", name, err, got.Requests)
			continue
		}
		if r := ranked(t, got, "q", tc.candidates); !slices.Equal(r, tc.want) {
			t.Errorf("%s: %q", name, r)
		}
	}
}

// An entry with no value at all is an answer that cannot be read; a value that is there and is none is the text's.
func TestAnEntryWithNoValue(t *testing.T) {
	for b, want := range map[modeltest.Behaviour]string{
		modeltest.NoValue: "killed", modeltest.NullVector: "unfit", modeltest.EmptyVector: "unfit",
	} {
		_, url := stand(t, nil)
		texts := []string{"first", "second " + modeltest.Mark(b, ""), "third"}
		got, err := embed(t, embedder(t, options(url), 0), texts...)
		if err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if r := refusals(t, got, texts); !slices.Equal(r, []string{"", want, ""}) {
			t.Errorf("%s: %q, want %s", b, r, want)
		}
	}
	for body, want := range map[string]string{
		`{"results":[{"index":0}]}`:                        "killed",
		`{"results":[{"index":0,"relevance_score":null}]}`: "unfit",
		`{"results":[{"index":0,"relevance_score":[]}]}`:   "unfit",
	} {
		_, url := stand(t, spoil("spoiled", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }))
		got, err := rerank(t, url, 0, "q", "spoiled")
		if err != nil || got.Scores[0].Refused != want {
			t.Errorf("%s: %v %+v, want %s", body, err, got.Scores, want)
		}
	}
}

func TestVectorsOfOtherDimensions(t *testing.T) {
	for _, b := range []modeltest.Behaviour{modeltest.ShortVector, modeltest.WideVector} {
		s, url := stand(t, nil)
		log := &strings.Builder{}
		o := options(url)
		o.Logger = slog.New(slog.NewTextHandler(&syncWriter{b: log}, nil))
		got, err := embed(t, embedder(t, o, 0), "first", "second "+modeltest.Mark(b, ""), "third")
		if reasonOf(err) != "denied" || got.Items != nil || s.Count() != 1 {
			t.Errorf("%s: %v, %d requests", b, err, s.Count())
		}
		if !strings.Contains(log.String(), "dimensions=1024 values_at_least=10") || strings.Contains(log.String(), "second") {
			t.Errorf("%s: the log: %s", b, log)
		}
	}
}

func TestACallThatIsCancelled(t *testing.T) {
	// Before the first request.
	s, url := stand(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got, err := embedder(t, options(url), 1).Embed(ctx, []string{"a", "b"})
	if err == nil || got.Requests != 0 || s.Count() != 0 {
		t.Errorf("before: %v, %d requests", err, s.Count())
	}

	// While a text of a failed piece is sent again.
	var n atomic.Int32
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	url, _ = server(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if n.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		cancel()
		<-r.Context().Done()
	})
	got, err = embedder(t, options(url), 2).Embed(ctx, []string{"a", "b", "c"})
	if reasonOf(err) != "killed" || got.Requests != 2 || n.Load() != 2 {
		t.Errorf("during the retry: %v, %d requests", err, n.Load())
	}
}

// An answer over the limit is not read, however good the start of it.
func TestAnAnswerThatIsTooLarge(t *testing.T) {
	url, _ := server(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"results":[{"index":0,"relevance_score":1}]}`+strings.Repeat(" ", 1<<20))
	})
	log := &strings.Builder{}
	o := options(url)
	o.Logger = slog.New(slog.NewTextHandler(&syncWriter{b: log}, nil))
	r, err := openai.NewReranker(o, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Rerank(t.Context(), "q", []string{"b"}); reasonOf(err) != "killed" || !strings.Contains(log.String(), "failed_at=size") {
		t.Errorf("%v: %s", err, log)
	}
}

// vLLM sends the candidates back, so the limit of the answer grows with what was sent.
func TestALongAnswerOfARanking(t *testing.T) {
	_, url := stand(t, nil)
	candidates := slices.Repeat([]string{strings.Repeat("word ", 8000)}, 4)
	got, err := rerank(t, url, 0, "q", candidates...)
	if err != nil || got.Requests != 1 || !slices.Equal(ranked(t, got, "q", candidates), make([]string, 4)) {
		t.Errorf("%v, %d requests", err, got.Requests)
	}
}

func TestTheDefaultBatch(t *testing.T) {
	s, url := stand(t, nil)
	texts := []string{"a1", "b", "c", "d", "e"}
	if _, err := embed(t, embedder(t, options(url), 0), texts...); err != nil {
		t.Fatal(err)
	}
	if _, err := rerank(t, url, 0, "q", texts...); err != nil {
		t.Fatal(err)
	}
	var sizes []int
	for _, seen := range s.Since(0) {
		sizes = append(sizes, len(seen.Parts))
	}
	if !slices.Equal(sizes, []int{4, 1, 4, 1}) {
		t.Errorf("pieces of %v", sizes)
	}
}

func TestNoTokenIsTakenForNothing(t *testing.T) {
	s, url := stand(t, nil)
	o := options(url)
	var taken atomic.Int32
	o.Token = func(context.Context) (string, error) { taken.Add(1); return "t", nil }
	r, err := openai.NewReranker(o, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, one := embed(t, embedder(t, o, 0), "", "\xff")
	_, two := r.Rerank(t.Context(), "q", []string{""})
	if one != nil || two != nil || taken.Load() != 0 || s.Count() != 0 {
		t.Errorf("%v, %v: %d tokens, %d requests", one, two, taken.Load(), s.Count())
	}
}

// The message of a text that is too long counts with status 400 only.
func TestTooLargeWithAnotherStatus(t *testing.T) {
	url, _ := server(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"input (9 tokens) is too large `+
			`to process. increase the physical batch size (current batch size: 8)"}}`)
	})
	got, err := embed(t, embedder(t, options(url), 1), "a text")
	// Not bound: the text alone failed, and the request that is known to be good fails the same way.
	if reasonOf(err) != "killed" || got.Items != nil {
		t.Errorf("%v %+v", err, got.Items)
	}
}
