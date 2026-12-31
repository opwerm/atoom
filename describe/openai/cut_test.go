package openai_test

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/describe"
	openai "atoom.id/describe/openai"
)

// everyRefusal is the refusal as it goes over the wire: its code, its message and its details.
func everyRefusal(t *testing.T, err error) string {
	t.Helper()
	var cerr *connect.Error
	if !errors.As(err, &cerr) {
		t.Fatalf("no refusal: %v", err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s|%s", cerr.Code(), cerr.Message())
	for _, d := range cerr.Details() {
		fmt.Fprintf(&b, "|%s:%s", d.Type(), hex.EncodeToString(d.Bytes()))
	}
	return b.String()
}

// The log of a picture refused as cut says how the answer ended, and holds nothing of it. The refusal does not depend on it.
func TestTheLogSaysHowACutAnswerEnded(t *testing.T) {
	const word = "zanzibar"
	var content, finish atomic.Value
	finish.Store("length")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		text, _ := json.Marshal(content.Load())
		_, _ = fmt.Fprintf(w, `{"choices":[{"finish_reason":%q,"message":{"content":%s}}],`+
			`"usage":{"prompt_tokens":100,"completion_tokens":20}}`, finish.Load(), text)
	}))
	t.Cleanup(server.Close)

	var varied strings.Builder
	for i := range 60 {
		fmt.Fprintf(&varied, "A %s thing %d stands at the place %d. ", word, i, i*7)
	}
	const open = `{"description":"`
	for _, ask := range []string{openai.AskText, openai.AskFields} {
		s := newStand(t)
		s.address = server.URL
		o := s.options()
		o.Ask = ask
		c := serve(t, o)
		repeats, goes, short := strings.Repeat("A "+word+" sign. ", 100), varied.String(), "half a "+word
		outcome := "outcome=ok cut=true"
		if ask == openai.AskFields {
			// JSON that is cut in a string, the first one in the middle of an escape.
			repeats = open + strings.Repeat(`A \"`+word+`\" sign.\n`, 100) + `A \`
			goes, short = open+goes, open+short
			outcome = "outcome=cut cut=true"
		}
		first := ""
		for _, tc := range []struct{ content, end string }{{repeats, "repeats"}, {goes, "goes_on"}, {short, "unknown"}} {
			content.Store(tc.content)
			before := len(s.log.String())
			_, err := told(t, c, "ok", "")
			if _, reason := describe.Classify(err); reason != describe.ReasonCut {
				t.Fatalf("%s %s: %v", ask, tc.end, err)
			}
			got := everyRefusal(t, err)
			if first == "" {
				first = got
				t.Logf("%s: %s", ask, got)
			} else if got != first {
				t.Errorf("%s %s: another refusal\n%s\n%s", ask, tc.end, got, first)
			}
			line := s.log.String()[before:]
			t.Log(line)
			if strings.Count(line, "\n") != 1 || !strings.Contains(line, outcome) || !strings.Contains(line, " cut_end="+tc.end+" ") {
				t.Errorf("%s %s: the line %s", ask, tc.end, line)
			}
			if strings.Contains(line, word) || strings.Contains(line, "sign") {
				t.Errorf("%s %s: the log holds text of the answer: %s", ask, tc.end, line)
			}
		}

		// An answer that is not cut has no end to speak of.
		finish.Store("stop")
		content.Store(map[string]string{openai.AskText: repeats, openai.AskFields: `{"description":"A sign.","text_seen":""}`}[ask])
		before := len(s.log.String())
		if _, err := told(t, c, "ok", ""); err != nil {
			t.Fatalf("%s: %v", ask, err)
		}
		if line := s.log.String()[before:]; !strings.Contains(line, ` cut=false cut_end="" `) {
			t.Errorf("%s: the line of a whole answer: %s", ask, line)
		}
		finish.Store("length")
	}
}
