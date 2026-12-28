package openai_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"atoom.id/model"
	"atoom.id/model/modeltest"
	"atoom.id/model/openai"
)

func loopTask(text string) *model.Task {
	t := task()
	t.EndLoops, t.Inputs = true, []model.Input{{Text: text}}
	return t
}

func do(t *testing.T, d driver, task *model.Task) (*model.Result, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), callTimeout)
	defer cancel()
	return d.do(ctx, task)
}

func standIn(t *testing.T) (*modeltest.Server, driver) {
	t.Helper()
	s := modeltest.New()
	url, stop, err := s.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return s, newDriver(t, options(url))
}

// Every ending is the same in pieces and in one piece: the text, the marks, the count and the reason.
func TestInPiecesAsInOne(t *testing.T) {
	s, d := standIn(t)
	for _, b := range []modeltest.Behaviour{
		modeltest.OK, modeltest.Reasoned, modeltest.NoUsage, modeltest.Cut, modeltest.CutThinking, modeltest.Filtered, modeltest.Refused,
		modeltest.UnknownStop, modeltest.Busy, modeltest.NoKey, modeltest.TooLong, modeltest.Broken, modeltest.Loading, modeltest.Dies,
		modeltest.BrokenOff, modeltest.Garbage,
	} {
		mark := modeltest.Mark(b, "Straat 1\nабв \U0001F600 \"x\"")
		one, errOne := do(t, d, func() *model.Task { t := loopTask(mark); t.EndLoops = false; return t }())
		many, errMany := do(t, d, loopTask(mark))
		_, whyOne := model.Classify(errOne)
		_, whyMany := model.Classify(errMany)
		if whyOne != whyMany {
			t.Errorf("%s: %q in one piece and %q in many", b, whyOne, whyMany)
			continue
		}
		if errOne != nil {
			a, sentOne := model.AttemptOf(errOne)
			c, sentMany := model.AttemptOf(errMany)
			if sentOne != sentMany || sentOne && !sameCount(a.Usage, c.Usage) {
				t.Errorf("%s: the attempts differ: %v %v", b, a, c)
			}
			continue
		}
		if one.Text != many.Text || one.Cut != many.Cut || many.Looped || one.Build != many.Build || !sameCount(one.Usage, many.Usage) {
			t.Errorf("%s: %+v and %+v", b, one, many)
		}
	}
	if got := s.Malformed(); len(got) > 0 {
		t.Error(got)
	}
}

func sameCount(a, b model.Usage) bool {
	same := func(x, y *uint64) bool { return (x == nil) == (y == nil) && (x == nil || *x == *y) }
	return same(a.InputTokens, b.InputTokens) && same(a.OutputTokens, b.OutputTokens) && same(a.ReasoningTokens, b.ReasoningTokens)
}

// The model is stopped long before its limit, and the server sees that the caller has gone.
func TestALoopIsEnded(t *testing.T) {
	s, d := standIn(t)
	res, err := do(t, d, loopTask(modeltest.Mark(modeltest.Loops, "Straat 1\nабв\n")))
	if err != nil || !res.Looped || res.Cut || res.Text != "Straat 1\nабв\nthe same line again" {
		t.Fatalf("%+v %v", res, err)
	}
	if res.Usage.OutputTokens != nil {
		t.Error("a count that nobody gave")
	}
	select {
	case <-s.Since(0)[0].Closed():
	case <-time.After(5 * time.Second):
		t.Fatal("the server writes on")
	}
}

// A server that does not know the field answers in one piece, up to its limit. The loop is taken off, and the count is there.
func TestALoopInOnePiece(t *testing.T) {
	url, _ := server(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"length","message":{"content":"good`+strings.Repeat(` na`, 500)+`"}}],"usage":{"prompt_tokens":3,"completion_tokens":9}}`)
	})
	res, err := do(t, newDriver(t, options(url)), loopTask("a"))
	if err != nil || !res.Looped || res.Cut || res.Text != "good na" || *res.Usage.OutputTokens != 9 {
		t.Fatalf("%+v %v", res, err)
	}
}

// With a schema, and without the wish, the answer comes in one piece.
func TestPiecesOnlyWhereALoopIsEnded(t *testing.T) {
	s, d := standIn(t)
	withSchema := loopTask(modeltest.Mark(modeltest.OK, `{"a":"b"}`))
	withSchema.Schema = `{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false}`
	if _, err := do(t, d, withSchema); err != nil {
		t.Error(err)
	}
	if _, err := do(t, d, task()); err != nil {
		t.Error(err)
	}
	for _, r := range s.Since(0) {
		if r.Stream {
			t.Error("asked for pieces")
		}
	}
}

// What a server may send in a stream, and what comes of it. "" is an answer.
func TestStreams(t *testing.T) {
	const (
		text = `data: {"choices":[{"index":0,"delta":{"content":"fine"}}]}` + "\n\n"
		stop = `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
		done = "data: [DONE]\n\n"
	)
	for name, c := range map[string]struct{ body, reason string }{
		"the plain one":                      {text + stop + done, ""},
		"no last word":                       {text + stop, ""},
		"carriage returns, comments, events": {": x\r\nevent: message\r\nid: 1\r\n" + strings.ReplaceAll(text+stop+done, "\n", "\r\n"), ""},
		"no space after the colon":           {strings.ReplaceAll(text+stop+done, "data: ", "data:"), ""},
		"all in one event":                   {`data: {"choices":[{"index":0,"delta":{"content":"fine"},"finish_reason":"stop"}]}` + "\n\n", ""},
		"a long event":                       {`data: {"pad":"` + strings.Repeat("x", 100_000) + `","choices":[{"index":0,"delta":{"content":"fine"}}]}` + "\n\n" + stop, ""},
		"no ending":                          {text, model.ReasonKilled},
		"a last word and no ending":          {text + done, model.ReasonKilled},
		"an error on the way":                {text + `data: {"error":{"code":500,"message":"secret"}}` + "\n\n" + stop + done, model.ReasonKilled},
		"not JSON":                           {text + "data: {\n\n" + stop + done, model.ReasonKilled},
		"two answers":                        {text + `data: {"choices":[{"index":0},{"index":1}]}` + "\n\n" + stop, model.ReasonKilled},
		"another answer":                     {text + `data: {"choices":[{"index":1,"delta":{"content":"b"}}]}` + "\n\n" + stop, model.ReasonKilled},
		"nothing":                            {"", model.ReasonKilled},
		"no text":                            {stop + done, model.ReasonUnfit},
		"a refusal in pieces":                {text + `data: {"choices":[{"index":0,"delta":{"refusal":"no"}}]}` + "\n\n" + stop, model.ReasonDeclined},
	} {
		url, _ := server(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			_, _ = io.WriteString(w, c.body)
		})
		res, err := do(t, newDriver(t, options(url)), loopTask("a"))
		if _, reason := model.Classify(err); reason != c.reason {
			t.Errorf("%s: %q", name, reason)
		} else if err == nil && res.Text != "fine" {
			t.Errorf("%s: %q", name, res.Text)
		} else if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: the refusal holds a word of the server", name)
		}
	}
}

// A server that never ends a line, or never stops writing different text, is bounded.
func TestAStreamIsBounded(t *testing.T) {
	for name, write := range map[string]func(i int) string{
		"one line": func(int) string { return strings.Repeat("x", 1<<16) },
		"different text": func(i int) string {
			return `data: {"choices":[{"index":0,"delta":{"content":"` + strings.ReplaceAll(rows(i*200, 200), "\n", " ") + `"}}]}` + "\n\n"
		},
	} {
		url, _ := server(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for i := 0; r.Context().Err() == nil; i++ {
				if _, err := io.WriteString(w, write(i)); err != nil {
					return
				}
			}
		})
		o := options(url)
		l := openai.DefaultLimits()
		l.AnswerBytes = 1 << 10
		o.Limits = l
		start := time.Now()
		_, err := do(t, newDriver(t, o), loopTask("a"))
		if _, reason := model.Classify(err); reason != model.ReasonKilled || time.Since(start) > callTimeout/2 {
			t.Errorf("%s: %q after %s", name, reason, time.Since(start))
		}
	}
}

// rows are n rows, all different.
func rows(from, n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "row %d of the list, about %d\n", from+i, 7*(from+i))
	}
	return b.String()
}
