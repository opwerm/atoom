package openai_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"atoom.id/transcribe"
	"atoom.id/transcribe/openai"
	"atoom.id/transcribe/openai/internal/speechtest"
)

// Answers of the stand-in that are no status.
const (
	dropped = -1 // the connection closes with no answer
	garbled = -2 // 200 with what is no transcript
	stalls  = -3 // no answer within the wall time
)

// The table of the README: the status for the file and the answer to the sample give the reason, for every kind of recording.
func TestTheTableOfTheFileAndTheSample(t *testing.T) {
	// The reason for the other kinds, then the one for MP4 and WebM.
	type answers struct {
		file, sample   int
		others, scarce string
	}
	rows := []answers{
		{400, 200, "broken", "broken"},
		{415, 200, "broken", "broken"},
		{500, 200, "killed", "killed"},
		{400, 400, "engine", "broken"},
		{400, 415, "engine", "broken"},
		{415, 400, "engine", "broken"},
		{415, 415, "engine", "broken"},
		{500, 400, "engine", "killed"},
		{500, 415, "engine", "killed"},
		{400, 500, "engine", "killed"},
		{415, 500, "engine", "killed"},
		{500, 500, "engine", "killed"},
	}
	for _, file := range []int{400, 415, 500} {
		for _, sample := range []int{401, 404, 429, 502, 503, 504, dropped, garbled} {
			rows = append(rows, answers{file, sample, "engine", "engine"})
		}
		rows = append(rows, answers{file, stalls, "slow", "slow"})
	}
	for _, mediaType := range openai.MediaTypes() {
		for _, row := range rows {
			want := row.others
			if mediaType == "audio/mp4" || mediaType == "audio/webm" {
				want = row.scarce
			}
			t.Run(mediaType+" "+strconv.Itoa(row.file)+" "+strconv.Itoa(row.sample), func(t *testing.T) {
				t.Parallel()
				var requests atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					if requests.Add(1) == 1 {
						w.WriteHeader(row.file)
						return
					}
					switch row.sample {
					case dropped:
						if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
							_ = c.Close()
						}
					case garbled:
						_, _ = io.WriteString(w, "<html>")
					case stalls:
						<-r.Context().Done()
					case http.StatusOK:
						_, _ = io.WriteString(w, `{"segments": []}`)
					default:
						w.WriteHeader(row.sample)
					}
				}))
				t.Cleanup(srv.Close)
				o := options(t, &speechtest.Server{}, &logged{})
				o.Client.Address = srv.URL
				if row.sample == stalls {
					o.Wall = time.Second
				}
				_, err := send(t, serve(t, o), mediaType, speechtest.File(mediaType, "x"))
				_, reason := transcribe.Classify(err)
				a, _ := transcribe.AttemptOf(err)
				if reason != want || requests.Load() != 2 || a.SampleRead == nil || a.GetSampleRead() != (row.sample == http.StatusOK) {
					t.Errorf("reason %q, want %q; %d requests, attempt %v", reason, want, requests.Load(), a)
				}
			})
		}
	}
}

// A server with no converter answers MP4 and WebM and their samples alike: the recording is set aside for this build, and the
// server is not said to be at fault.
func TestAServerThatCannotReadMP4OrWebMAtAll(t *testing.T) {
	stand := &speechtest.Server{NoConverter: true}
	c := serve(t, options(t, stand, &logged{}))
	for _, mediaType := range []string{"audio/mp4", "audio/webm"} {
		_, err := send(t, c, mediaType, speechtest.File(mediaType, "a"))
		if _, reason := transcribe.Classify(err); reason != "broken" {
			t.Errorf("%s: %v", mediaType, err)
		}
	}
}
