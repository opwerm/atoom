package openai_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"atoom.id/model/modeltest"
	"atoom.id/model/openai"
)

func rerank(t *testing.T, url string, batch int, question string, candidates ...string) (openai.Reranked, error) {
	t.Helper()
	r, err := openai.NewReranker(options(url), batch)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	return r.Rerank(ctx, question, candidates)
}

// ranked are the reasons of the scores, "" for one that is the score of its own pair.
func ranked(t *testing.T, got openai.Reranked, question string, candidates []string) []string {
	t.Helper()
	out := make([]string, len(got.Scores))
	for i, s := range got.Scores {
		out[i] = s.Refused
		if s.Refused == "" && s.Score != modeltest.Score(question, candidates[i]) {
			t.Errorf("score %d is %v, not that of its candidate", i, s.Score)
		}
	}
	return out
}

func TestScoresComeByIndexInPieces(t *testing.T) {
	s, url := stand(t, nil)
	candidates := []string{"a red house", "a boat", "the red boat in the house"}
	got, err := rerank(t, url+"/v1", 2, "red boat", candidates...)
	if err != nil {
		t.Fatal(err)
	}
	seen := s.Since(0)
	want := `{"model":"m","query":"red boat","documents":["a red house","a boat"]}`
	if len(seen) != 2 || string(seen[0].Body) != want || got.Requests != 2 || *got.Usage.InputTokens != 2*modeltest.InputTokens {
		t.Fatalf("%d requests, the first %s", len(seen), seen[0].Body)
	}
	if r := ranked(t, got, "red boat", candidates); !slices.Equal(r, make([]string, 3)) {
		t.Errorf("%q", r)
	}
	// Alone, a candidate gets the score it got among others.
	alone, err := rerank(t, url, 0, "red boat", candidates[2])
	if err != nil || alone.Scores[0] != got.Scores[2] {
		t.Errorf("%v: %v, %v among others", err, alone.Scores, got.Scores[2])
	}
}

func TestAScoreMustBeFinite(t *testing.T) {
	for b, want := range map[modeltest.Behaviour]string{
		modeltest.NullNumber: "unfit", modeltest.HugeNumber: "unfit",
		modeltest.ImmenseNumber: "unfit",
		// The entry cannot be matched with its candidate: the answer cannot be read.
		modeltest.NoIndex: "killed", modeltest.OutOfRange: "killed", modeltest.MissingEntry: "killed", modeltest.ExtraEntry: "killed",
	} {
		_, url := stand(t, nil)
		candidates := []string{"first", "second " + modeltest.Mark(b, ""), "third"}
		got, err := rerank(t, url, 0, "q", candidates...)
		if err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if r := ranked(t, got, "q", candidates); !slices.Equal(r, []string{"", want, ""}) {
			t.Errorf("%s: %q, want %s", b, r, want)
		}
	}
	// Only the order means something: a score below zero is one.
	_, url := stand(t, nil)
	got, err := rerank(t, url, 0, "q", modeltest.Mark(modeltest.NegativeRanking, ""))
	if err != nil || got.Scores[0].Score != -11.5 || got.Scores[0].Refused != "" {
		t.Errorf("%v %+v", err, got.Scores)
	}
}

func TestWhatIsTooLongOfAPair(t *testing.T) {
	s, url := stand(t, nil)
	s.BatchBytes = 40
	candidates := []string{"short", strings.Repeat("long ", 20), "brief", ""}
	got, err := rerank(t, url, 0, "a question", candidates...)
	if err != nil {
		t.Fatal(err)
	}
	if r := ranked(t, got, "a question", candidates); !slices.Equal(r, []string{"", "bound", "", "broken"}) {
		t.Errorf("one long candidate: %q", r)
	}

	// Every candidate is too long, the question is not: one more request says so.
	before := s.Count()
	got, err = rerank(t, url, 0, "a question", candidates[1])
	if err != nil || got.Scores[0].Refused != "bound" || s.Count() != before+2 {
		t.Errorf("all candidates long: %v %+v, %d requests", err, got.Scores, s.Count()-before)
	}

	// The question alone is too long: the call is refused.
	got, err = rerank(t, url, 0, strings.Repeat("why ", 20), "short", "brief")
	if reasonOf(err) != "bound" || got.Scores != nil {
		t.Errorf("a long question: %v %+v", err, got.Scores)
	}
}

// A server that was started to embed, not to re-rank, is a wrong setting.
func TestAServerThatDoesNotRerank(t *testing.T) {
	_, url := stand(t, nil)
	got, err := rerank(t, url, 0, "q", modeltest.Mark(modeltest.NotSupported, ""))
	if reasonOf(err) != "denied" || got.Scores != nil {
		t.Errorf("%v %+v", err, got.Scores)
	}
}

// Half a ranking is none: a server that stops half way fails the call.
func TestAServerThatStopsHalfWayThroughARanking(t *testing.T) {
	for _, tc := range []struct {
		candidates []string
		want       string
	}{
		{[]string{"a", "b"}, "engine"},
		{[]string{modeltest.Mark(modeltest.Broken, ""), "b"}, "killed"},
	} {
		_, url := stand(t, after(1, http.StatusServiceUnavailable))
		got, err := rerank(t, url, 1, "q", tc.candidates...)
		if reasonOf(err) != tc.want || got.Scores != nil {
			t.Errorf("%v %+v, want %s", err, got.Scores, tc.want)
		}
	}
}

func TestSettingsOfAReranker(t *testing.T) {
	o := options("http://127.0.0.1:1")
	if _, err := openai.NewReranker(o, -1); err == nil {
		t.Error("a batch below 0")
	}
	o.Reach = 0
	if _, err := openai.NewReranker(o, 0); err == nil {
		t.Error("no reach")
	}
}
