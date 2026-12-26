package conformance_test

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	"atoom.id/embed"
	"atoom.id/embed/conformance"
	"atoom.id/embed/conformance/plain"
	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
	"atoom.id/embed/gen/atoom/embed/v1alpha1/embedv1alpha1connect"
	"atoom.id/model"
)

const delay = 10 * time.Millisecond

func options() conformance.Options {
	return conformance.Options{BusyWait: 5 * time.Second, CallTimeout: 30 * time.Second}
}

func run(t *testing.T, path string, svc embedv1alpha1connect.EmbedServiceHandler, o conformance.Options) (failed, skipped []string) {
	t.Helper()
	c, stop := conformance.InProcess(embed.NewHandler(svc, model.Upload{}))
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

func service(t *testing.T, c embed.Config) *embed.Service {
	t.Helper()
	s, err := embed.New(c)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

const (
	reachCase  = "a_wider_reach_than_allowed_is_refused"
	failedCase = "a_failed_space_check_denies_every_call"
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
		"network":        {plain.Options{Reach: embedv1alpha1.Reach_REACH_NETWORK}, false, []string{failedCase}},
		"hosted":         {plain.Options{Reach: embedv1alpha1.Reach_REACH_HOSTED}, false, []string{failedCase}},
		"unchecked":      {plain.Options{Check: plain.CheckNone}, false, []string{reachCase, failedCase}},
		"a failed check": {plain.Options{Check: plain.CheckWrong}, true, allButDenial},
	} {
		t.Run(name, func(t *testing.T) {
			tc.o.Delay = delay
			c := plain.Config(tc.o)
			if tc.o.Reach == embedv1alpha1.Reach_REACH_HOSTED {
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
	request  = connect.Request[embedv1alpha1.EmbedRequest]
	response = connect.Response[embedv1alpha1.EmbedResponse]
	call     = func(context.Context, *request) (*response, error)
)

// wrong is the test driver with one thing changed around its Embed.
type wrong struct {
	embedv1alpha1connect.UnimplementedEmbedServiceHandler
	right *embed.Service
	embed func(context.Context, *request, call) (*response, error)
}

func (w wrong) Capabilities(ctx context.Context, r *connect.Request[embedv1alpha1.CapabilitiesRequest]) (*connect.Response[embedv1alpha1.CapabilitiesResponse], error) {
	return w.right.Capabilities(ctx, r)
}

func (w wrong) Embed(ctx context.Context, r *request) (*response, error) {
	if w.embed == nil {
		return w.right.Embed(ctx, r)
	}
	return w.embed(ctx, r, w.right.Embed)
}

type change = func(context.Context, *request, call) (*response, error)

func asked(f func(*embedv1alpha1.EmbedRequest)) change {
	return func(ctx context.Context, r *request, next call) (*response, error) {
		f(r.Msg)
		return next(ctx, r)
	}
}

func answered(f func(*embedv1alpha1.EmbedResponse)) change {
	return func(ctx context.Context, r *request, next call) (*response, error) {
		res, err := next(ctx, r)
		if err == nil {
			f(res.Msg)
		}
		return res, err
	}
}

// onVectors changes the values of every vector.
func onVectors(f func([]float32) []float32) change {
	return answered(func(r *embedv1alpha1.EmbedResponse) {
		for _, it := range r.Items {
			if v := it.GetVector(); v != nil {
				v.Values = f(v.Values)
			}
		}
	})
}

// onRefusal answers in another way where the driver refused with reason.
func onRefusal(reason string, to func(context.Context, *request, call, error) (*response, error)) change {
	return func(ctx context.Context, r *request, next call) (*response, error) {
		res, err := next(ctx, r)
		if _, got := embed.Classify(err); got == reason {
			return to(ctx, r, next, err)
		}
		return res, err
	}
}

func unavailable(context.Context, *request, call, error) (*response, error) {
	return nil, connect.NewError(connect.CodeUnavailable, errors.New("no"))
}

func busyRefusal() error { return refusal.New(connect.CodeResourceExhausted, embed.ReasonBusy, "") }

type noCount struct{ *plain.Server }

func (noCount) Tokens(context.Context, string) (uint64, error) { return 1, nil }

// The kit fails a driver that does not hold a rule, in the case that is about the rule.
func TestTheKitCatchesWrongDrivers(t *testing.T) {
	// Places that the two roles share.
	shared := make(chan struct{}, 2)
	var stuck bool
	gate := make(chan struct{}, 1)
	gate <- struct{}{}

	for name, tc := range map[string]struct {
		embed  change
		config func(*embed.Config)
		o      plain.Options
		failed string
	}{
		"items in another order": {
			embed:  answered(func(r *embedv1alpha1.EmbedResponse) { slices.Reverse(r.Items) }),
			failed: "item_i_belongs_to_text_i",
		},
		"one bad text fails the call": {
			embed: func(ctx context.Context, r *request, next call) (*response, error) {
				if slices.Contains(r.Msg.Texts, "") {
					return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("no"))
				}
				return next(ctx, r)
			},
			failed: "an_empty_text_is_broken_in_its_item",
		},
		"an empty text is embedded": {
			embed: asked(func(q *embedv1alpha1.EmbedRequest) {
				for i, t := range q.Texts {
					if t == "" {
						q.Texts[i] = " "
					}
				}
			}),
			failed: "an_empty_text_is_broken_in_its_item",
		},
		"long texts are cut": {
			embed: asked(func(q *embedv1alpha1.EmbedRequest) {
				for i, t := range q.Texts {
					q.Texts[i] = t[:min(len(t), 1000)]
				}
			}),
			failed: "nothing_is_cut",
		},
		"tokens are not counted": {
			config: func(c *embed.Config) { c.Backend = noCount{c.Backend.(*plain.Server)} },
			failed: "a_text_over_a_limit_is_bound_in_its_item",
		},
		"a whole call over a limit is the server's fault": {
			embed: onRefusal(embed.ReasonBound, unavailable), failed: "a_call_over_a_limit_is_bound",
		},
		"no role is documents": {
			embed: asked(func(q *embedv1alpha1.EmbedRequest) {
				if q.Role == 0 {
					q.Role = embedv1alpha1.Role_ROLE_DOCUMENT
				}
			}),
			failed: "a_wrong_request_is_schema",
		},
		"reach has a default": {
			embed: asked(func(q *embedv1alpha1.EmbedRequest) {
				if q.AllowedReach == 0 {
					q.AllowedReach = embedv1alpha1.Reach_REACH_MACHINE
				}
			}),
			failed: "a_wrong_request_is_schema",
		},
		"reach is not held": {
			o: plain.Options{Reach: embedv1alpha1.Reach_REACH_NETWORK},
			embed: asked(func(q *embedv1alpha1.EmbedRequest) {
				if q.AllowedReach == embedv1alpha1.Reach_REACH_MACHINE {
					q.AllowedReach = embedv1alpha1.Reach_REACH_NETWORK
				}
			}),
			failed: reachCase,
		},
		"a vector is not of length 1": {
			embed: onVectors(func(v []float32) []float32 { v[0] += 2; return v }), failed: "vectors_have_the_form",
		},
		"a vector is short": {
			embed: onVectors(func(v []float32) []float32 { return v[1:] }), failed: "vectors_have_the_form",
		},
		"a vector is not finite": {
			embed:  onVectors(func(v []float32) []float32 { v[0] = float32(math.NaN()); return v }),
			failed: "vectors_have_the_form",
		},
		"no usage": {
			embed: answered(func(r *embedv1alpha1.EmbedResponse) { r.Usage = nil }), failed: "vectors_have_the_form",
		},
		"another space in an answer": {
			embed:  answered(func(r *embedv1alpha1.EmbedResponse) { r.Space = "emb1-0000000000000000" }),
			failed: "vectors_have_the_form",
		},
		"documents go in one piece": {
			o: plain.Options{Piece: 1000}, failed: "a_question_passes_the_bulk_work",
		},
		"never busy": {
			embed: onRefusal(embed.ReasonBusy, func(ctx context.Context, r *request, next call, _ error) (*response, error) {
				for {
					res, err := next(ctx, r)
					if _, reason := embed.Classify(err); reason != embed.ReasonBusy || ctx.Err() != nil {
						return res, err
					}
					time.Sleep(time.Millisecond)
				}
			}),
			failed: "a_call_over_the_places_is_busy",
		},
		"both roles share their places": {
			embed: func(ctx context.Context, r *request, next call) (*response, error) {
				select {
				case shared <- struct{}{}:
					defer func() { <-shared }()
					return next(ctx, r)
				default:
					return nil, busyRefusal()
				}
			},
			failed: "a_call_over_the_places_is_busy",
		},
		"a call that was given up keeps its place": {
			embed: func(ctx context.Context, r *request, next call) (*response, error) {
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
			embed: func(ctx context.Context, r *request, next call) (*response, error) {
				res, err := next(ctx, r)
				if err != nil {
					return nil, connect.NewError(connect.CodeOf(err), errors.New(r.Msg.Texts[0]))
				}
				return res, nil
			},
			failed: "a_refusal_holds_nothing_of_the_request",
		},
		"a failed check is told as engine": {
			o: plain.Options{Check: plain.CheckWrong}, embed: onRefusal(embed.ReasonDenied, unavailable), failed: failedCase,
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
			o.FailedCheck = name == "a failed check is told as engine"
			failed, _ := run(t, name, wrong{right: service(t, c), embed: tc.embed}, o)
			if !slices.Contains(failed, tc.failed) {
				t.Errorf("failed cases %q, want %s among them", failed, tc.failed)
			}
		})
	}
}
