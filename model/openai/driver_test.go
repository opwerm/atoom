package openai_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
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
	"atoom.id/model/conformance"
	"atoom.id/model/conformance/standin"
	modelv1alpha1 "atoom.id/model/gen/atoom/model/v1alpha1"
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
		Address: address, Model: "m", EngineVersion: "1", Service: "test", Reach: modelv1alpha1.Reach_REACH_NETWORK,
		AllowPlainHTTP: true, Logger: discard(),
	}
}

func client(t *testing.T, o openai.Options) conformance.Client {
	t.Helper()
	d, err := openai.New(o)
	if err != nil {
		t.Fatal(err)
	}
	c, stop := conformance.InProcess(d.Handler())
	t.Cleanup(stop)
	return c
}

func ask(t *testing.T, c conformance.Client) (*modelv1alpha1.GenerateResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	q := model.NewRequest("describe", "v1", 10, modelv1alpha1.Reach_REACH_HOSTED).Text("a text")
	return model.Send(ctx, c, q)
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
	c := client(t, o)
	q := model.NewRequest("", "v1", 10, modelv1alpha1.Reach_REACH_HOSTED).Text("a text")
	q.Task.AnswerSchema = `{ "type": "string" }`
	if _, err := model.Send(t.Context(), c, q); err == nil {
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
	c := client(t, options(url))
	for _, tc := range []struct {
		status int32
		body   string
		reason string
	}{
		{400, `{"error":{"code":"context_length_exceeded","type":"invalid_request_error"}}`, "bound"},
		{400, `{"error":{"code":400,"type":"invalid_request_error"}}`, "engine"},
		{400, `not json`, "engine"},
		{400, `{"error":{"code":400,"type":"BadRequestError","param":"input_tokens"}}`, "bound"},
		{400, `{"error":{"code":400,"type":"BadRequestError","param":"input_text"}}`, "bound"},
		{400, `{"error":{"code":400,"type":"BadRequestError","param":"max_tokens"}}`, "engine"},
		{400, `{"error":{"code":400,"type":"BadRequestError","param":null}}`, "engine"},
		{500, `{"error":{"code":500,"type":"server_error","message":"JSON schema error"}}`, "engine"},
		{408, ``, "slow"},
		{502, ``, "engine"},
		{504, ``, "engine"},
		{201, answer, "engine"},
		{200, `{"choices":[]}`, "engine"},
		{200, `{"choices":[{"finish_reason":"tool_calls","message":{}}]}`, "engine"},
		{200, `{"choices":[{"message":{"content":"x"}}]}`, "engine"},
		{200, `{"choices":[{"finish_reason":"stop","message":{"content":"x"}},{"finish_reason":"stop","message":{"content":"y"}}]}`, "engine"},
	} {
		status.Store(tc.status)
		body.Store(tc.body)
		before := n.Load()
		_, err := ask(t, c)
		if _, got := model.Classify(err); got != tc.reason {
			t.Errorf("%d %s: %q, want %q", tc.status, tc.body, got, tc.reason)
		}
		if n.Load() != before+1 {
			t.Errorf("%d %s: %d requests", tc.status, tc.body, n.Load()-before)
		}
	}
	status.Store(429)
	retry.Store(time.Now().Add(time.Hour).UTC().Format(http.TimeFormat))
	_, err := ask(t, c)
	a, ok := model.AttemptOf(err)
	if !ok || a.GetRetryAfterMs() < 3_500_000 || a.GetRetryAfterMs() > 3_600_000 {
		t.Errorf("Retry-After as a date: %v", a)
	}
}

func TestABadCountIsNotKnown(t *testing.T) {
	url, _ := server(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}],"usage":{"prompt_tokens":-1,"completion_tokens":1}}`)
	})
	res, err := ask(t, client(t, options(url)))
	if err != nil {
		t.Fatal(err)
	}
	if u := res.GetUsage(); u.InputTokens != nil || u.OutputTokens != nil {
		t.Fatalf("usage %v", u)
	}
}

// A request that never left has no Attempt: nothing can be billed.
func TestAServerThatIsNotThereAndATokenThatIsGone(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := "http://" + l.Addr().String()
	_ = l.Close()
	_, err = ask(t, client(t, options(address)))
	if _, reason := model.Classify(err); reason != "engine" {
		t.Fatalf("no server: %v", err)
	}
	if a, ok := model.AttemptOf(err); ok {
		t.Fatalf("an Attempt %v though nothing was sent", a)
	}

	url, n := server(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, answer) })
	o := options(url)
	o.TokenFile = tokenFile(t)
	c := client(t, o)
	if _, err := ask(t, c); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(o.TokenFile); err != nil {
		t.Fatal(err)
	}
	_, err = ask(t, c)
	if _, reason := model.Classify(err); reason != "engine" || n.Load() != 1 {
		t.Fatalf("no token: %v, %d requests", err, n.Load())
	}
}

func TestSettings(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*openai.Options)
		ok     bool
	}{
		"good":                {func(*openai.Options) {}, true},
		"a unix socket":       {func(o *openai.Options) { o.Address, o.Reach = "unix:/run/x.sock", modelv1alpha1.Reach_REACH_MACHINE }, true},
		"machine on loopback": {func(o *openai.Options) { o.Address, o.Reach = "http://[::1]:8080", modelv1alpha1.Reach_REACH_MACHINE }, true},
		"machine elsewhere": {func(o *openai.Options) {
			o.Address, o.Reach = "http://model.example:8080", modelv1alpha1.Reach_REACH_MACHINE
		}, false},
		"machine, a name": {func(o *openai.Options) {
			o.Address, o.Reach = "https://127.0.0.1.example", modelv1alpha1.Reach_REACH_MACHINE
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
		"hosted, no region":    {func(o *openai.Options) { o.Reach = modelv1alpha1.Reach_REACH_HOSTED }, false},
		"thinking":             {func(o *openai.Options) { o.Thinking = "yes" }, false},
		"temperature":          {func(o *openai.Options) { o.Temperature = 3 }, false},
		"a price":              {func(o *openai.Options) { o.Price = &modelv1alpha1.Price{Currency: "euro"} }, false},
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
		res, err := client(t, o).Capabilities(t.Context(), request())
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.GetBuild()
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

// A model that takes no pictures passes what applies to it.
func TestKitTextOnly(t *testing.T) {
	stand := standin.New()
	address, stop, err := stand.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	o := options(address)
	o.TextOnly, o.Limits = true, kitLimits()
	for _, r := range conformance.Run(t.Context(), client(t, o), conformance.Options{Stand: stand, CallTimeout: 10 * time.Second}) {
		if r.Err != nil {
			t.Errorf("%s: %v", r.Name, r.Err)
		}
	}
}
