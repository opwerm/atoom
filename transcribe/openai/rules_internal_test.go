package openai

import (
	"encoding/json"
	"testing"

	"atoom.id/model"
	client "atoom.id/model/openai"
)

// What the driver makes of a full answer of the server, beside the version of its rules. When this changes, raise rules: a host
// keeps the text by build, and would not see that the same recording can now be answered otherwise.
func TestAChangeOfAnAnswerRaisesTheRules(t *testing.T) {
	const want = `2 [{"text":"a","time":{"start_ms":500,"end_ms":1500},"confidence":1,"no_speech":0.25}] "nl" 0.75 ` +
		`{"total_ms":4000,"read_ms":4000,"unread":{"times":[{"start_ms":2000,"end_ms":3000}]}}`
	o := Options{}
	o.Client.Address, o.Client.Model, o.Client.EngineVersion, o.Client.Service = "http://127.0.0.1:1", "stand-in", "1", "local"
	o.Client.Reach = model.ReachMachine
	d, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	zero, quarter, sure := 0.0, 0.25, 0.75
	res := d.response(client.Transcript{
		Segments: []client.Segment{{Start: 0.5, End: 1.5, Text: " a ", AvgLogprob: &zero, NoSpeech: &quarter}},
		Unread:   []client.Span{{Start: 2, End: 3}}, SaysUnread: true,
		Duration: 4, Language: "dutch", DetectedLanguage: "nl", LanguageProbability: &sure,
	}, true)
	got := rules
	for _, part := range []any{res.GetSegments(), res.GetLanguage(), res.LanguageConfidence, res.GetExtent()} {
		raw, err := json.Marshal(part)
		if err != nil {
			t.Fatal(err)
		}
		got += " " + string(raw)
	}
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}
