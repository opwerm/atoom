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

func TestAsManyUnreadTimesAsThePortHoldsAreGiven(t *testing.T) {
	res, err := answering(t, shaped(many(transcribe.MaxUnread)), 0)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(res.GetExtent().GetUnread().GetTimes()); n != transcribe.MaxUnread {
		t.Errorf("%d times", n)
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
		"too many":         many(transcribe.MaxUnread + 1),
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
