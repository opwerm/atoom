package model_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"connectrpc.com/connect"

	"atoom.id/model"
	modelv1alpha1 "atoom.id/model/gen/atoom/model/v1alpha1"
	"atoom.id/model/gen/atoom/model/v1alpha1/modelv1alpha1connect"
)

func TestSchema(t *testing.T) {
	for _, s := range []string{
		`{"type":"string","description":"d"}`,
		`{"type":["null","integer"]}`,
		`{"const":1}`,
		`{"enum":["a",null]}`,
		`{"type":"array","items":{"type":"boolean"}}`,
		`{"type":"object","properties":{},"required":[],"additionalProperties":false}`,
	} {
		if _, err := model.ParseSchema(s); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	for _, s := range []string{
		``, `true`, `{"type":"date"}`, `{"type":["string"]}`, `{"type":["null","null"]}`, `{"enum":[]}`, `{"enum":[{}]}`, `{"const":[1]}`,
		`{"type":"string","items":{"type":"string"}}`, `{"type":"string","properties":{}}`, `{"anyOf":[]}`, `{"type":"string"} x`,
		`{"type":"object","properties":{"a":{"type":"string"}},"required":["a","a"],"additionalProperties":false}`,
		`{"type":"object","properties":{},"required":[],"additionalProperties":true}`,
		strings.Repeat(`{"type":"array","items":`, 40) + `{"type":"string"}` + strings.Repeat(`}`, 40),
		strings.Repeat(`[`, 100000),
	} {
		if _, err := model.ParseSchema(s); !errors.Is(err, model.ErrSchema) {
			t.Errorf("%.80s: %v", s, err)
		}
	}
}

func TestAnswer(t *testing.T) {
	schema := func(s string) *model.Schema {
		parsed, err := model.ParseSchema(s)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	for _, c := range []struct {
		schema *model.Schema
		text   string
		cut    bool
		max    uint64
		want   string
		reason string
	}{
		{nil, "a\x00b", false, 10, "ab", ""},
		{nil, "a\U000e0000\U000e0041\U000e007fb\u200e\u200f\u061c", false, 20, "ab\u200e\u200f\u061c", ""},
		{nil, "half", true, 10, "half", ""},
		{nil, "\x00", true, 10, "", "cut"},
		{nil, "  ", false, 10, "", "unfit"},
		{nil, "too long", false, 3, "", "bound"},
		{schema(`{"type":"integer"}`), "1.0", false, 10, "1.0", ""},
		{schema(`{"type":"integer"}`), "1.5", false, 10, "", "unfit"},
		{schema(`{"type":"integer"}`), "1e999999999", false, 20, "", "unfit"},
		{schema(`{"const":12345678901234567890}`), "12345678901234567891", false, 40, "", "unfit"},
		{schema(`{"const":2}`), "2.0", false, 10, "2.0", ""},
		{schema(`{"enum":["<a>"]}`), ` "<a>" `, false, 10, `"<a>"`, ""},
		{schema(`{"type":"string"}`), `"x"`, true, 10, "", "cut"},
		{schema(`{"type":"integer"}`), "1" + strings.Repeat(" ", 59), false, 10, "1", ""},
		{schema(`{"type":"integer"}`), "1" + strings.Repeat(" ", 60), false, 10, "", "bound"},
		{schema(`{"type":["string","null"]}`), `null`, false, 10, "null", ""},
		{schema(`{"type":"array","items":{"type":"number"}}`), "[1, 2]", false, 10, "[1,2]", ""},
		{schema(`{"type":"array","items":{"type":"number"}}`), `[1,"2"]`, false, 10, "", "unfit"},
	} {
		got, reason := model.Answer(c.schema, c.text, c.cut, c.max)
		if got != c.want || reason != c.reason {
			t.Errorf("%q: %q %q, want %q %q", c.text, got, reason, c.want, c.reason)
		}
	}
}

// An integer is judged on its digits.
func TestIntegers(t *testing.T) {
	s, err := model.ParseSchema(`{"type":"integer"}`)
	if err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string]bool{
		"0": true, "-7": true, "1.0": true, "-1.00": true, "1e3": true, "1E+3": true, "1.5e1": true, "100e-2": true, "0.0e-999999999999999999999": true,
		"9007199254740993": true, "9007199254740993.0": true, "12345678901234567890e1": true,
		"1.5": false, "1.0000000000000000000001": false, "9007199254740993.5": false, "101e-2": false, "1e-1": false, "1.55e1": false,
		"1e-400": false, "1e400": false, "1e999999999999999999999": false, "1e-999999999999999999999": false,
	} {
		if _, reason := model.Answer(s, text, false, 100); (reason == "") != want {
			t.Errorf("%s: %q, want an integer: %v", text, reason, want)
		}
	}
}

func TestSetCost(t *testing.T) {
	n := func(v uint64) *uint64 { return &v }
	p := &modelv1alpha1.Price{Currency: "EUR", InputPerMillionMicros: 3, OutputPerMillionMicros: 5}
	u := &modelv1alpha1.Usage{InputTokens: n(1), OutputTokens: n(0)}
	if model.SetCost(u, p); u.GetCostMicros() != 1 || u.GetCurrency() != "EUR" {
		t.Errorf("rounded up: %v", u)
	}
	u = &modelv1alpha1.Usage{InputTokens: n(math.MaxUint64), OutputTokens: n(math.MaxUint64)}
	if model.SetCost(u, p); u.GetCostMicros() != math.MaxUint64/1_000_000*8+uint64(8*(math.MaxUint64%1_000_000)+999_999)/1_000_000 {
		t.Errorf("large: %v", u.GetCostMicros())
	}
	p.InputPerMillionMicros = math.MaxUint64
	if model.SetCost(u, p); u.GetCostMicros() != math.MaxUint64 {
		t.Errorf("over: %v", u.GetCostMicros())
	}
	u = &modelv1alpha1.Usage{InputTokens: n(1)}
	if model.SetCost(u, p); u.CostMicros != nil {
		t.Errorf("a cost from half the counts: %v", u)
	}
}

func TestClassify(t *testing.T) {
	for reason, want := range map[string]model.Class{
		"bound": model.Never, "cut": model.MoreTokens, "declined": model.Never, "unfit": model.Retry, "slow": model.Retry,
		"quota": model.Pace, "denied": model.Denied, "engine": model.Sick,
	} {
		err := model.Refuse(reason, &modelv1alpha1.Attempt{Build: "b"})
		if got, r := model.Classify(err); got != want || r != reason {
			t.Errorf("%s: %v %s", reason, got, r)
		}
		if a, ok := model.AttemptOf(err); !ok || a.GetBuild() != "b" {
			t.Errorf("%s: no attempt", reason)
		}
	}
	// A driver's call cannot make the gate's own refusals.
	if _, r := model.Classify(model.Refuse("reach", nil)); r != "engine" {
		t.Errorf("reach became %s", r)
	}
	if c, _ := model.Classify(io.ErrUnexpectedEOF); c != model.Unexplained {
		t.Error("an error of no port")
	}
}

type refusingService struct {
	modelv1alpha1connect.UnimplementedModelServiceHandler
	gate  *model.Gate
	asked int
}

func (s *refusingService) Generate(ctx context.Context, stream *connect.ClientStream[modelv1alpha1.GenerateRequest]) (*connect.Response[modelv1alpha1.GenerateResponse], error) {
	res, err := s.gate.Do(ctx, stream, func(context.Context, *model.Question) (*modelv1alpha1.GenerateResponse, error) {
		s.asked++
		return nil, errors.New("an error with a secret in it")
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// A reader that fails, or a size that is not the announced one, cancels the call: the driver never asks.
func TestSendAndTheGate(t *testing.T) {
	gate, err := model.NewGate(model.GateConfig{Reach: modelv1alpha1.Reach_REACH_MACHINE, Pictures: true, Limits: &modelv1alpha1.Limits{
		TextBytes: 100, OutputTokens: 10, AnswerBytes: 100, WallMs: 1000, Concurrency: 4, Pictures: 2, PictureBytes: 3 << 20, PicturePixels: 100, SendPixelsSide: 10,
	}})
	if err != nil {
		t.Fatal(err)
	}
	svc := &refusingService{gate: gate}
	path, h := model.NewHandler(svc, model.Upload{})
	mux := http.NewServeMux()
	mux.Handle(path, h)
	server := httptest.NewServer(mux)
	defer server.Close()
	client := modelv1alpha1connect.NewModelServiceClient(server.Client(), server.URL)
	request := func(size uint64, src io.Reader) *model.Request {
		return model.NewRequest("i", "v", 1, modelv1alpha1.Reach_REACH_MACHINE).Picture("image/png", size, src)
	}
	broken := errors.New("broken reader")
	for name, c := range map[string]struct {
		size uint64
		src  io.Reader
		want error
	}{
		"too few bytes":   {5, strings.NewReader("abc"), model.ErrSize},
		"too many bytes":  {2, strings.NewReader("abc"), model.ErrSize},
		"an error":        {5, iotest.ErrReader(broken), broken},
		"an error at end": {3, io.MultiReader(strings.NewReader("abc"), iotest.ErrReader(broken)), broken},
		"no progress":     {3, stuck{}, io.ErrNoProgress},
	} {
		_, err := model.Send(t.Context(), client, request(c.size, c.src))
		var re *model.ReadError
		if !errors.As(err, &re) || !errors.Is(err, c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A large picture goes in several chunks; its bytes are no picture, which the gate says.
	big := make([]byte, 2<<20+5)
	_, err = model.Send(t.Context(), client, request(uint64(len(big)), bytes.NewReader(big)))
	if _, reason := model.Classify(err); reason != "kind" {
		t.Errorf("a large picture: %v", err)
	}
	if svc.asked != 0 {
		t.Errorf("asked %d times", svc.asked)
	}
	// An error of the call that is no refusal is engine, and nothing of it.
	_, err = model.Send(t.Context(), client, model.NewRequest("i", "v", 1, modelv1alpha1.Reach_REACH_MACHINE).Text("x"))
	if _, reason := model.Classify(err); reason != "engine" || strings.Contains(err.Error(), "secret") {
		t.Errorf("%v", err)
	}
}

type stuck struct{}

func (stuck) Read([]byte) (int, error) { return 0, nil }
