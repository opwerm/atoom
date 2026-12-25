package conformance_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/describe"
	"atoom.id/describe/conformance"
	"atoom.id/describe/conformance/plain"
	describev1alpha1 "atoom.id/describe/gen/atoom/describe/v1alpha1"
	"atoom.id/describe/gen/atoom/describe/v1alpha1/describev1alpha1connect"
	"atoom.id/model"
)

var plainUpload model.Upload

func options() conformance.Options {
	return conformance.Options{BusyWait: 2 * time.Second, CallTimeout: 30 * time.Second}
}

func driver(t *testing.T, reach describev1alpha1.Reach) *plain.Driver {
	t.Helper()
	d, err := plain.New(plain.DefaultLimits(), reach)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// The test driver holds to every case. The case of the reach needs a driver that claims more than the machine.
func TestThePlainDriverPasses(t *testing.T) {
	for name, tc := range map[string]struct {
		reach   describev1alpha1.Reach
		skipped []string
	}{
		"machine": {describev1alpha1.Reach_REACH_MACHINE, []string{"a_wider_reach_than_allowed_is_refused"}},
		"network": {describev1alpha1.Reach_REACH_NETWORK, nil},
	} {
		t.Run(name, func(t *testing.T) {
			path, h := driver(t, tc.reach).Handler()
			c, stop := conformance.InProcess(path, h)
			defer stop()
			var names, skipped []string
			for _, r := range conformance.Run(t.Context(), c, options()) {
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

// wrong is the test driver with one thing changed in what it answers.
type wrong struct {
	describev1alpha1connect.UnimplementedDescribeServiceHandler
	right  *plain.Driver
	change func(*describev1alpha1.DescribeResponse, error) (*describev1alpha1.DescribeResponse, error)
}

func (w wrong) Capabilities(ctx context.Context, r *connect.Request[describev1alpha1.CapabilitiesRequest]) (*connect.Response[describev1alpha1.CapabilitiesResponse], error) {
	return w.right.Capabilities(ctx, r)
}

func (w wrong) Describe(ctx context.Context, s *connect.ClientStream[describev1alpha1.DescribeRequest]) (*connect.Response[describev1alpha1.DescribeResponse], error) {
	res, err := w.right.Describe(ctx, s)
	var msg *describev1alpha1.DescribeResponse
	if res != nil {
		msg = res.Msg
	}
	msg, err = w.change(msg, err)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(msg), nil
}

// The kit fails a driver that does not hold a rule, in the case that is about the rule.
func TestTheKitCatchesWrongDrivers(t *testing.T) {
	type change = func(*describev1alpha1.DescribeResponse, error) (*describev1alpha1.DescribeResponse, error)
	answer := func(f func(*describev1alpha1.DescribeResponse)) change {
		return func(r *describev1alpha1.DescribeResponse, err error) (*describev1alpha1.DescribeResponse, error) {
			if r != nil {
				f(r)
			}
			return r, err
		}
	}
	refusal := func(reason string, to func(error) (*describev1alpha1.DescribeResponse, error)) change {
		return func(r *describev1alpha1.DescribeResponse, err error) (*describev1alpha1.DescribeResponse, error) {
			if _, got := describe.Classify(err); got == reason {
				return to(err)
			}
			return r, err
		}
	}
	for name, tc := range map[string]struct {
		change change
		failed string
	}{
		"hints are not marked": {
			answer(func(r *describev1alpha1.DescribeResponse) { r.HintsGiven = false }), "an_answer_that_had_hints_says_so",
		},
		"a control character": {
			answer(func(r *describev1alpha1.DescribeResponse) { r.Description += "\x07" }), "a_picture_is_described",
		},
		"another build": {answer(func(r *describev1alpha1.DescribeResponse) { r.Build = "other" }), "a_picture_is_described"},
		"shrinking is not said": {
			answer(func(r *describev1alpha1.DescribeResponse) { r.Shrunk = nil }), "a_large_picture_is_shrunk_and_the_answer_says_so",
		},
		"never busy": {
			refusal(describe.ReasonBusy, func(error) (*describev1alpha1.DescribeResponse, error) {
				return &describev1alpha1.DescribeResponse{Description: "x"}, nil
			}), "a_call_while_every_place_is_taken_is_busy",
		},
		"a limit is told as the service's fault": {
			refusal(describe.ReasonBound, func(error) (*describev1alpha1.DescribeResponse, error) {
				return nil, connect.NewError(connect.CodeUnavailable, context.DeadlineExceeded)
			}), "over_a_limit_is_bound",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := wrong{right: driver(t, describev1alpha1.Reach_REACH_MACHINE), change: tc.change}
			c, stop := conformance.InProcess(describe.NewHandler(w, plainUpload))
			defer stop()
			var failed []string
			for _, r := range conformance.Run(t.Context(), c, options()) {
				if r.Err != nil {
					failed = append(failed, r.Name)
				}
			}
			if !slices.Contains(failed, tc.failed) {
				t.Errorf("failed cases %q, want %s among them", failed, tc.failed)
			}
		})
	}
}
