package transcribe_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/transcribe"
	transcribev1alpha1 "atoom.id/transcribe/gen/atoom/transcribe/v1alpha1"
	"atoom.id/transcribe/gen/atoom/transcribe/v1alpha1/transcribev1alpha1connect"
)

// faulty is a driver whose job ends as the test says.
type faulty struct {
	transcribev1alpha1connect.UnimplementedTranscribeServiceHandler
	gate          *transcribe.Gate
	answer        *transcribev1alpha1.TranscribeResponse
	fail, atClose error
}

type faultyJob struct{ f *faulty }

func (j faultyJob) Write(p []byte) (int, error) { return len(p), nil }
func (j faultyJob) Close() error                { return j.f.atClose }
func (j faultyJob) Transcribe(context.Context) (*transcribev1alpha1.TranscribeResponse, error) {
	return j.f.answer, j.f.fail
}

func (f *faulty) Transcribe(ctx context.Context, s *connect.ClientStream[transcribev1alpha1.TranscribeRequest]) (*connect.Response[transcribev1alpha1.TranscribeResponse], error) {
	res, err := f.gate.Do(ctx, s, func(*transcribev1alpha1.Source) (transcribe.Job, error) { return faultyJob{f}, nil })
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// What a job does wrong and does not explain is killed, and nothing of its error reaches the host.
func TestAJobThatGoesWrong(t *testing.T) {
	gate, err := transcribe.NewGate([]string{"audio/x-test"}, &transcribev1alpha1.Limits{InputBytes: 8, TextBytes: 8, Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	f := &faulty{gate: gate}
	mux := http.NewServeMux()
	mux.Handle(transcribe.NewHandler(f, transcribe.Upload{}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := transcribev1alpha1connect.NewTranscribeServiceClient(srv.Client(), srv.URL)

	good := &transcribev1alpha1.TranscribeResponse{}
	for name, tc := range map[string]struct {
		answer        *transcribev1alpha1.TranscribeResponse
		fail, atClose error
	}{
		"an error of its own":     {fail: errors.New("words of the recording")},
		"a word that is no job's": {fail: transcribe.Refuse("nonsense")},
		"no answer and no error":  {},
		"a job that cannot close": {answer: good, atClose: errors.New("close")},
	} {
		f.answer, f.fail, f.atClose = tc.answer, tc.fail, tc.atClose
		_, err := transcribe.Send(t.Context(), c, &transcribev1alpha1.Source{Size: 2, MediaType: "audio/x-test"}, strings.NewReader("ok"))
		if _, reason := transcribe.Classify(err); reason != transcribe.ReasonKilled || connect.CodeOf(err) != connect.CodeAborted ||
			strings.Contains(err.Error(), "words") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
