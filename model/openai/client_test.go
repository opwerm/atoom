package openai_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"atoom.id/model"
	"atoom.id/model/modeltest"
	"atoom.id/model/openai"
)

type syncWriter struct {
	mu sync.Mutex
	b  *strings.Builder
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func options(address string) openai.Options {
	return openai.Options{
		Address: address, Model: "m", EngineVersion: "1", Service: "test", Reach: model.ReachNetwork,
		AllowPlainHTTP: true, Logger: slog.New(slog.DiscardHandler),
	}
}

func task() *model.Task {
	return &model.Task{
		Instructions: "describe", Version: "v1", MaxOutputTokens: 10, AllowedReach: model.ReachHosted,
		Inputs: []model.Input{{Text: "a text"}},
	}
}

func ask(t *testing.T, d driver) (*model.Result, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	return d.do(ctx, task())
}

const answer = `{"choices":[{"finish_reason":"stop","message":{"content":"fine"}}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`

// server answers every request with what f writes, and counts them.
func server(t *testing.T, f func(w http.ResponseWriter, r *http.Request)) (string, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		f(w, r)
	}))
	t.Cleanup(s.Close)
	return s.URL, &n
}

func TestTheRequestOfTheShape(t *testing.T) {
	var body []byte
	var path, auth string
	url, _ := server(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		path, auth = r.URL.Path, r.Header.Get("Authorization")
		_, _ = io.WriteString(w, answer)
	})
	o := options(url + "/prefix/v1/")
	o.Thinking, o.Temperature = openai.ThinkingOff, 0.5
	o.Token = func(context.Context) (string, error) { return "secret", nil }
	q := task()
	q.Instructions, q.Schema = "", `{ "type": "string" }`
	if _, err := newDriver(t, o).do(t.Context(), q); err == nil {
		t.Fatal("an answer that is no JSON passed a schema")
	}
	if path != "/prefix/v1/chat/completions" || auth != "Bearer secret" {
		t.Fatalf("path %q, authorization %q", path, auth)
	}
	want := `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"a text"}]}],"max_tokens":10,"temperature":0.5,` +
		`"response_format":{"type":"json_schema","json_schema":{"name":"answer","strict":true,"schema":{"type":"string"}}},` +
		`"chat_template_kwargs":{"enable_thinking":false}}`
	var got bytes.Buffer
	if err := json.Compact(&got, body); err != nil || got.String() != want {
		t.Fatalf("the body\n%s\nwant\n%s", body, want)
	}
}

func TestOutcomesOfStatusesTheStandInDoesNotHave(t *testing.T) {
	var status atomic.Int32
	var body, retry atomic.Value
	body.Store("")
	retry.Store("")
	url, n := server(t, func(w http.ResponseWriter, _ *http.Request) {
		if h := retry.Load().(string); h != "" {
			w.Header().Set("Retry-After", h)
		}
		w.WriteHeader(int(status.Load()))
		_, _ = io.WriteString(w, body.Load().(string))
	})
	d := newDriver(t, options(url))
	for _, tc := range []struct {
		status int32
		body   string
		reason string
	}{
		{400, `{"error":{"code":"context_length_exceeded","type":"invalid_request_error"}}`, "bound"},
		{400, `{"error":{"code":400,"type":"invalid_request_error"}}`, "killed"},
		{400, `not json`, "killed"},
		{400, `{"error":{"code":400,"type":"BadRequestError","param":"input_tokens"}}`, "bound"},
		{400, `{"error":{"code":400,"type":"BadRequestError","param":"input_text"}}`, "bound"},
		{400, `{"error":{"code":400,"type":"BadRequestError","param":"max_tokens"}}`, "killed"},
		{400, `{"error":{"code":400,"type":"BadRequestError","param":null}}`, "killed"},
		{500, `{"error":{"code":500,"type":"server_error","message":"JSON schema error"}}`, "killed"},
		{408, ``, "slow"},
		// For the chat call a 501 says nothing that is known; the endpoints of texts deny it.
		{501, ``, "killed"},
		{502, ``, "engine"},
		{503, ``, "engine"},
		{504, ``, "engine"},
		{201, answer, "killed"},
		{200, `{"choices":[]}`, "killed"},
		{200, `{"choices":[{"finish_reason":"tool_calls","message":{}}]}`, "killed"},
		{200, `{"choices":[{"message":{"content":"x"}}]}`, "killed"},
		{200, `{"choices":[{"finish_reason":"stop","message":{"content":"x"}},{"finish_reason":"stop","message":{"content":"y"}}]}`, "killed"},
	} {
		status.Store(tc.status)
		body.Store(tc.body)
		before := n.Load()
		_, err := ask(t, d)
		if _, got := model.Classify(err); got != tc.reason {
			t.Errorf("%d %s: %q, want %q", tc.status, tc.body, got, tc.reason)
		}
		if n.Load() != before+1 {
			t.Errorf("%d %s: %d requests", tc.status, tc.body, n.Load()-before)
		}
	}
	status.Store(429)
	retry.Store(time.Now().Add(time.Hour).UTC().Format(http.TimeFormat))
	_, err := ask(t, d)
	a, ok := model.AttemptOf(err)
	if !ok || a.RetryAfter < 3500*time.Second || a.RetryAfter > time.Hour {
		t.Errorf("Retry-After as a date: %+v", a)
	}
}

func TestABadCountIsNotKnown(t *testing.T) {
	url, _ := server(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}],"usage":{"prompt_tokens":-1,"completion_tokens":1}}`)
	})
	res, err := ask(t, newDriver(t, options(url)))
	if err != nil {
		t.Fatal(err)
	}
	if u := res.Usage; u.InputTokens != nil || u.OutputTokens != nil {
		t.Fatalf("usage %+v", u)
	}
}

// A server that dies in the middle of a request fails that call with killed, and the next call, which it never gets, with engine.
func TestAServerThatDies(t *testing.T) {
	stand := modeltest.New()
	address, stop, err := stand.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	d := newDriver(t, options(address))
	q := task()
	q.Inputs = []model.Input{{Text: modeltest.Mark(modeltest.Dies, "")}}
	_, err = d.do(t.Context(), q)
	stop()
	if _, reason := model.Classify(err); reason != "killed" || stand.Count() != 1 {
		t.Fatalf("a server that dies: %v, %d requests", err, stand.Count())
	}
	_, err = ask(t, d)
	if _, reason := model.Classify(err); reason != "engine" {
		t.Fatalf("the next call: %v", err)
	}
}

// A request that never left has no attempt: nothing can be billed.
func TestAServerThatIsNotThereAndATokenThatIsGone(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := "http://" + l.Addr().String()
	_ = l.Close()
	_, err = ask(t, newDriver(t, options(address)))
	if _, reason := model.Classify(err); reason != "engine" {
		t.Fatalf("no server: %v", err)
	}
	if a, ok := model.AttemptOf(err); ok {
		t.Fatalf("an attempt %+v though nothing was sent", a)
	}

	url, n := server(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, answer) })
	o := options(url)
	o.TokenFile = tokenFile(t)
	d := newDriver(t, o)
	if _, err := ask(t, d); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(o.TokenFile); err != nil {
		t.Fatal(err)
	}
	_, err = ask(t, d)
	if _, reason := model.Classify(err); reason != "denied" || n.Load() != 1 {
		t.Fatalf("no token: %v, %d requests", err, n.Load())
	}
}

// A source of tokens in code may be a service that is away, and a wall time that passed before the request left is not the
// input's: both are engine. The client is asked without the gate, which answers an ended call with no reason.
func TestNothingSentIsEngine(t *testing.T) {
	for name, source := range map[string]func(context.Context) (string, error){
		"the token source fails": func(context.Context) (string, error) { return "", errors.New("away") },
		"the wall time is over":  func(ctx context.Context) (string, error) { <-ctx.Done(); return "t", nil },
	} {
		url, n := server(t, func(http.ResponseWriter, *http.Request) {})
		o := options(url)
		o.Token = source
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		_, err := newDriver(t, o).client.Ask(ctx, &model.Question{Task: *task(), Parts: []model.Part{{Text: "a text"}}})
		cancel()
		if _, reason := model.Classify(err); reason != "engine" || n.Load() != 0 {
			t.Errorf("%s: %v, %d requests", name, err, n.Load())
		}
	}
}

func TestSettings(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*openai.Options)
		ok     bool
	}{
		"good":                {func(*openai.Options) {}, true},
		"a unix socket":       {func(o *openai.Options) { o.Address, o.Reach = "unix:/run/x.sock", model.ReachMachine }, true},
		"machine on loopback": {func(o *openai.Options) { o.Address, o.Reach = "http://[::1]:8080", model.ReachMachine }, true},
		"machine elsewhere": {func(o *openai.Options) {
			o.Address, o.Reach = "http://model.example:8080", model.ReachMachine
		}, false},
		"machine, a name": {func(o *openai.Options) {
			o.Address, o.Reach = "https://127.0.0.1.example", model.ReachMachine
		}, false},
		"plain http elsewhere": {func(o *openai.Options) { o.Address, o.AllowPlainHTTP = "http://model.example", false }, false},
		"plain http loopback":  {func(o *openai.Options) { o.Address, o.AllowPlainHTTP = "http://localhost:1", false }, true},
		"https elsewhere":      {func(o *openai.Options) { o.Address, o.AllowPlainHTTP = "https://model.example", false }, true},
		"a password":           {func(o *openai.Options) { o.Address = "https://u:p@model.example" }, false},
		"a query":              {func(o *openai.Options) { o.Address = "https://model.example?key=x" }, false},
		"another scheme":       {func(o *openai.Options) { o.Address = "ftp://model.example" }, false},
		"no address":           {func(o *openai.Options) { o.Address = "" }, false},
		"no model":             {func(o *openai.Options) { o.Model = "" }, false},
		"no engine version":    {func(o *openai.Options) { o.EngineVersion = "" }, false},
		"no service":           {func(o *openai.Options) { o.Service = "" }, false},
		"no reach":             {func(o *openai.Options) { o.Reach = 0 }, false},
		"hosted, no region":    {func(o *openai.Options) { o.Reach = model.ReachHosted }, false},
		"thinking":             {func(o *openai.Options) { o.Thinking = "yes" }, false},
		"temperature":          {func(o *openai.Options) { o.Temperature = 3 }, false},
		"a price":              {func(o *openai.Options) { o.Price = &model.Price{Currency: "euro"} }, false},
		"no token file":        {func(o *openai.Options) { o.TokenFile = "/does/not/exist" }, false},
		"a large answer_bytes": {func(o *openai.Options) { o.Limits = openai.DefaultLimits(); o.Limits.AnswerBytes = 4 << 20 }, false},
		"text only":            {func(o *openai.Options) { o.TextOnly = true }, true},
	} {
		o := options("http://127.0.0.1:1")
		c.change(&o)
		_, err := openai.New(o)
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "u:p") {
			t.Errorf("%s: the error quotes the address", name)
		}
	}
}

func TestTheBuildFollowsWhatCanChangeAnAnswer(t *testing.T) {
	build := func(change func(*openai.Options)) string {
		o := options("http://127.0.0.1:1")
		change(&o)
		return newDriver(t, o).client.Info().Build
	}
	same := build(func(*openai.Options) {})
	if build(func(o *openai.Options) { o.Address = "http://127.0.0.1:2"; o.Service = "other" }) != same {
		t.Error("the address changes the build")
	}
	for name, change := range map[string]func(*openai.Options){
		"model":     func(o *openai.Options) { o.Model = "n" },
		"version":   func(o *openai.Options) { o.ModelVersion = "2" },
		"engine":    func(o *openai.Options) { o.EngineVersion = "2" },
		"thinking":  func(o *openai.Options) { o.Thinking = openai.ThinkingOn },
		"heat":      func(o *openai.Options) { o.Temperature = 1 },
		"shrinking": func(o *openai.Options) { o.ServerShrinking = "image-max-tokens=1024" },
		"side":      func(o *openai.Options) { o.Limits = openai.DefaultLimits(); o.Limits.SendPixelsSide = 100 },
	} {
		if build(change) == same {
			t.Errorf("%s does not change the build", name)
		}
	}
}
