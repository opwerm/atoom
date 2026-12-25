package conformance_test

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/transcribe"
	"atoom.id/transcribe/conformance"
	"atoom.id/transcribe/conformance/plain"
	transcribev1alpha1 "atoom.id/transcribe/gen/atoom/transcribe/v1alpha1"
	"atoom.id/transcribe/gen/atoom/transcribe/v1alpha1/transcribev1alpha1connect"
)

func options() conformance.Options {
	return conformance.Options{BusyWait: 2 * time.Second, CallTimeout: 30 * time.Second}
}

func run(t *testing.T, path string, h http.Handler) []conformance.Result {
	t.Helper()
	c, stop := conformance.InProcess(path, h)
	t.Cleanup(stop)
	return conformance.Run(t.Context(), c, options())
}

// The test driver holds to every case, with the default limits and with limits under which the large answer runs.
func TestThePlainDriverPasses(t *testing.T) {
	large := plain.DefaultLimits()
	large.TextBytes, large.DurationMs, large.Concurrency = 6<<20, 100_000, 1
	for name, tc := range map[string]struct {
		limits  *transcribev1alpha1.Limits
		skipped []string
	}{
		"default": {plain.DefaultLimits(), []string{"a_large_answer_arrives_whole", "a_recording_is_not_sent_further_than_allowed"}},
		"large":   {large, []string{"a_recording_is_not_sent_further_than_allowed"}},
	} {
		t.Run(name, func(t *testing.T) {
			d, err := plain.New(tc.limits)
			if err != nil {
				t.Fatal(err)
			}
			path, h := d.Handler()
			var names, skipped []string
			for _, r := range run(t, path, h) {
				names = append(names, r.Name)
				if r.Skipped != "" {
					skipped = append(skipped, r.Name)
				}
				if r.Err != nil {
					t.Errorf("%s: %v", r.Name, r.Err)
				}
			}
			if !slices.Equal(names, conformance.Cases()) {
				t.Errorf("cases run: %q", names)
			}
			if !slices.Equal(skipped, tc.skipped) {
				t.Errorf("cases skipped: %q, want %q", skipped, tc.skipped)
			}
		})
	}
}

// faulty is the plain driver with a fault between it and its answer.
type faulty struct {
	*plain.Driver
	spoil func(*transcribev1alpha1.TranscribeResponse)
	last  *string // the language of the recording before
}

func (f faulty) Transcribe(ctx context.Context, stream *connect.ClientStream[transcribev1alpha1.TranscribeRequest]) (*connect.Response[transcribev1alpha1.TranscribeResponse], error) {
	res, err := f.Serve(ctx, stream)
	if err != nil {
		return nil, err
	}
	f.spoil(res)
	return connect.NewResponse(res), nil
}

var _ transcribev1alpha1connect.TranscribeServiceHandler = faulty{}

func caught(t *testing.T, d transcribev1alpha1connect.TranscribeServiceHandler) (failed []string) {
	t.Helper()
	path, h := transcribe.NewHandler(d, transcribe.Upload{})
	for _, r := range run(t, path, h) {
		if r.Err != nil {
			failed = append(failed, r.Name)
		}
	}
	return failed
}

// The kit catches what a driver must not do with a recording without speech, and with the engine of an answer.
func TestTheKitCatchesFaults(t *testing.T) {
	driver := func() *plain.Driver {
		d, err := plain.New(plain.DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	const silent = "a_recording_without_speech_has_no_segment_and_no_language"
	t.Run("the language of the recording before", func(t *testing.T) {
		// One case at a time reaches the driver, but the kit's cases send calls at once: the fault needs no state beyond that.
		got := caught(t, faulty{Driver: driver(), spoil: func(res *transcribev1alpha1.TranscribeResponse) {
			if len(res.GetSegments()) == 0 {
				res.Language = "en"
			}
		}})
		if !slices.Equal(got, []string{silent}) {
			t.Errorf("failed: %q", got)
		}
	})
	t.Run("no engine", func(t *testing.T) {
		got := caught(t, faulty{Driver: driver(), spoil: func(res *transcribev1alpha1.TranscribeResponse) { res.Engine = nil }})
		if !slices.Contains(got, "answers_name_the_engine_and_the_build") || !slices.Contains(got, silent) {
			t.Errorf("failed: %q", got)
		}
	})
}

// A driver that leaves its machine passes when it holds the reach.
func TestTheKitHoldsTheReach(t *testing.T) {
	d, err := plain.NewClaiming(plain.DefaultLimits(), transcribev1alpha1.Reach_REACH_NETWORK)
	if err != nil {
		t.Fatal(err)
	}
	path, h := d.Handler()
	for _, r := range run(t, path, h) {
		if r.Err != nil {
			t.Errorf("%s: %v", r.Name, r.Err)
		}
		if r.Name == "a_recording_is_not_sent_further_than_allowed" && r.Skipped != "" {
			t.Errorf("skipped: %s", r.Skipped)
		}
	}
}
