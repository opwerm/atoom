package openai

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// What the client reads of a full answer, beside the version of its rules. When this changes, raise speechRules: a host keeps
// the text by build, and would not see that the same recording can now be read otherwise.
func TestAChangeOfWhatIsReadRaisesTheRules(t *testing.T) {
	const want = `2 {"Segments":[{"Start":0.5,"End":1.5,"Text":"a","AvgLogprob":-0.5,"NoSpeech":0.25}],` +
		`"Unread":[{"Start":2,"End":3}],"SaysUnread":true,"Duration":4,"Language":"nl","DetectedLanguage":"en","LanguageProbability":0.75}`
	got, ok := transcript([]byte(`{"duration":4,"language":"nl","detected_language":"en","detected_language_probability":0.75,` +
		`"segments":[{"start":0.5,"end":1.5,"text":"a","avg_logprob":-0.5,"no_speech_prob":0.25}],"unread":[{"start":2,"end":3}]}`))
	raw, err := json.Marshal(got)
	if err != nil || !ok || speechRules+" "+string(raw) != want {
		t.Errorf("%v %v:\n%s %s\nwant\n%s", ok, err, speechRules, raw, want)
	}
}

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
	unread := func(n int) []byte {
		all := make([]string, n)
		for i := range all {
			all[i] = fmt.Sprintf(`{"start":%d,"end":%d}`, 2*i, 2*i+1)
		}
		return []byte(`{"duration":1e6,"segments":[],"unread":[` + strings.Join(all, ",") + `]}`)
	}
	if got, ok := transcript(unread(maxSegments)); !ok || len(got.Unread) != maxSegments {
		t.Errorf("%d unread: %v, %d", maxSegments, ok, len(got.Unread))
	}
	if _, ok := transcript(unread(maxSegments + 1)); ok {
		t.Error("one unread time more is taken")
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
