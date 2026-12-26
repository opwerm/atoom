package openai_test

// What the driver does with a model, seen through the port, with a stand-in for the model server. A test tells the stand-in what to
// do through the hints, which reach the model as material.

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	"atoom.id/describe"
	"atoom.id/describe/conformance"
	describev1alpha1 "atoom.id/describe/gen/atoom/describe/v1alpha1"
	"atoom.id/describe/openai"
	"atoom.id/model"
	"atoom.id/model/modeltest"
	client "atoom.id/model/openai"
)

type logs struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type stand struct {
	stand   *modeltest.Server
	address string
	log     logs
}

func newStand(t *testing.T) *stand {
	t.Helper()
	s := &stand{stand: modeltest.New()}
	address, stop, err := s.stand.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	s.address = address
	return s
}

func (s *stand) options() openai.Options {
	l := openai.DefaultLimits()
	l.PictureBytes, l.PicturePixels, l.SendPixelsSide, l.WallMs = 1<<20, 4<<20, 512, 1500
	return openai.Options{Client: client.Options{
		Address: s.address, Model: "stand-model", ModelVersion: "v1", EngineVersion: "1", Service: "test", Reach: model.ReachMachine,
		Limits: l, Price: &model.Price{Currency: "EUR", InputPerMillionMicros: 3_000_000, OutputPerMillionMicros: 5_000_000},
		Logger: slog.New(slog.NewTextHandler(&s.log, nil)),
	}}
}

func serve(t *testing.T, o openai.Options) conformance.Client {
	t.Helper()
	d, err := openai.New(o)
	if err != nil {
		t.Fatal(err)
	}
	c, stop := conformance.InProcess(d.Handler())
	t.Cleanup(stop)
	return c
}

func picture() []byte {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, 8, 8))); err != nil {
		panic(err)
	}
	return b.Bytes()
}

func ask(t *testing.T, c conformance.Client, change func(*describev1alpha1.Source)) (*describev1alpha1.DescribeResponse, error) {
	t.Helper()
	data := picture()
	src := &describev1alpha1.Source{
		Size: uint64(len(data)), MediaType: "image/png", AllowedReach: describev1alpha1.Reach_REACH_MACHINE,
	}
	if change != nil {
		change(src)
	}
	return describe.Send(t.Context(), c, src, bytes.NewReader(data))
}

// told asks with hints that tell the stand-in what to answer.
func told(t *testing.T, c conformance.Client, b modeltest.Behaviour, content string) (*describev1alpha1.DescribeResponse, error) {
	t.Helper()
	return ask(t, c, func(s *describev1alpha1.Source) { s.Hints = modeltest.Mark(b, content) })
}

// Each ending and each error of the model server has one outcome of the port, with what was spent, and nothing of the request in
// the error or the log.
func TestEachEndingHasItsOutcome(t *testing.T) {
	s := newStand(t)
	o := s.options()
	o.DescriptionBytes = 64
	c := serve(t, o)
	for name, tc := range map[string]struct {
		behaviour modeltest.Behaviour
		content   string
		reason    string
		code      connect.Code
	}{
		"cut":            {modeltest.Cut, "half a descr", describe.ReasonCut, connect.CodeFailedPrecondition},
		"cut thinking":   {modeltest.CutThinking, "", describe.ReasonCut, connect.CodeFailedPrecondition},
		"filtered":       {modeltest.Filtered, "", describe.ReasonDeclined, connect.CodeFailedPrecondition},
		"refused":        {modeltest.Refused, "", describe.ReasonDeclined, connect.CodeFailedPrecondition},
		"spaces":         {modeltest.OK, "  ", describe.ReasonUnfit, connect.CodeAborted},
		"unknown ending": {modeltest.UnknownStop, "", describe.ReasonKilled, connect.CodeAborted},
		"too long":       {modeltest.OK, strings.Repeat("a", 65), describe.ReasonBound, connect.CodeFailedPrecondition},
		"429":            {modeltest.BusyRetry, "", describe.ReasonQuota, connect.CodeResourceExhausted},
		"401":            {modeltest.NoKey, "", describe.ReasonDenied, connect.CodePermissionDenied},
		"context":        {modeltest.TooLong, "", describe.ReasonBound, connect.CodeFailedPrecondition},
		"500":            {modeltest.Broken, "", describe.ReasonKilled, connect.CodeAborted},
		"garbage":        {modeltest.Garbage, "", describe.ReasonKilled, connect.CodeAborted},
		"redirect":       {modeltest.Redirect, "", describe.ReasonKilled, connect.CodeAborted},
		"400":            {modeltest.Rejected, "", describe.ReasonKilled, connect.CodeAborted},
		"dies":           {modeltest.Dies, "", describe.ReasonKilled, connect.CodeAborted},
		"broken off":     {modeltest.BrokenOff, "", describe.ReasonKilled, connect.CodeAborted},
		"502":            {modeltest.BadGateway, "", describe.ReasonEngine, connect.CodeUnavailable},
		"503":            {modeltest.Loading, "", describe.ReasonEngine, connect.CodeUnavailable},
		"504":            {modeltest.NoAnswer, "", describe.ReasonEngine, connect.CodeUnavailable},
		"stall":          {modeltest.Stall, "", describe.ReasonSlow, connect.CodeDeadlineExceeded},
	} {
		before := s.stand.Count()
		_, err := told(t, c, tc.behaviour, tc.content)
		_, reason := describe.Classify(err)
		if reason != tc.reason || connect.CodeOf(err) != tc.code {
			t.Errorf("%s: %v, want %s", name, err, tc.reason)
			continue
		}
		attempt, ok := describe.AttemptOf(err)
		if !ok || attempt.GetBuild() == "" || attempt.GetEngine().GetModel() == "" {
			t.Errorf("%s: attempt %v", name, attempt)
		}
		if tc.behaviour == modeltest.BusyRetry && attempt.GetRetryAfterMs() != modeltest.RetryAfterSeconds*1000 {
			t.Errorf("%s: retry_after_ms %d", name, attempt.GetRetryAfterMs())
		}
		if strings.Contains(err.Error(), "standin") {
			t.Errorf("%s: the error repeats the request: %v", name, err)
		}
		if field, _ := refusal.FieldPath(err); field != "" {
			t.Errorf("%s: a field path %q", name, field)
		}
		if n := s.stand.Count() - before; n != 1 {
			t.Errorf("%s: %d requests", name, n)
		}
	}
	if s.stand.Redirected() != 0 {
		t.Error("a redirect was followed")
	}
	for _, word := range []string{"[[standin", "half a descr"} {
		if strings.Contains(s.log.String(), word) {
			t.Errorf("the log holds %q", word)
		}
	}
}

// The request: the tested photo text as instructions, the picture, and the hints after it as material, never as instructions.
func TestTheQuestionOfADescription(t *testing.T) {
	s := newStand(t)
	c := serve(t, s.options())
	res, err := told(t, c, modeltest.OK, "A red bicycle.")
	if err != nil {
		t.Fatal(err)
	}
	if res.GetDescription() != "A red bicycle." || res.GetTextSeen() != "" || !res.GetHintsGiven() || res.GetLanguage() != "en" {
		t.Errorf("answer %v", res)
	}
	if u := res.GetUsage(); u.GetInputTokens() != modeltest.InputTokens || u.GetCostMicros() != 400 || u.GetCurrency() != "EUR" {
		t.Errorf("usage %v", u)
	}
	seen := s.stand.Since(0)[0]
	if len(seen.System) != 1 || !strings.HasPrefix(seen.System[0], "Describe this photo in 2-3 plain English sentences") ||
		!strings.Contains(seen.System[0], "Use a fact only for what the picture shows") || strings.Contains(seen.System[0], "standin") {
		t.Errorf("instructions %q", seen.System)
	}
	if len(seen.Parts) != 2 || seen.Parts[0].MediaType != "image/png" || !strings.HasPrefix(seen.Parts[1].Text, "Facts from the host") {
		t.Errorf("material %d parts", len(seen.Parts))
	}
	if seen.Schema != "" || seen.Tools {
		t.Errorf("schema %q, tools %v", seen.Schema, seen.Tools)
	}
	if _, err := ask(t, c, nil); err != nil {
		t.Fatal(err)
	}
	if plain := s.stand.Since(1)[0]; strings.Contains(plain.System[0], "facts") || len(plain.Parts) != 1 {
		t.Errorf("with no hints: %q", plain.System)
	}
	caps, err := c.Capabilities(t.Context(), connect.NewRequest(&describev1alpha1.CapabilitiesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	m := caps.Msg
	if m.GetInstructionsTested() || m.GetEngine().GetInstructions() != "describe-1-text" || m.GetEngine().GetModel() != "stand-model@v1" ||
		!strings.HasPrefix(m.GetBuild(), "describe-openai-1-") || m.GetBuild() != res.GetBuild() {
		t.Errorf("capabilities %v", m)
	}
	// A language of the same primary language is served; another is not, and nothing is sent.
	before := s.stand.Count()
	if _, err := ask(t, c, func(src *describev1alpha1.Source) { src.Language = "en-GB" }); err != nil {
		t.Errorf("en-GB: %v", err)
	}
	_, err = ask(t, c, func(src *describev1alpha1.Source) { src.Language = "nl" })
	if _, reason := describe.Classify(err); reason != describe.ReasonKind || s.stand.Count() != before+1 {
		t.Errorf("nl: %v", err)
	}
}

// Two questions: the second has the scan text and the picture alone, and what both spent is counted.
func TestTextAndScan(t *testing.T) {
	s := newStand(t)
	o := s.options()
	o.Ask, o.TextSeenBytes = openai.AskTextAndScan, 8
	c := serve(t, o)
	res, err := told(t, c, modeltest.OK, "A sign that says open.")
	if err != nil {
		t.Fatal(err)
	}
	// The second question has no hints, so the stand-in gives it its own answer, which is cut at text_seen_bytes.
	if res.GetTextSeen() != "a stand-" || !res.GetTextSeenCut() || res.GetUsage().GetInputTokens() != 2*modeltest.InputTokens {
		t.Errorf("answer %v", res)
	}
	got := s.stand.Since(0)
	if len(got) != 2 || len(got[1].Parts) != 1 || !strings.HasPrefix(got[1].System[0], "Write down all text on this page exactly") {
		t.Fatalf("%d requests", len(got))
	}
}

// The second question never leaves: whose fault it is depends on why, and what the first one spent is told either way.
func TestASecondQuestionThatNeverLeft(t *testing.T) {
	for name, tc := range map[string]struct {
		before func(context.Context, *httptest.Server) // runs before the second question is sent
		reason string
		code   connect.Code
	}{
		"the wall time is over": {func(ctx context.Context, _ *httptest.Server) { <-ctx.Done() }, describe.ReasonSlow, connect.CodeDeadlineExceeded},
		"the server is away":    {func(_ context.Context, srv *httptest.Server) { srv.Close() }, describe.ReasonEngine, connect.CodeUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStand(t)
			srv := httptest.NewServer(s.stand)
			t.Cleanup(srv.Close)
			o := s.options()
			o.Client.Address, o.Ask = srv.URL, openai.AskTextAndScan
			// The token is asked for before each question, so this is the place between the two.
			questions := 0
			o.Client.Token = func(ctx context.Context) (string, error) {
				if questions++; questions == 2 {
					tc.before(ctx, srv)
				}
				return "t", nil
			}
			_, err := told(t, serve(t, o), modeltest.OK, "A sign.")
			if _, reason := describe.Classify(err); reason != tc.reason || connect.CodeOf(err) != tc.code || s.stand.Count() != 1 {
				t.Fatalf("%v, %d requests, want %s", err, s.stand.Count(), tc.reason)
			}
			if a, ok := describe.AttemptOf(err); !ok || a.GetUsage().GetInputTokens() != modeltest.InputTokens {
				t.Errorf("attempt %v", a)
			}
		})
	}
}

// One question with a schema, and its two fields; an answer that has not the form is unfit.
func TestFields(t *testing.T) {
	s := newStand(t)
	o := s.options()
	o.Ask = openai.AskFields
	c := serve(t, o)
	res, err := told(t, c, modeltest.OK, `{"description":"A sign.","text_seen":"OPEN"}`)
	if err != nil || res.GetDescription() != "A sign." || res.GetTextSeen() != "OPEN" || res.GetTextSeenCut() {
		t.Fatalf("%v %v", res, err)
	}
	if seen := s.stand.Since(0)[0]; !strings.Contains(seen.Schema, "text_seen") {
		t.Errorf("schema %q", seen.Schema)
	}
	res, err = told(t, c, modeltest.OK, `{"description":"A wall.","text_seen":"NONE"}`)
	if err != nil || res.GetTextSeen() != "" {
		t.Errorf("NONE: %v %v", res, err)
	}
	for name, content := range map[string]string{
		"no JSON": "A sign.", "a field more": `{"description":"a","text_seen":"","x":1}`, "a field less": `{"description":"a"}`,
		"an empty description": `{"description":" ","text_seen":"a"}`,
	} {
		_, err := told(t, c, modeltest.OK, content)
		if _, reason := describe.Classify(err); reason != describe.ReasonUnfit {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The installer's own words: the version is the file's digest, the languages are the file's, and a bad file stops the start.
func TestAnInstructionsFile(t *testing.T) {
	write := func(body string) string {
		p := filepath.Join(t.TempDir(), "instructions.json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	s := newStand(t)
	o := s.options()
	o.InstructionsFile = write(`{"languages":["nl","ru"],"describe":"Describe in {language}.","hints":"Facts follow."}`)
	c := serve(t, o)
	res, err := ask(t, c, func(src *describev1alpha1.Source) { src.Language, src.Hints = "ru", "a yard" })
	if err != nil {
		t.Fatal(err)
	}
	if res.GetLanguage() != "ru" || !strings.HasPrefix(res.GetEngine().GetInstructions(), "file-sha256:") {
		t.Errorf("answer %v", res)
	}
	if got := s.stand.Since(0)[0].System[0]; got != "Describe in ru.\nFacts follow." {
		t.Errorf("instructions %q", got)
	}
	for name, body := range map[string]string{
		"no languages": `{"describe":"x"}`, "no text": `{"languages":["en"]}`, "an unknown field": `{"languages":["en"],"describe":"x","schema":{}}`,
		"two languages and no place": `{"languages":["en","nl"],"describe":"x"}`, "no tag": `{"languages":["English language"],"describe":"x"}`,
		"two objects": `{"languages":["en"],"describe":"x"}{}`, "not JSON": "Describe.", "too large": strings.Repeat(" ", 17<<10),
	} {
		o.InstructionsFile = write(body)
		if _, err := openai.New(o); err == nil {
			t.Errorf("%s: started", name)
		}
	}
}

func TestSettings(t *testing.T) {
	s := newStand(t)
	for name, change := range map[string]func(*openai.Options){
		"no model":           func(o *openai.Options) { o.Client.Model = "" },
		"no reach":           func(o *openai.Options) { o.Client.Reach = 0 },
		"text only":          func(o *openai.Options) { o.Client.TextOnly = true },
		"an unknown way":     func(o *openai.Options) { o.Ask = "both" },
		"a far server":       func(o *openai.Options) { o.Client.Address = "https://model.example" },
		"a huge description": func(o *openai.Options) { o.DescriptionBytes = 2 << 20 },
		"no such file":       func(o *openai.Options) { o.InstructionsFile = "/nonexistent/instructions.json" },
		"wall over a day":    func(o *openai.Options) { o.Client.Limits.WallMs = uint64(48 * time.Hour / time.Millisecond) },
	} {
		o := s.options()
		change(&o)
		if _, err := openai.New(o); err == nil {
			t.Errorf("%s: started", name)
		}
	}
}

// Instructions of the size a file may have leave room for the picture and its hints; a text that grows past the bound with a
// language stops the start.
func TestLongInstructions(t *testing.T) {
	write := func(body string) string {
		p := filepath.Join(t.TempDir(), "instructions.json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	s := newStand(t)
	for _, ask2 := range []string{openai.AskText, openai.AskFields} {
		o := s.options()
		o.Ask = ask2
		o.InstructionsFile = write(`{"languages":["en"],"describe":"` + strings.Repeat("d", 8<<10) + `","hints":"` +
			strings.Repeat("h", 7<<10) + `"}`)
		content := "A sign."
		if ask2 == openai.AskFields {
			content = `{"description":"A sign.","text_seen":""}`
		}
		hints := modeltest.Mark(modeltest.OK, content)
		hints += strings.Repeat(" ", describe.MaxHintsBytes-len(hints))
		if _, err := ask(t, serve(t, o), func(src *describev1alpha1.Source) { src.Hints = hints }); err != nil {
			t.Errorf("%s: %v", ask2, err)
		}
	}
	o := s.options()
	o.InstructionsFile = write(`{"languages":["en","nl-` + strings.Repeat("abcdefgh-", 100) + `x"],"describe":"` +
		strings.Repeat("{language}", 200) + `"}`)
	if _, err := openai.New(o); err == nil {
		t.Error("started")
	}
}

// A long text_seen is cut and marked, however long the model made it: as a scan of a second question, and as a field.
func TestALongTextSeenIsCut(t *testing.T) {
	long := strings.Repeat("word ", 2000)
	for _, way := range []string{openai.AskTextAndScan, openai.AskFields} {
		content := long
		if way == openai.AskFields {
			content = `{"description":"A wall of words.","text_seen":"` + long + `"}`
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
			answer := content
			if way == openai.AskTextAndScan && !bytes.Contains(body, []byte("Write down all text")) {
				answer = "A wall of words."
			}
			_ = json.NewEncoder(w).Encode(map[string]any{ //nolint:errchkjson // a test
				"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"content": answer}}},
			})
		}))
		t.Cleanup(srv.Close)
		o := newStand(t).options()
		o.Client.Address, o.Ask, o.DescriptionBytes, o.TextSeenBytes = srv.URL, way, 64, 16
		res, err := ask(t, serve(t, o), nil)
		if err != nil || !res.GetTextSeenCut() || res.GetTextSeen() != "word word word w" || res.GetDescription() != "A wall of words." {
			t.Errorf("%s: %v %v", way, res, err)
		}
	}
}
