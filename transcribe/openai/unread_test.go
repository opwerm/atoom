package openai_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"atoom.id/transcribe"
	transcribev1alpha1 "atoom.id/transcribe/gen/atoom/transcribe/v1alpha1"
	"atoom.id/transcribe/openai/internal/speechtest"
)

// answering sends one recording to a server that answers it with body.
func answering(t *testing.T, body string, durationMs uint64) (*transcribev1alpha1.TranscribeResponse, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	o := options(t, &speechtest.Server{}, &logged{})
	o.Client.Address, o.DurationMs = srv.URL, durationMs
	return send(t, serve(t, o), "audio/ogg", speechtest.File("audio/ogg", "words"))
}

// shaped is an answer as a server that reports unread speech gives it; unread is the rest of the object.
func shaped(unread string) string {
	return `{"task": "transcribe", "duration": 5.2, "text": "Hello there.", "build": "stand-in-0123456789ab",` +
		`"segments": [{"id": 0, "start": 0.3, "end": 1.4, "text": "Hello there."}]` + unread + `}`
}

func spans(ms ...[2]uint64) *transcribev1alpha1.UnreadSpeech {
	out := &transcribev1alpha1.UnreadSpeech{}
	for _, t := range ms {
		out.Times = append(out.Times, &transcribev1alpha1.TimeSpan{StartMs: t[0], EndMs: t[1]})
	}
	return out
}

// many is a list of n times, each of a millisecond.
func many(n int) string {
	all := make([]string, n)
	for i := range all {
		all[i] = `{"start": ` + strconv.FormatFloat(float64(2*i)/1000, 'f', 3, 64) +
			`, "end": ` + strconv.FormatFloat(float64(2*i+1)/1000, 'f', 3, 64) + `}`
	}
	return `, "unread": [` + strings.Join(all, ",") + `]`
}

func TestUnreadSpeechIsGivenAsTheServerSaysIt(t *testing.T) {
	for name, c := range map[string]struct {
		unread string
		limit  uint64
		want   *transcribev1alpha1.UnreadSpeech
	}{
		"a server without the field":  {unread: ``},
		"null":                        {unread: `, "unread": null`},
		"nothing lost":                {unread: `, "unread": []`, want: spans()},
		"two times":                   {unread: `, "unread": [{"start": 0, "end": 0.25}, {"start": 1.5, "end": 5.2}]`, want: spans([2]uint64{0, 250}, [2]uint64{1500, 5200})},
		"one that starts at its end":  {unread: `, "unread": [{"start": 1.5, "end": 2}, {"start": 2, "end": 3}]`, limit: 2000, want: spans([2]uint64{1500, 2000})},
		"one that starts in the part": {unread: `, "unread": [{"start": 1.5, "end": 4}, {"start": 4.5, "end": 5}]`, limit: 2000, want: spans([2]uint64{1500, 4000})},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := answering(t, shaped(c.unread), c.limit)
			if err != nil {
				t.Fatal(err)
			}
			got := res.GetExtent().GetUnread()
			if (got == nil) != (c.want == nil) || !proto.Equal(got, c.want) {
				t.Errorf("unread %v, want %v", got, c.want)
			}
			if len(res.GetSegments()) != 1 {
				t.Errorf("segments %v", res.GetSegments())
			}
		})
	}
}

// The times of many are a millisecond long and start every second millisecond: time i is from 2i to 2i+1.
func TestMoreUnreadTimesThanThePortHoldsAreJoinedInTheLast(t *testing.T) {
	for name, c := range map[string]struct {
		given       int
		limit, last uint64 // the duration kept, and where the last time ends
		want        int
	}{
		"as many as fit":                      {given: 1024, last: 2047, want: 1024},
		"one more":                            {given: 1025, last: 2049, want: 1024},
		"many more":                           {given: 1128, last: 2255, want: 1024},
		"the later ones are dropped first":    {given: 1128, limit: 2000, last: 1999, want: 1000},
		"dropped ones are not in the joining": {given: 1128, limit: 2050, last: 2049, want: 1024},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := answering(t, shaped(many(c.given)), c.limit)
			if err != nil {
				t.Fatal(err)
			}
			times := res.GetExtent().GetUnread().GetTimes()
			if len(times) != c.want || c.want > transcribe.MaxUnread {
				t.Fatalf("%d times, want %d", len(times), c.want)
			}
			for i, s := range times[:len(times)-1] {
				if s.GetStartMs() != uint64(2*i) || s.GetEndMs() != uint64(2*i+1) {
					t.Fatalf("time %d is %v", i, s)
				}
			}
			last := times[len(times)-1]
			if last.GetStartMs() != uint64(2*(c.want-1)) || last.GetEndMs() != c.last || last.GetEndMs() > res.GetExtent().GetTotalMs() { //nolint:gosec // above 0
				t.Errorf("the last time is %v, want to %d ms", last, c.last)
			}
		})
	}
}

func TestABadListOfUnreadSpeechIsABadAnswer(t *testing.T) {
	for name, unread := range map[string]string{
		"not a list":       `, "unread": 3`,
		"no start":         `, "unread": [{"end": 2}]`,
		"no end":           `, "unread": [{"start": 2}]`,
		"negative":         `, "unread": [{"start": -1, "end": 2}]`,
		"not a number":     `, "unread": [{"start": NaN, "end": 2}]`,
		"ends first":       `, "unread": [{"start": 2, "end": 1}]`,
		"no length":        `, "unread": [{"start": 2, "end": 2}]`,
		"out of order":     `, "unread": [{"start": 3, "end": 4}, {"start": 1, "end": 2}]`,
		"overlap":          `, "unread": [{"start": 1, "end": 3}, {"start": 2, "end": 4}]`,
		"past the end":     `, "unread": [{"start": 5, "end": 5.3}]`,
		"past all numbers": `, "unread": [{"start": 1, "end": 1e999}]`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := answering(t, shaped(unread), 0)
			if _, reason := transcribe.Classify(err); reason != transcribe.ReasonKilled {
				t.Errorf("%v, want killed", err)
			}
		})
	}
}
