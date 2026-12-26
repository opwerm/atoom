package openai_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"atoom.id/model"
	"atoom.id/model/modeltest"
	"atoom.id/model/openai"
)

// stand is a stand-in that runs; wrap may watch or change what comes in before it.
func stand(t *testing.T, wrap func(http.Handler) http.Handler) (*modeltest.Server, string) {
	t.Helper()
	s := modeltest.New()
	var h http.Handler = s
	if wrap != nil {
		h = wrap(s)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	t.Cleanup(func() {
		if m := s.Malformed(); len(m) != 0 {
			t.Errorf("the stand-in could not read: %v", m)
		}
	})
	return s, srv.URL
}

func embedder(t *testing.T, o openai.Options, batch int) *openai.Embedder {
	t.Helper()
	e, err := openai.NewEmbedder(o, modeltest.Dimensions, batch)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func embed(t *testing.T, e *openai.Embedder, texts ...string) (openai.Embedded, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	return e.Embed(ctx, texts)
}

func reasonOf(err error) string {
	if err == nil {
		return ""
	}
	_, reason := model.Classify(err)
	if reason == "" {
		return "?"
	}
	return reason
}

// near says that two vectors are the same up to rounding.
func near(a, b []float32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if math.Abs(float64(a[i]-b[i])) > 1e-6 {
			return false
		}
	}
	return true
}

// refusals are the reasons of the items, "" for one that has the vector of its own text.
func refusals(t *testing.T, got openai.Embedded, texts []string) []string {
	t.Helper()
	out := make([]string, len(got.Items))
	for i, it := range got.Items {
		out[i] = it.Refused
		if it.Refused == "" && !near(it.Vector, modeltest.Vector(texts[i])) { //nolint:gosec // one item for each text
			t.Errorf("item %d has not the vector of its text", i)
		}
		if it.Refused != "" && it.Vector != nil {
			t.Errorf("item %d is refused and has a vector", i)
		}
	}
	return out
}

// The stand-in answers in reverse order, so the vectors match their texts only by the index.
func TestVectorsComeByIndexInPiecesSentOneAtATime(t *testing.T) {
	var running, most atomic.Int32
	s, url := stand(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := running.Add(1)
			most.Store(max(most.Load(), n))
			time.Sleep(10 * time.Millisecond)
			next.ServeHTTP(w, r)
			running.Add(-1)
		})
	})
	o := options(url + "/v1")
	o.Token = func(context.Context) (string, error) { return "secret", nil }
	o.Price = &model.Price{Currency: "EUR", InputPerMillionMicros: 1_000_000}
	texts := []string{"one", "two", "three", "four", "five"}
	got, err := embed(t, embedder(t, o, 2), texts...)
	if err != nil {
		t.Fatal(err)
	}
	if r := refusals(t, got, texts); !slices.Equal(r, make([]string, 5)) {
		t.Errorf("refused: %q", r)
	}
	seen := s.Since(0)
	if len(seen) != 3 || got.Requests != 3 || most.Load() != 1 {
		t.Fatalf("%d requests, %d counted, %d at once", len(seen), got.Requests, most.Load())
	}
	want := `{"model":"m","input":["one","two"],"encoding_format":"float"}`
	if string(seen[0].Body) != want || seen[0].Authorization != "Bearer secret" {
		t.Errorf("the body %s, want %s", seen[0].Body, want)
	}
	u := got.Usage
	if *u.InputTokens != 3*modeltest.InputTokens || *u.OutputTokens != 0 || *u.CostMicros != 3*modeltest.InputTokens {
		t.Errorf("usage %d %d %d", *u.InputTokens, *u.OutputTokens, *u.CostMicros)
	}
}

func TestAVectorIsMadeOfLengthOne(t *testing.T) {
	_, url := stand(t, nil)
	texts := []string{"a " + modeltest.Mark(modeltest.LongVector, "")}
	got, err := embed(t, embedder(t, options(url), 0), texts...)
	if err != nil {
		t.Fatal(err)
	}
	if r := refusals(t, got, texts); r[0] != "" {
		t.Errorf("refused %q", r)
	}
}

// A vector that is no good is unfit for its own text only.
func TestAVectorThatIsNoGood(t *testing.T) {
	for _, b := range []modeltest.Behaviour{
		modeltest.NullNumber, modeltest.ZeroVector, modeltest.ImmenseNumber,
	} {
		s, url := stand(t, nil)
		texts := []string{"first", "second " + modeltest.Mark(b, ""), "third"}
		got, err := embed(t, embedder(t, options(url), 0), texts...)
		if err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if r := refusals(t, got, texts); !slices.Equal(r, []string{"", "unfit", ""}) || s.Count() != 1 {
			t.Errorf("%s: %q, %d requests", b, r, s.Count())
		}
	}
	// A value of 1e300 is a number: it takes the whole length, and the norm does not overflow.
	_, url := stand(t, nil)
	got, err := embed(t, embedder(t, options(url), 0), modeltest.Mark(modeltest.HugeNumber, ""))
	if err != nil || got.Items[0].Refused != "" || got.Items[0].Vector[7] != 1 || got.Items[0].Vector[0] != 0 {
		t.Errorf("a huge value: %v %+v", err, got.Items)
	}
}

// An answer whose indexes are wrong is unreadable: the piece is sent again one text at a time, and only the text whose entry is
// still wrong alone is killed, after one more request that is known to be good.
func TestAnIndexThatIsWrong(t *testing.T) {
	for b, want := range map[modeltest.Behaviour]string{
		modeltest.NoIndex: "killed", modeltest.OutOfRange: "killed", modeltest.ExtraEntry: "killed", modeltest.MissingEntry: "killed",
		modeltest.SameIndex: "", // alone, its index is 0
	} {
		s, url := stand(t, nil)
		texts := []string{"first", "second " + modeltest.Mark(b, ""), "third"}
		got, err := embed(t, embedder(t, options(url), 0), texts...)
		if err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		requests := 4
		if want == "killed" {
			requests = 5
		}
		if r := refusals(t, got, texts); !slices.Equal(r, []string{"", want, ""}) || s.Count() != requests || got.Requests != requests {
			t.Errorf("%s: %q, %d requests", b, r, s.Count())
		}
	}
}

// Each way the server can fail: a fault of one text costs that text alone, and any other ends the call.
func TestEachFailureOfAnEmbedding(t *testing.T) {
	for _, tc := range []struct {
		mark        modeltest.Behaviour
		content     string
		call, item  string
		requests    int
		knownTokens bool
	}{
		{mark: modeltest.TooLongBatch, item: "bound", requests: 4, knownTokens: true},
		{mark: modeltest.TooLong, item: "bound", requests: 4, knownTokens: true},
		{mark: modeltest.TooLarge, item: "bound", requests: 4, knownTokens: true},
		// A killed text costs one request more, which is known to be good.
		{mark: modeltest.Broken, item: "killed", requests: 5},
		{mark: modeltest.Rejected, item: "killed", requests: 5},
		{mark: modeltest.Garbage, item: "killed", requests: 5},
		{mark: modeltest.BrokenOff, item: "killed", requests: 5},
		{mark: modeltest.Dies, item: "killed", requests: 5},
		{mark: modeltest.Redirect, item: "killed", requests: 5},
		{mark: modeltest.Oversized, content: "4000000", item: "killed", requests: 5},
		{mark: modeltest.Loading, call: "engine", requests: 1},
		{mark: modeltest.BadGateway, call: "engine", requests: 1},
		{mark: modeltest.NoAnswer, call: "engine", requests: 1},
		{mark: modeltest.Busy, call: "quota", requests: 1, knownTokens: true},
		{mark: modeltest.NoKey, call: "denied", requests: 1, knownTokens: true},
		{mark: modeltest.Forbidden, call: "denied", requests: 1, knownTokens: true},
		{mark: modeltest.NoModel, call: "denied", requests: 1, knownTokens: true},
		{mark: modeltest.NotSupported, call: "denied", requests: 1, knownTokens: true},
	} {
		t.Run(string(tc.mark), func(t *testing.T) {
			s, url := stand(t, nil)
			texts := []string{"first", "second " + modeltest.Mark(tc.mark, tc.content), "third"}
			got, err := embed(t, embedder(t, options(url), 0), texts...)
			if reasonOf(err) != tc.call || s.Count() != tc.requests || got.Requests != tc.requests || s.Redirected() != 0 {
				t.Fatalf("%v, want %q; %d requests", err, tc.call, s.Count())
			}
			if (got.Usage.InputTokens != nil) != tc.knownTokens {
				t.Errorf("usage %+v", got.Usage)
			}
			if tc.call != "" {
				a, ok := model.AttemptOf(err)
				if !ok || got.Items != nil || a.Build == "" || a.Engine.Generated {
					t.Errorf("attempt %+v, items %v", a, got.Items)
				}
				return
			}
			if r := refusals(t, got, texts); !slices.Equal(r, []string{"", tc.item, ""}) {
				t.Errorf("%q, want %s", r, tc.item)
			}
		})
	}
}

func TestRetryAfterOfACall(t *testing.T) {
	_, url := stand(t, nil)
	_, err := embed(t, embedder(t, options(url), 0), modeltest.Mark(modeltest.BusyRetry, ""))
	a, ok := model.AttemptOf(err)
	if !ok || a.RetryAfter != modeltest.RetryAfterSeconds*time.Second {
		t.Fatalf("%v %+v", err, a)
	}
}

// A piece of one text that is too long is not sent again: whose fault it is is known. A failure with no cause is tried once more,
// and then the server is asked for something known to be good.
func TestAPieceOfOneText(t *testing.T) {
	for mark, requests := range map[modeltest.Behaviour]int{modeltest.TooLongBatch: 1, modeltest.Broken: 3} {
		s, url := stand(t, nil)
		if _, err := embed(t, embedder(t, options(url), 1), modeltest.Mark(mark, "")); err != nil || s.Count() != requests {
			t.Errorf("%s: %v, %d requests", mark, err, s.Count())
		}
	}
}

func TestATextThatIsNotSent(t *testing.T) {
	s, url := stand(t, nil)
	e := embedder(t, options(url), 0)
	texts := []string{"", "good", "bad \xff"}
	got, err := embed(t, e, texts...)
	if err != nil {
		t.Fatal(err)
	}
	if r := refusals(t, got, texts); !slices.Equal(r, []string{"broken", "", "broken"}) || len(s.Since(0)[0].Parts) != 1 {
		t.Errorf("%q", r)
	}
	got, err = embed(t, e, "", "")
	if err != nil || s.Count() != 1 || got.Requests != 0 || *got.Usage.InputTokens != 0 {
		t.Errorf("nothing to send: %v, %d requests, %+v", err, s.Count(), got.Usage)
	}
}

// Only the whole message of llama.cpp, with its type, makes a status 400 a text that is too long.
func TestWhichBadRequestIsATextThatIsTooLong(t *testing.T) {
	const message = "input (9 tokens) is too large to process. increase the physical batch size (current batch size: 8)"
	for body, want := range map[string]string{
		`{"error":{"code":400,"type":"invalid_request_error","message":"` + message + `"}}`:            "bound",
		`{"error":{"code":400,"type":"server_error","message":"` + message + `"}}`:                     "killed",
		`{"error":{"code":400,"type":"invalid_request_error","message":"no field: ` + message + `"}}`:  "killed",
		`{"error":{"code":400,"type":"invalid_request_error","message":"` + message + ` and more"}}`:   "killed",
		`{"error":{"code":400,"type":"invalid_request_error","message":"input is too large to read"}}`: "killed",
		`{"error":{"code":400,"type":"invalid_request_error"}}`:                                        "killed",
	} {
		_, url := stand(t, spoil("a text", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, body)
		}))
		got, err := embed(t, embedder(t, options(url), 1), "a text")
		if err != nil || got.Items[0].Refused != want {
			t.Errorf("%s: %v %+v, want %s", body, err, got.Items, want)
		}
	}
}

// after answers the first n requests with the stand-in and every later one with a status.
func after(n int32, status int) func(http.Handler) http.Handler {
	var seen atomic.Int32
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if seen.Add(1) > n {
				w.WriteHeader(status)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func TestAServerThatGoesDuringACall(t *testing.T) {
	broke := modeltest.Mark(modeltest.Broken, "")
	for name, tc := range map[string]struct {
		answered int32 // requests before the server says it is loading
		texts    []string
		want     string
	}{
		// Nothing failed: the server went, and no text is to blame.
		"between two pieces": {1, []string{"a", "b"}, "engine"},
		// The server was there for the piece and is gone for its texts.
		"during the retry":          {1, []string{broke}, "killed"},
		"during the retry, too big": {1, []string{modeltest.Mark(modeltest.TooLongBatch, ""), "b"}, "killed"},
		// A text failed for no known cause and the next request finds no server: that text may be why.
		"after a killed text": {2, []string{broke, "b"}, "killed"},
	} {
		_, url := stand(t, after(tc.answered, http.StatusServiceUnavailable))
		batch := 1
		if name == "during the retry, too big" {
			batch = 2
		}
		if _, err := embed(t, embedder(t, options(url), batch), tc.texts...); reasonOf(err) != tc.want {
			t.Errorf("%s: %v, want %s", name, err, tc.want)
		}
	}
}

func TestAServerThatIsAwayAndATokenThatCannotBeHad(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := "http://" + l.Addr().String()
	_ = l.Close()
	got, err := embed(t, embedder(t, options(address), 0), "a text")
	if _, sent := model.AttemptOf(err); reasonOf(err) != "engine" || sent || got.Requests != 0 {
		t.Errorf("no server: %v", err)
	}

	s, url := stand(t, nil)
	o := options(url)
	o.TokenFile = tokenFile(t)
	e := embedder(t, o, 0)
	if err := os.Remove(o.TokenFile); err != nil {
		t.Fatal(err)
	}
	if _, err := embed(t, e, "a text"); reasonOf(err) != "denied" {
		t.Errorf("no token file: %v", err)
	}
	o.TokenFile = ""
	o.Token = func(context.Context) (string, error) { return "", errors.New("away") }
	if _, err := embed(t, embedder(t, o, 0), "a text"); reasonOf(err) != "engine" || s.Count() != 0 {
		t.Errorf("no token source: %v", err)
	}
}

func TestADeadlineBeforeAndAfterSending(t *testing.T) {
	s, url := stand(t, nil)
	e := embedder(t, options(url), 1)
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := e.Embed(ctx, []string{"a text"}); reasonOf(err) != "engine" || s.Count() != 0 {
		t.Errorf("before: %v", err)
	}
	// The first piece is answered and the second never: the call was sent, and no further piece follows.
	ctx, cancel = context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	got, err := e.Embed(ctx, []string{"a", modeltest.Mark(modeltest.Stall, ""), "c"})
	if reasonOf(err) != "slow" || s.Count() != 2 || got.Requests != 2 {
		t.Errorf("after: %v, %d requests", err, s.Count())
	}
	select {
	case <-s.Since(1)[0].Closed():
	case <-time.After(5 * time.Second):
		t.Error("the connection of the stalled piece is still open")
	}
}

// Nothing was sent yet, whatever took the time.
func TestATokenThatComesAfterTheDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	s, url := stand(t, nil)
	o := options(url)
	o.Token = func(context.Context) (string, error) { <-ctx.Done(); return "t", nil }
	if _, err := embedder(t, o, 1).Embed(ctx, []string{"a"}); reasonOf(err) != "engine" || s.Count() != 0 {
		t.Errorf("%v, %d requests", err, s.Count())
	}
}

func TestNothingPrivateInLogsAndErrors(t *testing.T) {
	_, url := stand(t, nil)
	log := &strings.Builder{}
	o := options(url)
	o.Logger = slog.New(slog.NewTextHandler(&syncWriter{b: log}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	o.Token = func(context.Context) (string, error) { return "tok-SECRET", nil }
	e := embedder(t, o, 0)
	r, err := openai.NewReranker(o, 0)
	if err != nil {
		t.Fatal(err)
	}
	var errs, numbers []string
	for _, b := range []modeltest.Behaviour{
		modeltest.OK, modeltest.Rejected, modeltest.Garbage, modeltest.TooLongBatch, modeltest.Loading, modeltest.NoKey,
	} {
		text := "PRIVATE " + modeltest.Mark(b, "")
		// The first digits of a value of the text's vector, as a log would write them.
		numbers = append(numbers, strconv.FormatFloat(math.Abs(float64(modeltest.Vector(text)[0])), 'f', 8, 32))
		_, one := e.Embed(t.Context(), []string{text})
		_, two := r.Rerank(t.Context(), "SECRET question", []string{text})
		for _, err := range []error{one, two} {
			if err != nil {
				errs = append(errs, err.Error())
			}
		}
	}
	all := log.String() + strings.Join(errs, "\n")
	for _, private := range append(numbers, "PRIVATE", "SECRET", "standin", "refused:", "too large", "Loading", "127.0.0.1") {
		if strings.Contains(all, private) {
			t.Errorf("%q is in the log or an error:\n%s", private, all)
		}
	}
	if !strings.Contains(log.String(), "outcome=ok") || len(errs) == 0 {
		t.Errorf("no log or no error: %s", log)
	}
}

func TestSettingsOfAnEmbedder(t *testing.T) {
	o := options("http://127.0.0.1:1")
	for _, bad := range [][2]int{{0, 0}, {openai.MaxDimensions + 1, 0}, {8, -1}} {
		if _, err := openai.NewEmbedder(o, bad[0], bad[1]); err == nil {
			t.Errorf("dimensions %d, batch %d", bad[0], bad[1])
		}
	}
	o.Model = ""
	if _, err := openai.NewEmbedder(o, 8, 0); err == nil {
		t.Error("no model")
	}
	o.Model = "m"
	build := func(o openai.Options, dimensions, batch int) string {
		e, err := openai.NewEmbedder(o, dimensions, batch)
		if err != nil {
			t.Fatal(err)
		}
		return e.Info().Build
	}
	same := build(o, 8, 0)
	other := o
	other.Address, other.Service = "http://127.0.0.1:2", "other"
	if build(other, 8, 32) != same {
		t.Error("the address or the batch changes the build")
	}
	other.EngineVersion = "2"
	if build(other, 8, 0) == same || build(o, 16, 0) == same {
		t.Error("the server's version or the dimensions do not change the build")
	}
}
