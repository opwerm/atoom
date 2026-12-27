package openai_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"math"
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

	"atoom.id/embed"
	"atoom.id/embed/conformance"
	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
	"atoom.id/embed/openai"
	"atoom.id/model"
	"atoom.id/model/modeltest"
	client "atoom.id/model/openai"
)

// The name of the space of BGE-M3. Hosts keep it beside their vectors and would have to embed everything again if it changed:
// NO RELEASE MAY CHANGE IT. A change of the card that makes this test fail is a new card, not an edit of this one.
const (
	bgeM3Space  = "emb1-422cca3c22f51157"
	gemma2Space = "emb1-f40c088f5d35eab6"
)

// cardOf is a card file whose reference vectors are the stand-in's, so that a stand-in passes the check.
func cardOf(t *testing.T, change func(map[string]any)) string {
	t.Helper()
	c := map[string]any{
		"name": "stand/model", "revision": "1", "pooling": "cls", "dimensions": modeltest.Dimensions, "normalising": "l2",
		"question_prefix": "q: ", "document_prefix": "d: ",
		"reference": []any{reference("first fixed text"), reference("second fixed text")},
	}
	if change != nil {
		change(c)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return write(t, raw)
}

func reference(text string) map[string]any {
	var b []byte
	for _, v := range modeltest.Vector(text) {
		b = binary.LittleEndian.AppendUint32(b, math.Float32bits(v))
	}
	return map[string]any{"name": "n", "text": text, "vector": base64.StdEncoding.EncodeToString(b)}
}

func write(t *testing.T, raw []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "card.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil { //nolint:gosec // a file of the test
		t.Fatal(err)
	}
	return path
}

// stand is a stand-in that waits a little before each answer, so that a call of many texts takes long enough for the kit to see
// what runs beside it. It keeps the paths of the requests.
type stand struct {
	stand *modeltest.Server
	url   string

	mu    sync.Mutex
	paths []string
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
		s.mu.Lock()
		s.paths = append(s.paths, r.URL.Path)
		s.mu.Unlock()
		time.Sleep(delay)
		s.stand.ServeHTTP(w, r)
	})
}

func (s *stand) requests(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, p := range s.paths {
		if p == path {
			n++
		}
	}
	return n
}

func options(address, card string) openai.Options {
	return openai.Options{
		Client: client.Options{
			Address: address, Model: "stand-model", EngineVersion: "1", Service: "test", Reach: model.ReachMachine,
			Logger: slog.New(slog.DiscardHandler),
		},
		CardFile: card,
	}
}

func driver(t *testing.T, o openai.Options) (*embed.Service, conformance.Client) {
	t.Helper()
	d, err := openai.New(o)
	if err != nil {
		t.Fatal(err)
	}
	path, h := d.Handler()
	c, stop := conformance.InProcess(path, h)
	t.Cleanup(stop)
	return d, c
}

func call(t *testing.T, c conformance.Client, texts ...string) (*embedv1alpha1.EmbedResponse, error) {
	t.Helper()
	return as(t, c, embedv1alpha1.Role_ROLE_DOCUMENT, texts...)
}

func as(t *testing.T, c conformance.Client, role embedv1alpha1.Role, texts ...string) (*embedv1alpha1.EmbedResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	res, err := c.Embed(ctx, connect.NewRequest(&embedv1alpha1.EmbedRequest{
		Texts: texts, Role: role, AllowedReach: embedv1alpha1.Reach_REACH_MACHINE,
	}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func capabilities(t *testing.T, c conformance.Client) *embedv1alpha1.CapabilitiesResponse {
	t.Helper()
	res, err := c.Capabilities(t.Context(), connect.NewRequest(&embedv1alpha1.CapabilitiesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg
}

func reasonOf(err error) string {
	_, reason := embed.Classify(err)
	return reason
}

func TestTheBuiltInCard(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var dialled atomic.Int32
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			dialled.Add(1)
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { _ = l.Close() })
	_, c := driver(t, options("http://"+l.Addr().String(), ""))
	caps := capabilities(t, c)
	if n := dialled.Load(); n != 0 {
		t.Errorf("New and Capabilities opened %d connections", n)
	}
	if caps.GetSpace() != bgeM3Space {
		t.Errorf("the space of BGE-M3 is %s and was %s: no release may change it", caps.GetSpace(), bgeM3Space)
	}
	if caps.GetDimensions() != 1024 || caps.GetSpaceCheck() != embedv1alpha1.SpaceCheck_SPACE_CHECK_UNCHECKED {
		t.Errorf("%v", caps)
	}
	if caps.GetEngine().GetModel() != "stand-model" {
		t.Errorf("%v", caps.GetEngine())
	}
	if got := openai.Cards(); !slices.Equal(got, []string{"bge-m3", "embeddinggemma-2"}) {
		t.Errorf("cards %v", got)
	}
}

// The second built-in card: its space is fixed too, and its two prefixes are the ones that its maker names for a search.
func TestTheCardOfEmbeddingGemma2(t *testing.T) {
	s := newStand(t, 0)
	o := options(s.url, "")
	o.Card = "embeddinggemma-2"
	_, c := driver(t, o)
	if caps := capabilities(t, c); caps.GetSpace() != gemma2Space || caps.GetDimensions() != 768 {
		t.Errorf("the space of EmbeddingGemma 2 is %s of %d and was %s: no release may change it", caps.GetSpace(), caps.GetDimensions(), gemma2Space)
	}
}

// The reference texts of the built-in card go to the server as the card has them, and the check of a server that gives other
// vectors denies.
func TestTheBuiltInCardAgainstAnotherModel(t *testing.T) {
	raw, err := os.ReadFile("cards/bge-m3.json")
	if err != nil {
		t.Fatal(err)
	}
	var card struct{ Reference []struct{ Text string } }
	if err := json.Unmarshal(raw, &card); err != nil || len(card.Reference) != 4 {
		t.Fatalf("%d texts: %v", len(card.Reference), err)
	}
	s := newStand(t, 0)
	_, c := driver(t, options(s.url, ""))
	if _, err := call(t, c, "a text"); reasonOf(err) != embed.ReasonDenied {
		t.Fatalf("%v", err)
	}
	var want, got []string
	for _, r := range card.Reference {
		want = append(want, r.Text)
	}
	for _, p := range s.stand.Since(0)[0].Parts {
		got = append(got, p.Text)
	}
	if !slices.Equal(got, want) {
		t.Errorf("sent %q", got)
	}
	if got := capabilities(t, c).GetSpaceCheck(); got != embedv1alpha1.SpaceCheck_SPACE_CHECK_FAILED {
		t.Errorf("%v", got)
	}
}

// Each prefix of the card is put before the texts of its role and not before the reference texts, and a card with no reference
// leaves the space unchecked.
func TestACardFile(t *testing.T) {
	s := newStand(t, 0)
	_, c := driver(t, options(s.url, cardOf(t, nil)))
	res, err := call(t, c, "a text")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := as(t, c, embedv1alpha1.Role_ROLE_QUESTION, "a question"); err != nil {
		t.Fatal(err)
	}
	var sent []string
	for _, r := range s.stand.Since(0) {
		for _, p := range r.Parts {
			sent = append(sent, p.Text)
		}
	}
	if !slices.Equal(sent, []string{"first fixed text", "second fixed text", "d: a text", "q: a question"}) {
		t.Errorf("sent %q", sent)
	}
	if res.GetSpace() != capabilities(t, c).GetSpace() || res.GetSpace() == bgeM3Space {
		t.Errorf("space %s", res.GetSpace())
	}
	if got := capabilities(t, c).GetSpaceCheck(); got != embedv1alpha1.SpaceCheck_SPACE_CHECK_CHECKED {
		t.Errorf("%v", got)
	}

	_, c = driver(t, options(s.url, cardOf(t, func(m map[string]any) { delete(m, "reference") })))
	if _, err := call(t, c, "a text"); err != nil {
		t.Fatal(err)
	}
	if got := capabilities(t, c).GetSpaceCheck(); got != embedv1alpha1.SpaceCheck_SPACE_CHECK_UNCHECKED {
		t.Errorf("no reference: %v", got)
	}
}

// The similarity of the card is the threshold of the check.
func TestTheSimilarityOfTheCard(t *testing.T) {
	// A reference vector a little off the server's: cosine near 0.995.
	off := func(m map[string]any) {
		v := modeltest.Vector("first fixed text")
		other := modeltest.Vector("another text")
		var b []byte
		for i := range v {
			b = binary.LittleEndian.AppendUint32(b, math.Float32bits(v[i]+0.1*other[i]))
		}
		m["reference"] = []any{map[string]any{"text": "first fixed text", "vector": base64.StdEncoding.EncodeToString(b)}}
	}
	for similarity, want := range map[float64]string{0.99: "", 0.999: embed.ReasonDenied} {
		s := newStand(t, 0)
		_, c := driver(t, options(s.url, cardOf(t, func(m map[string]any) { off(m); m["similarity"] = similarity })))
		if _, err := call(t, c, "a text"); reasonOf(err) != want {
			t.Errorf("similarity %g: %v", similarity, err)
		}
	}
}

func TestBadCards(t *testing.T) {
	good, err := os.ReadFile(cardOf(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	set := func(k string, v any) string { return cardOf(t, func(m map[string]any) { m[k] = v }) }
	short := reference("t")
	short["vector"] = "AAAAAA=="
	long, extra, upper := reference("t"), reference("t"), reference("t")
	// A good vector with one value more: what is beyond the dimensions must not be dropped in silence.
	b, err := base64.StdEncoding.DecodeString(long["vector"].(string))
	if err != nil {
		t.Fatal(err)
	}
	long["vector"] = base64.StdEncoding.EncodeToString(append(b, 0, 0, 128, 63))
	extra["tokens"] = 1
	upper["Text"] = "another"
	for name, path := range map[string]string{
		"not json": write(t, []byte("no")), "two objects": write(t, append(good, good...)),
		"a member twice": write(t, []byte(`{"name":"a",`+string(good[1:]))),
		"unknown member": set("tokens", 1), "no name": set("name", ""), "no revision": set("revision", ""),
		"no pooling": set("pooling", ""), "no dimensions": set("dimensions", 0), "too many dimensions": set("dimensions", 1<<20),
		"normalising": set("normalising", "none"), "similarity 0": set("similarity", 0), "similarity 2": set("similarity", 2),
		"short vector": set("reference", []any{short}), "long vector": set("reference", []any{long}),
		"no text":                               set("reference", []any{reference("")}),
		"a name in another case":                set("Similarity", 0.5),
		"a name in another case alone":          cardOf(t, func(m map[string]any) { m["Name"] = m["name"]; delete(m, "name") }),
		"unknown member of a reference":         set("reference", []any{extra}),
		"a name of a reference in another case": set("reference", []any{upper}),
		"a reference that is null":              set("reference", []any{nil}),
		"similarity 1":                          set("similarity", 1),
		"too large":                             write(t, append(good, bytes.Repeat([]byte(" "), 4<<20)...)), "no file": "/nonexistent",
	} {
		// The card is refused as a card, and not by what would read it later.
		if _, err := openai.New(options("http://127.0.0.1:1", path)); err == nil || !strings.HasPrefix(err.Error(), "openai: the card") {
			t.Errorf("%s: %v", name, err)
		}
	}
	o := options("http://127.0.0.1:1", cardOf(t, nil))
	o.Card = openai.DefaultCard
	if _, err := openai.New(o); err == nil {
		t.Error("a built-in card and a file: taken")
	}
	o = options("http://127.0.0.1:1", "")
	o.Card = "no-such-model"
	if _, err := openai.New(o); err == nil {
		t.Error("an unknown card: taken")
	}
}

// The build changes with what can change a vector; the space does not.
func TestBuildAndSpace(t *testing.T) {
	get := func(change func(*openai.Options)) (string, string) {
		o := options("http://127.0.0.1:1", "")
		change(&o)
		_, c := driver(t, o)
		caps := capabilities(t, c)
		return caps.GetBuild(), caps.GetSpace()
	}
	build, space := get(func(*openai.Options) {})
	if same, _ := get(func(o *openai.Options) { o.ServerBatch = client.DefaultBatch }); same != build {
		t.Error("the default batch, said, changes the build")
	}
	for name, change := range map[string]func(*openai.Options){
		"model":          func(o *openai.Options) { o.Client.Model = "other" },
		"model version":  func(o *openai.Options) { o.Client.ModelVersion = "q8" },
		"engine version": func(o *openai.Options) { o.Client.EngineVersion = "2" },
		"engine name":    func(o *openai.Options) { o.Client.EngineName = "other" },
		"server batch":   func(o *openai.Options) { o.ServerBatch = 1 },
	} {
		b, s := get(change)
		if b == build || s != space {
			t.Errorf("%s: build %s was %s, space %s was %s", name, b, build, s, space)
		}
	}
	if !strings.HasPrefix(build, "embed-openai-1-") || !strings.HasSuffix(build, "/"+space) {
		t.Errorf("build %s", build)
	}
}

// The price, the usage of the server and the time a check is good for reach the port.
func TestPriceUsageAndCheckEvery(t *testing.T) {
	s := newStand(t, 0)
	o := options(s.url, cardOf(t, nil))
	o.Client.Price = &model.Price{Currency: "EUR", InputPerMillionMicros: 1_000_000}
	o.CheckEvery = time.Nanosecond
	_, c := driver(t, o)
	if got := capabilities(t, c).GetPrice(); got.GetCurrency() != "EUR" || got.GetInputPerMillionMicros() != 1_000_000 {
		t.Errorf("price %v", got)
	}
	for range 2 {
		res, err := call(t, c, "a text")
		if err != nil {
			t.Fatal(err)
		}
		// One request for the check and one for the text, each counted by the server.
		u := res.GetUsage()
		if u.GetInputTokens() != 2*modeltest.InputTokens || u.GetCostMicros() != 2*modeltest.InputTokens || u.GetCurrency() != "EUR" {
			t.Errorf("usage %v", u)
		}
	}
	if n := s.requests("/v1/embeddings"); n != 4 {
		t.Errorf("%d requests: each call checks again", n)
	}
}

// The version of the driver's own rules is in the build, beside the client's build and the batch.
func TestTheRulesAreInTheBuild(t *testing.T) {
	o := options("http://127.0.0.1:1", "")
	_, c := driver(t, o)
	e, err := client.NewEmbedder(o.Client, 1024, client.DefaultBatch)
	if err != nil {
		t.Fatal(err)
	}
	// "1" is the version of the rules now; a change of them changes it here too.
	made, err := json.Marshal([]any{"1", e.Info().Build, client.DefaultBatch})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(made)
	want := "embed-openai-1-" + hex.EncodeToString(sum[:8]) + "/" + bgeM3Space
	if got := capabilities(t, c).GetBuild(); got != want {
		t.Errorf("build %s, want %s", got, want)
	}
}

// A tokenizer that fails on every count fails the call: no text is blamed for it.
func TestABrokenTokenizer(t *testing.T) {
	for _, b := range []modeltest.Behaviour{modeltest.Broken, modeltest.Garbage, modeltest.Dies} {
		s := newStand(t, 0)
		broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/tokenize" {
				body, _ := json.Marshal(map[string]any{"content": modeltest.Mark(b, ""), "add_special": true})
				r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
			}
			s.stand.ServeHTTP(w, r)
		}))
		t.Cleanup(broken.Close)
		o := options(broken.URL, cardOf(t, nil))
		o.Limits = embed.DefaultLimits()
		o.Limits.TextTokens = 20
		_, c := driver(t, o)
		if res, err := call(t, c, "one", "two"); reasonOf(err) != embed.ReasonKilled || res != nil {
			t.Errorf("%s: %v %v", b, res, err)
		}
	}
}

// Tokens are counted only where a limit of them is set; a text over it is bound in its item and the others have vectors. With no
// limit the server's own refusal of a long text is bound too.
func TestLongTexts(t *testing.T) {
	long := strings.Repeat("word ", 40)
	check := func(t *testing.T, c conformance.Client) {
		t.Helper()
		res, err := call(t, c, "short", long, "also short")
		if err != nil {
			t.Fatal(err)
		}
		items := res.GetItems()
		if items[1].GetRefused() != embed.ReasonBound || items[0].GetVector() == nil || items[2].GetVector() == nil {
			t.Errorf("%v %v %v", items[0].GetRefused(), items[1].GetRefused(), items[2].GetRefused())
		}
	}
	t.Run("counted", func(t *testing.T) {
		s := newStand(t, 0)
		o := options(s.url, cardOf(t, nil))
		o.Limits = embed.DefaultLimits()
		o.Limits.TextTokens = 20
		_, c := driver(t, o)
		check(t, c)
		if n := s.requests("/tokenize"); n != 3 {
			t.Errorf("%d counts", n)
		}
		if capabilities(t, c).GetLimits().GetTextTokens() != 20 {
			t.Error("the limit is not told")
		}
	})
	t.Run("by the server", func(t *testing.T) {
		s := newStand(t, 0)
		s.stand.BatchBytes = 100
		_, c := driver(t, options(s.url, cardOf(t, nil)))
		check(t, c)
		if n := s.requests("/tokenize"); n != 0 {
			t.Errorf("%d counts with no limit of tokens", n)
		}
	})
}

// The batch is the texts of one request to the server.
func TestServerBatch(t *testing.T) {
	s := newStand(t, 0)
	o := options(s.url, cardOf(t, nil))
	o.ServerBatch = 2
	_, c := driver(t, o)
	if _, err := call(t, c, "1", "2", "3", "4", "5"); err != nil {
		t.Fatal(err)
	}
	var sizes []int
	for _, r := range s.stand.Since(1) {
		sizes = append(sizes, len(r.Parts))
	}
	if !slices.Equal(sizes, []int{2, 2, 1}) {
		t.Errorf("%v", sizes)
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
		_, c := driver(t, options(url, cardOf(t, nil)))
		if _, err := call(t, c, "a text"); reasonOf(err) != embed.ReasonEngine {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Neither a refusal nor a log holds a text, a vector, the token or what the server said.
func TestNothingLeaks(t *testing.T) {
	const text, token = "s3cret-mark-77", "t0ken-mark-88"
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&syncWriter{b: &logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	file := write(t, []byte(token))
	for _, b := range []modeltest.Behaviour{
		modeltest.Broken, modeltest.Rejected, modeltest.Loading, modeltest.NoKey, modeltest.Garbage, modeltest.ShortVector,
		modeltest.NotSupported, modeltest.TooLongBatch,
	} {
		for _, limit := range []uint32{0, 100} {
			s := newStand(t, 0)
			o := options(s.url, cardOf(t, nil))
			o.Client.Logger, o.Client.TokenFile = log, file
			o.Limits = embed.DefaultLimits()
			o.Limits.TextTokens = limit
			_, c := driver(t, o)
			sent := text + " " + modeltest.Mark(b, "")
			res, err := call(t, c, sent)
			// The stand-in's vectors of what it was asked: none of their numbers is in the log.
			for _, v := range [][]float32{modeltest.Vector("d: " + sent), modeltest.Vector("first fixed text")} {
				if n := strconv.FormatFloat(float64(v[0]), 'g', -1, 32); strings.Contains(logs.String(), n) {
					t.Errorf("%s: a number of a vector is in the log", b)
				}
			}
			said := logs.String()
			if err != nil {
				said += err.Error()
			} else {
				said += res.String()
			}
			for _, w := range []string{text, token, "standin", "too large to process", "increase the physical"} {
				if strings.Contains(said, w) {
					t.Errorf("%s, limit %d: %q is in the log or the refusal", b, limit, w)
				}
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
