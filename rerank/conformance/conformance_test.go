package conformance_test

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	"atoom.id/model"
	"atoom.id/rerank"
	"atoom.id/rerank/conformance"
	"atoom.id/rerank/conformance/plain"
	rerankv1alpha1 "atoom.id/rerank/gen/atoom/rerank/v1alpha1"
	"atoom.id/rerank/gen/atoom/rerank/v1alpha1/rerankv1alpha1connect"
)

const delay = 10 * time.Millisecond

func options() conformance.Options {
	return conformance.Options{BusyWait: 5 * time.Second, CallTimeout: 30 * time.Second}
}

func run(t *testing.T, path string, svc rerankv1alpha1connect.RerankServiceHandler, o conformance.Options) (failed, skipped []string) {
	t.Helper()
	c, stop := conformance.InProcess(rerank.NewHandler(svc, model.Upload{}))
	defer stop()
	var names []string
	for _, r := range conformance.Run(t.Context(), c, o) {
		names = append(names, r.Name)
		if r.Skipped != "" {
			skipped = append(skipped, r.Name)
		}
		if r.Err != nil {
			failed = append(failed, r.Name)
			t.Logf("%s: %s: %v", path, r.Name, r.Err)
		}
	}
	if !slices.Equal(names, conformance.Cases()) {
		t.Errorf("cases run: %q", names)
	}
	return failed, skipped
}

func service(t *testing.T, c rerank.Config) *rerank.Service {
	t.Helper()
	s, err := rerank.New(c)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

const (
	reachCase  = "a_wider_reach_than_allowed_is_refused"
	failedCase = "a_failed_score_check_denies_every_call"
)

// The test driver holds to every case, as it can be started.
func TestThePlainDriverPasses(t *testing.T) {
	allButDenial := slices.DeleteFunc(conformance.Cases()[1:], func(n string) bool { return n == failedCase })
	for name, tc := range map[string]struct {
		o       plain.Options
		failed  bool
		skipped []string
	}{
		"machine":        {plain.Options{}, false, []string{reachCase, failedCase}},
		"network":        {plain.Options{Reach: rerankv1alpha1.Reach_REACH_NETWORK}, false, []string{failedCase}},
		"hosted":         {plain.Options{Reach: rerankv1alpha1.Reach_REACH_HOSTED}, false, []string{failedCase}},
		"unchecked":      {plain.Options{Check: plain.CheckNone}, false, []string{reachCase, failedCase}},
		"a failed check": {plain.Options{Check: plain.CheckWrong}, true, allButDenial},
	} {
		t.Run(name, func(t *testing.T) {
			tc.o.Delay = delay
			c := plain.Config(tc.o)
			if tc.o.Reach == rerankv1alpha1.Reach_REACH_HOSTED {
				c.Data.Regions = []string{"here-1"}
			}
			o := options()
			o.FailedCheck = tc.failed
			failed, skipped := run(t, name, service(t, c), o)
			if len(failed) != 0 {
				t.Errorf("failed: %q", failed)
			}
			if !slices.Equal(skipped, tc.skipped) {
				t.Errorf("cases skipped: %q, want %q", skipped, tc.skipped)
			}
		})
	}
}

type (
	request  = connect.Request[rerankv1alpha1.RerankRequest]
	response = connect.Response[rerankv1alpha1.RerankResponse]
	call     = func(context.Context, *request) (*response, error)
)

// wrong is the test driver with one thing changed around its Rerank or in its Capabilities.
type wrong struct {
	rerankv1alpha1connect.UnimplementedRerankServiceHandler
	right  *rerank.Service
	rerank func(context.Context, *request, call) (*response, error)
	caps   func(*rerankv1alpha1.CapabilitiesResponse)
}

func (w wrong) Capabilities(ctx context.Context, r *connect.Request[rerankv1alpha1.CapabilitiesRequest]) (*connect.Response[rerankv1alpha1.CapabilitiesResponse], error) {
	res, err := w.right.Capabilities(ctx, r)
	if err == nil && w.caps != nil {
		w.caps(res.Msg)
	}
	return res, err
}

func (w wrong) Rerank(ctx context.Context, r *request) (*response, error) {
	if w.rerank == nil {
		return w.right.Rerank(ctx, r)
	}
	return w.rerank(ctx, r, w.right.Rerank)
}

type change = func(context.Context, *request, call) (*response, error)

func asked(f func(*rerankv1alpha1.RerankRequest)) change {
	return func(ctx context.Context, r *request, next call) (*response, error) {
		f(r.Msg)
		return next(ctx, r)
	}
}

func answered(f func(*rerankv1alpha1.RerankResponse)) change {
	return func(ctx context.Context, r *request, next call) (*response, error) {
		res, err := next(ctx, r)
		if err == nil {
			f(res.Msg)
		}
		return res, err
	}
}

// onScores changes the value of every score; i is its place.
func onScores(f func(i, n int, v float32) float32) change {
	return answered(func(r *rerankv1alpha1.RerankResponse) {
		for i, s := range r.Scores {
			if v, ok := s.GetResult().(*rerankv1alpha1.Score_Score); ok {
				v.Score = f(i, len(r.Scores), v.Score)
			}
		}
	})
}

// onRefusal answers in another way where the driver refused with reason.
func onRefusal(reason string, to func(context.Context, *request, call, error) (*response, error)) change {
	return func(ctx context.Context, r *request, next call) (*response, error) {
		res, err := next(ctx, r)
		if _, got := rerank.Classify(err); got == reason {
			return to(ctx, r, next, err)
		}
		return res, err
	}
}

func unavailable(context.Context, *request, call, error) (*response, error) {
	return nil, connect.NewError(connect.CodeUnavailable, errors.New("no"))
}

func busyRefusal() error { return refusal.New(connect.CodeResourceExhausted, rerank.ReasonBusy, "") }

// The kit fails a driver that does not hold a rule, in the case that is about the rule.
func TestTheKitCatchesWrongDrivers(t *testing.T) {
	stuck := false
	gate := make(chan struct{}, 1)
	gate <- struct{}{}
	for name, tc := range map[string]struct {
		rerank change
		caps   func(*rerankv1alpha1.CapabilitiesResponse)
		config func(*rerank.Config)
		o      plain.Options
		failed string
	}{
		"an answer with no build": {
			rerank: answered(func(r *rerankv1alpha1.RerankResponse) { r.Build = "" }), failed: "scores_have_the_form",
		},
		"an answer with no engine": {
			rerank: answered(func(r *rerankv1alpha1.RerankResponse) { r.Engine = nil }), failed: "scores_have_the_form",
		},
		"no usage": {
			rerank: answered(func(r *rerankv1alpha1.RerankResponse) { r.Usage = nil }), failed: "scores_have_the_form",
		},
		"a score that is not finite": {
			rerank: onScores(func(int, int, float32) float32 { return float32(math.NaN()) }), failed: "scores_have_the_form",
		},
		"the order upside down": {
			rerank: onScores(func(_, _ int, v float32) float32 { return -v }), failed: "the_right_text_is_above_the_wrong_one",
		},
		"the place counts": {
			rerank: onScores(func(i, _ int, v float32) float32 { return v - float32(i)/4 }),
			failed: "a_shuffle_of_the_candidates_gives_the_same_scores",
		},
		"the scores are of one answer": {
			// Scaled by how many candidates the call has: a candidate alone scores otherwise.
			rerank: onScores(func(_, n int, v float32) float32 { return v / float32(n) }),
			failed: "a_candidate_alone_scores_as_among_others",
		},
		"one bad candidate fails the call": {
			rerank: func(ctx context.Context, r *request, next call) (*response, error) {
				if slices.Contains(r.Msg.Candidates, "") {
					return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("no"))
				}
				return next(ctx, r)
			},
			failed: "an_empty_candidate_is_broken_in_its_score",
		},
		"an empty candidate is scored": {
			rerank: asked(func(q *rerankv1alpha1.RerankRequest) {
				for i, c := range q.Candidates {
					if c == "" {
						q.Candidates[i] = " "
					}
				}
			}),
			failed: "an_empty_candidate_is_broken_in_its_score",
		},
		"a long candidate is cut": {
			rerank: asked(func(q *rerankv1alpha1.RerankRequest) {
				for i, c := range q.Candidates {
					q.Candidates[i] = c[:min(len(c), 500)]
				}
			}),
			failed: "a_candidate_over_a_limit_is_bound_in_its_score",
		},
		"a long question is cut": {
			rerank: asked(func(q *rerankv1alpha1.RerankRequest) { q.Question = q.Question[:min(len(q.Question), 100)] }),
			failed: "a_question_over_a_limit_refuses_the_call",
		},
		"a call over the limits is answered": {
			rerank: asked(func(q *rerankv1alpha1.RerankRequest) { q.Candidates = q.Candidates[:min(len(q.Candidates), 32)] }),
			failed: "a_call_over_a_limit_is_bound",
		},
		"a whole call over a limit is the server's fault": {
			rerank: onRefusal(rerank.ReasonBound, unavailable), failed: "a_call_over_a_limit_is_bound",
		},
		"reach has a default": {
			rerank: asked(func(q *rerankv1alpha1.RerankRequest) {
				if q.AllowedReach == 0 {
					q.AllowedReach = rerankv1alpha1.Reach_REACH_MACHINE
				}
			}),
			failed: "a_wrong_request_is_schema",
		},
		"reach is not held": {
			o: plain.Options{Reach: rerankv1alpha1.Reach_REACH_NETWORK},
			rerank: asked(func(q *rerankv1alpha1.RerankRequest) {
				if q.AllowedReach == rerankv1alpha1.Reach_REACH_MACHINE {
					q.AllowedReach = rerankv1alpha1.Reach_REACH_NETWORK
				}
			}),
			failed: reachCase,
		},
		"other regions are answered": {
			o: plain.Options{Reach: rerankv1alpha1.Reach_REACH_HOSTED}, config: func(c *rerank.Config) { c.Data.Regions = []string{"here-1"} },
			rerank: asked(func(q *rerankv1alpha1.RerankRequest) { q.AllowedRegions = nil }),
			failed: reachCase,
		},
		"never busy": {
			rerank: onRefusal(rerank.ReasonBusy, func(ctx context.Context, r *request, next call, _ error) (*response, error) {
				for {
					res, err := next(ctx, r)
					if _, reason := rerank.Classify(err); reason != rerank.ReasonBusy || ctx.Err() != nil {
						return res, err
					}
					time.Sleep(time.Millisecond)
				}
			}),
			failed: "a_call_over_the_places_is_busy",
		},
		"a call that was given up keeps its place": {
			rerank: func(ctx context.Context, r *request, next call) (*response, error) {
				<-gate
				was := stuck
				gate <- struct{}{}
				if was {
					return nil, busyRefusal()
				}
				res, err := next(ctx, r)
				if ctx.Err() != nil {
					<-gate
					stuck = true
					gate <- struct{}{}
				}
				return res, err
			},
			failed: "a_call_that_is_given_up_leaves_the_driver_working",
		},
		"a refusal repeats the request": {
			rerank: func(ctx context.Context, r *request, next call) (*response, error) {
				res, err := next(ctx, r)
				if err != nil {
					return nil, connect.NewError(connect.CodeOf(err), errors.New(r.Msg.Question+strings.Join(r.Msg.Candidates, " ")))
				}
				return res, nil
			},
			failed: "a_refusal_holds_nothing_of_the_request",
		},
		"no score_check": {
			caps: func(c *rerankv1alpha1.CapabilitiesResponse) { c.ScoreCheck = 0 }, failed: "capabilities_are_set",
		},
		"a failed check is told as engine": {
			o: plain.Options{Check: plain.CheckWrong}, rerank: onRefusal(rerank.ReasonDenied, unavailable), failed: failedCase,
		},
		"a denial with no attempt": {
			o: plain.Options{Check: plain.CheckWrong},
			rerank: onRefusal(rerank.ReasonDenied, func(context.Context, *request, call, error) (*response, error) {
				return nil, refusal.New(connect.CodePermissionDenied, rerank.ReasonDenied, "")
			}),
			failed: failedCase,
		},
		"a failed check in a run that expects none": {
			o: plain.Options{Check: plain.CheckWrong}, failed: "capabilities_are_set",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tc.o.Delay = delay
			c := plain.Config(tc.o)
			if tc.config != nil {
				tc.config(&c)
			}
			o := options()
			// A run that expects the check to fail is one whose stand-in is about the denial.
			o.FailedCheck = tc.failed == failedCase
			failed, _ := run(t, name, wrong{right: service(t, c), rerank: tc.rerank, caps: tc.caps}, o)
			if !slices.Contains(failed, tc.failed) {
				t.Errorf("failed cases %q, want %s among them", failed, tc.failed)
			}
		})
	}
}
