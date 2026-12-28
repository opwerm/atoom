package openai_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/model"
	"atoom.id/model/modeltest"
	client "atoom.id/model/openai"
	"atoom.id/rerank"
	"atoom.id/rerank/conformance"
	rerankv1alpha1 "atoom.id/rerank/gen/atoom/rerank/v1alpha1"
	"atoom.id/rerank/openai"
)

// stand is a stand-in that waits a little before each answer, so that a call of many candidates takes long enough for the kit to
// see what runs beside it. It counts the requests.
type stand struct {
	stand    *modeltest.Server
	url      string
	requests atomic.Int32
}

func newStand(t *testing.T, delay time.Duration) *stand {
	t.Helper()
	s := &stand{stand: modeltest.New()}
	srv := httptest.NewServer(s.handler(delay))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

func (s *stand) handler(delay time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests.Add(1)
		time.Sleep(delay)
		s.stand.ServeHTTP(w, r)
	})
}

func options(address string) openai.Options {
	return openai.Options{Client: client.Options{
		Address: address, Model: "stand-model", EngineVersion: "1", Service: "test", Reach: model.ReachMachine,
		Logger: slog.New(slog.DiscardHandler),
	}}
}

func driver(t *testing.T, o openai.Options) conformance.Client {
	t.Helper()
	d, err := openai.New(o)
	if err != nil {
		t.Fatal(err)
	}
	path, h := d.Handler()
	c, stop := conformance.InProcess(path, h)
	t.Cleanup(stop)
	return c
}

func call(t *testing.T, c conformance.Client, question string, candidates ...string) (*rerankv1alpha1.RerankResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	res, err := c.Rerank(ctx, connect.NewRequest(&rerankv1alpha1.RerankRequest{
		Question: question, Candidates: candidates, AllowedReach: rerankv1alpha1.Reach_REACH_MACHINE,
	}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func capabilities(t *testing.T, c conformance.Client) *rerankv1alpha1.CapabilitiesResponse {
	t.Helper()
	res, err := c.Capabilities(t.Context(), connect.NewRequest(&rerankv1alpha1.CapabilitiesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg
}

func reasonOf(err error) string {
	_, reason := rerank.Classify(err)
	return reason
}

// The check goes to the server before the first call, and its scores are not the host's.
func TestTheCheckAndTheScores(t *testing.T) {
	s := newStand(t, 0)
	c := driver(t, options(s.url))
	if got := capabilities(t, c).GetScoreCheck(); got != rerankv1alpha1.ScoreCheck_SCORE_CHECK_UNCHECKED {
		t.Errorf("before a call: %v", got)
	}
	if n := s.requests.Load(); n != 0 {
		t.Errorf("New and Capabilities sent %d requests", n)
	}
	res, err := call(t, c, "red door", "a blue window", "the red door", "")
	if err != nil {
		t.Fatal(err)
	}
	got := res.GetScores()
	if got[0].GetScore() != modeltest.Score("red door", "a blue window") || got[1].GetScore() != modeltest.Score("red door", "the red door") ||
		got[2].GetRefused() != rerank.ReasonBroken {
		t.Errorf("%v", got)
	}
	if got := capabilities(t, c).GetScoreCheck(); got != rerankv1alpha1.ScoreCheck_SCORE_CHECK_CHECKED {
		t.Errorf("%v", got)
	}
	sent := s.stand.Since(0)
	if len(sent) != 5 || sent[0].Question != "What colour is a ripe banana?" || sent[4].Question != "red door" {
		t.Errorf("%d requests", len(sent))
	}
}

// A server that does not look at the question is not a re-ranker.
func TestAServerThatIsNoReranker(t *testing.T) {
	for name, score := range map[string]func(i int, text string) float64{
		"one score for all":      func(int, string) float64 { return 0.5 },
		"the later the higher":   func(i int, _ string) float64 { return float64(i) },
		"the earlier the higher": func(i int, _ string) float64 { return -float64(i) },
		"the longer the higher":  func(_ int, text string) float64 { return float64(len(text)) },
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct{ Documents []string }
			_ = json.NewDecoder(r.Body).Decode(&req)
			var out []map[string]any
			for i, d := range req.Documents {
				out = append(out, map[string]any{"index": i, "relevance_score": score(i, d)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": out})
		}))
		t.Cleanup(srv.Close)
		c := driver(t, options(srv.URL))
		if _, err := call(t, c, "a question", "a candidate"); reasonOf(err) != rerank.ReasonDenied {
			t.Errorf("%s: %v", name, err)
		}
		if got := capabilities(t, c).GetScoreCheck(); got != rerankv1alpha1.ScoreCheck_SCORE_CHECK_FAILED {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// The batch is the candidates of one request to the server, and is in the build.
func TestServerBatchAndBuild(t *testing.T) {
	s := newStand(t, 0)
	o := options(s.url)
	o.ServerBatch = 2
	c := driver(t, o)
	if _, err := call(t, c, "q", "1", "2", "3", "4", "5"); err != nil {
		t.Fatal(err)
	}
	var sizes []int
	for _, r := range s.stand.Since(8) { // after the four questions, two requests each, of the check
		sizes = append(sizes, len(r.Parts))
	}
	if !slices.Equal(sizes, []int{2, 2, 1}) {
		t.Errorf("%v", sizes)
	}

	build := func(change func(*openai.Options)) string {
		o := options("http://127.0.0.1:1")
		change(&o)
		return capabilities(t, driver(t, o)).GetBuild()
	}
	first := build(func(*openai.Options) {})
	if same := build(func(o *openai.Options) { o.ServerBatch = client.DefaultBatch }); same != first {
		t.Error("the default batch, said, changes the build")
	}
	for name, change := range map[string]func(*openai.Options){
		"model":          func(o *openai.Options) { o.Client.Model = "other" },
		"model version":  func(o *openai.Options) { o.Client.ModelVersion = "q8" },
		"engine version": func(o *openai.Options) { o.Client.EngineVersion = "2" },
		"engine name":    func(o *openai.Options) { o.Client.EngineName = "other" },
		"server batch":   func(o *openai.Options) { o.ServerBatch = 1 },
	} {
		if b := build(change); b == first {
			t.Errorf("%s: the build stays %s", name, b)
		}
	}
	// "1" is the version of the rules now; a change of them changes it here too.
	r, err := client.NewReranker(options("http://127.0.0.1:1").Client, client.DefaultBatch)
	if err != nil {
		t.Fatal(err)
	}
	made, err := json.Marshal([]any{"1", r.Info().Build, client.DefaultBatch})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(made)
	if want := "rerank-openai-1-" + hex.EncodeToString(sum[:8]); first != want {
		t.Errorf("build %s, want %s", first, want)
	}
}

// The price, the usage of the server and the time a check is good for reach the port.
func TestPriceUsageAndCheckEvery(t *testing.T) {
	s := newStand(t, 0)
	o := options(s.url)
	o.Client.Price = &model.Price{Currency: "EUR", InputPerMillionMicros: 1_000_000}
	o.CheckEvery = time.Nanosecond
	c := driver(t, o)
	if got := capabilities(t, c).GetPrice(); got.GetCurrency() != "EUR" || got.GetInputPerMillionMicros() != 1_000_000 {
		t.Errorf("price %v", got)
	}
	for range 2 {
		res, err := call(t, c, "q", "a candidate")
		if err != nil {
			t.Fatal(err)
		}
		// Four requests for the check and one for the candidate, each counted by the server.
		u := res.GetUsage()
		if u.GetInputTokens() != 5*modeltest.InputTokens || u.GetCostMicros() != 5*modeltest.InputTokens || u.GetCurrency() != "EUR" {
			t.Errorf("usage %v", u)
		}
	}
	if n := s.requests.Load(); n != 10 {
		t.Errorf("%d requests: each call checks again", n)
	}
}

// A pair over the server's batch is bound in its score, as the server says it, and the others are scored.
func TestALongPair(t *testing.T) {
	s := newStand(t, 0)
	s.stand.BatchBytes = 100
	c := driver(t, options(s.url))
	res, err := call(t, c, "q", "short", strings.Repeat("word ", 30), "also short")
	if err != nil {
		t.Fatal(err)
	}
	got := res.GetScores()
	if got[1].GetRefused() != rerank.ReasonBound || got[0].GetRefused() != "" || got[2].GetRefused() != "" {
		t.Errorf("%v", got)
	}
	// A question that the server cannot take with any candidate refuses the call.
	if _, err := call(t, c, strings.Repeat("word ", 30), "short"); reasonOf(err) != rerank.ReasonBound {
		t.Errorf("a long question: %v", err)
	}
}

func TestLoadingAndAway(t *testing.T) {
	loading := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(loading.Close)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gone := "http://" + l.Addr().String()
	_ = l.Close()
	for name, url := range map[string]string{"loading": loading.URL, "away": gone} {
		if _, err := call(t, driver(t, options(url)), "q", "a candidate"); reasonOf(err) != rerank.ReasonEngine {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Neither a refusal nor a log holds a text, a score, the token or what the server said.
func TestNothingLeaks(t *testing.T) {
	const text, token = "s3cret-mark-77", "t0ken-mark-88"
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&syncWriter{b: &logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, b := range []modeltest.Behaviour{
		modeltest.Broken, modeltest.Rejected, modeltest.Loading, modeltest.NoKey, modeltest.Garbage, modeltest.NullNumber,
		modeltest.NotSupported, modeltest.TooLongBatch,
	} {
		s := newStand(t, 0)
		o := options(s.url)
		o.Client.Logger, o.Client.TokenFile = log, file
		c := driver(t, o)
		sent := text + " " + modeltest.Mark(b, "")
		res, err := call(t, c, "question of "+text, sent)
		// The stand-in's score of the pair is not in the log.
		if n := strconv.FormatFloat(float64(modeltest.Score("question of "+text, sent)), 'g', -1, 32); len(n) > 3 &&
			strings.Contains(logs.String(), n) {
			t.Errorf("%s: a score is in the log", b)
		}
		said := logs.String()
		if err != nil {
			said += err.Error()
		} else {
			said += res.String()
		}
		for _, w := range []string{text, token, "standin", "too large to process", "increase the physical"} {
			if strings.Contains(said, w) {
				t.Errorf("%s: %q is in the log or the refusal", b, w)
			}
		}
	}
	if logs.Len() == 0 {
		t.Error("nothing was logged, so nothing was looked at")
	}
}

type syncWriter struct {
	mu sync.Mutex
	b  *bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}
