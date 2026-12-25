package openai

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTheArraysOfAnAnswerHaveAMost(t *testing.T) {
	list := func(n int, element string) string {
		return "[" + strings.TrimSuffix(strings.Repeat(element+",", n), ",") + "]"
	}
	answer := func(n int) []byte { return []byte(`{"segments":` + list(n, "{}") + `}`) }
	if got, ok := transcript(answer(maxSegments)); !ok || len(got.Segments) != maxSegments {
		t.Errorf("%d segments: %v, %d", maxSegments, ok, len(got.Segments))
	}
	if _, ok := transcript(answer(maxSegments + 1)); ok {
		t.Error("one segment more is taken")
	}
	var c choices
	if err := json.Unmarshal([]byte(list(maxChoices, "{}")), &c); err != nil || len(c) != maxChoices {
		t.Errorf("%d choices: %v", len(c), err)
	}
	if err := json.Unmarshal([]byte(list(maxChoices+1, "{}")), &c); err == nil {
		t.Error("one choice more is taken")
	}
	for _, raw := range []string{`{}`, `{"segments":null}`, `{"segments":{}}`, `{"segments":"a"}`} {
		if _, ok := transcript([]byte(raw)); ok {
			t.Errorf("%s is a transcript", raw)
		}
	}
}
