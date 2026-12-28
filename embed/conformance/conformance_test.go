package conformance_test

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"sync"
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
	reachCase         = "a_wider_reach_than_allowed_is_refused"
	failedCase        = "a_failed_space_check_denies_every_call"
	pictureReachCase  = "a_wider_reach_than_allowed_is_refused_for_a_picture"
	failedPictureCase = "a_failed_picture_check_denies_pictures_only"
)

// pictureCases are the cases of pictures, the last of the suite.
func pictureCases() []string {
	all := conformance.Cases()
	return all[slices.Index(all, failedCase)+1:]
}

// without are names without the ones in skip.
func without(names []string, skip ...string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(n string) bool { return slices.Contains(skip, n) })
}

// The test driver holds to every case, as it can be started.
func TestThePlainDriverPasses(t *testing.T) {
	allButDenial := without(conformance.Cases()[1:], failedCase)
	machine := []string{reachCase, failedCase, pictureReachCase, failedPictureCase}
	beyond := []string{failedCase, failedPictureCase}
	for name, tc := range map[string]struct {
		o       plain.Options
		failed  bool
		skipped []string
	}{
		"machine":        {plain.Options{}, false, machine},
		"network":        {plain.Options{Reach: embedv1alpha1.Reach_REACH_NETWORK}, false, beyond},
		"hosted":         {plain.Options{Reach: embedv1alpha1.Reach_REACH_HOSTED}, false, beyond},
		"unchecked":      {plain.Options{Check: plain.CheckNone, PictureCheck: plain.CheckNone}, false, machine},
		"a failed check": {plain.Options{Check: plain.CheckWrong}, true, allButDenial},
		"a failed picture check": {
			plain.Options{PictureCheck: plain.CheckWrong}, false,
			append([]string{reachCase, failedCase}, without(pictureCases(), failedPictureCase)...),
		},
		"no pictures": {
			plain.Options{NoPictures: true}, false, append([]string{reachCase, failedCase}, pictureCases()...),
		},
	} {
		t.Run(name, func(t *testing.T) {
			tc.o.Delay = delay
			c := plain.Config(tc.o)
			if tc.o.Reach == embedv1alpha1.Reach_REACH_HOSTED {
				c.Data.Regions = []string{"here-1"}
			}
			o := options()
			o.FailedCheck = tc.failed
			o.FailedPictureCheck = tc.o.PictureCheck == plain.CheckWrong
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

// wrong is the test driver with one thing changed around its Embed or in its Capabilities.
type wrong struct {
	embedv1alpha1connect.UnimplementedEmbedServiceHandler
	right *embed.Service
	embed func(context.Context, *request, call) (*response, error)
	caps  func(*embedv1alpha1.CapabilitiesResponse)
	blind bool // EmbedPicture is unimplemented, whatever Capabilities say
}

func (w wrong) Capabilities(ctx context.Context, r *connect.Request[embedv1alpha1.CapabilitiesRequest]) (*connect.Response[embedv1alpha1.CapabilitiesResponse], error) {
	res, err := w.right.Capabilities(ctx, r)
	if err == nil && w.caps != nil {
		w.caps(res.Msg)
	}
	return res, err
}

func (w wrong) EmbedPicture(ctx context.Context, s *connect.ClientStream[embedv1alpha1.EmbedPictureRequest]) (*connect.Response[embedv1alpha1.EmbedPictureResponse], error) {
	if w.blind {
		return w.UnimplementedEmbedServiceHandler.EmbedPicture(ctx, s)
	}
	return w.right.EmbedPicture(ctx, s)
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

// counted is the test driver's server with another count of tokens.
type counted struct {
	*plain.Server
	count func(words uint64) uint64
}

func (c counted) Tokens(ctx context.Context, text string) (uint64, error) {
	n, err := c.Server.Tokens(ctx, text)
	return c.count(n), err
}

// A driver whose tokens are not words: the case looks for a text the driver takes, and says so when there is none.
func TestNothingIsCutFindsItsSize(t *testing.T) {
	const cut = "nothing_is_cut"
	two := func(n uint64) uint64 { return 2 * n }
	for name, tc := range map[string]struct {
		count         func(uint64) uint64
		embed         change
		failed, skips bool
	}{
		"two tokens a word": {count: two},
		"and cuts long texts": {count: two, failed: true, embed: asked(func(q *embedv1alpha1.EmbedRequest) {
			for i, t := range q.Texts {
				q.Texts[i] = t[:min(len(t), 500)]
			}
		})},
		"takes no long text": {count: func(n uint64) uint64 {
			if n > 1 && n < 600 {
				return 1000
			}
			return n
		}, skips: true},
	} {
		c := plain.Config(plain.Options{Delay: delay})
		c.Backend = counted{c.Backend.(*plain.Server), tc.count}
		c.Reference = nil
		failed, skipped := run(t, name, wrong{right: service(t, c), embed: tc.embed}, options())
		if slices.Contains(failed, cut) != tc.failed || slices.Contains(skipped, cut) != tc.skips {
			t.Errorf("%s: failed %q, skipped %q", name, failed, skipped)
		}
	}
}

// The kit fails a driver that does not hold a rule, in the case that is about the rule.
func TestTheKitCatchesWrongDrivers(t *testing.T) {
	// Places that the two roles share.
	shared := make(chan struct{}, 2)
	var stuck bool
	gate := make(chan struct{}, 1)
	gate <- struct{}{}

	// What the two stand-ins with a memory have seen.
	var mu sync.Mutex
	seen := map[string]int{}
	times := func(q *embedv1alpha1.EmbedRequest) int {
		mu.Lock()
		defer mu.Unlock()
		key := q.GetRole().String() + "/" + strings.Join(q.GetTexts(), "/")
		seen[key]++
		return seen[key]
	}

	for name, tc := range map[string]struct {
		embed  change
		caps   func(*embedv1alpha1.CapabilitiesResponse)
		config func(*embed.Config)
		o      plain.Options
		failed string
		blind  bool
	}{
		"pictures are said and not taken": {blind: true, failed: "a_picture_has_a_vector_of_the_form"},
		"no picture_check": {
			caps: func(c *embedv1alpha1.CapabilitiesResponse) { c.PictureCheck = 0 }, failed: "capabilities_are_set",
		},
		"no limits of pictures": {
			caps: func(c *embedv1alpha1.CapabilitiesResponse) { c.Limits.PictureBytes = 0 }, failed: "capabilities_are_set",
		},
		"a failed picture check in a run that expects none": {
			o: plain.Options{PictureCheck: plain.CheckWrong}, failed: "capabilities_are_set",
		},
		"an answer with no build": {
			embed: answered(func(r *embedv1alpha1.EmbedResponse) { r.Build = "" }), failed: "vectors_have_the_form",
		},
		"an answer with no engine": {
			embed: answered(func(r *embedv1alpha1.EmbedResponse) { r.Engine = nil }), failed: "vectors_have_the_form",
		},
		"the same text twice gives another vector": {
			embed: func(ctx context.Context, r *request, next call) (*response, error) {
				res, err := next(ctx, r)
				if err == nil && slices.Equal(r.Msg.Texts, []string{"the cat sat on the mat"}) && times(r.Msg) == 2 {
					slices.Reverse(res.Msg.Items[0].GetVector().Values)
				}
				return res, err
			},
			failed: "item_i_belongs_to_text_i",
		},
		"a call over the limits is answered": {
			embed:  asked(func(q *embedv1alpha1.EmbedRequest) { q.Texts = q.Texts[:min(len(q.Texts), 32)] }),
			failed: "a_call_over_a_limit_is_bound",
		},
		"other regions are answered": {
			o: plain.Options{Reach: embedv1alpha1.Reach_REACH_HOSTED}, config: func(c *embed.Config) { c.Data.Regions = []string{"here-1"} },
			embed:  asked(func(q *embedv1alpha1.EmbedRequest) { q.AllowedRegions = nil }),
			failed: reachCase,
		},
		"no space_check": {
			caps:   func(c *embedv1alpha1.CapabilitiesResponse) { c.SpaceCheck = 0 },
			failed: "capabilities_are_set",
		},
		"a denial with no attempt": {
			o: plain.Options{Check: plain.CheckWrong},
			embed: onRefusal(embed.ReasonDenied, func(context.Context, *request, call, error) (*response, error) {
				return nil, refusal.New(connect.CodePermissionDenied, embed.ReasonDenied, "")
			}),
			failed: failedCase,
		},
		"a repeated call after a failed check is answered": {
			o: plain.Options{Check: plain.CheckWrong},
			embed: func(ctx context.Context, r *request, next call) (*response, error) {
				if slices.Equal(r.Msg.Texts, []string{"a text"}) && times(r.Msg) > 1 {
					return connect.NewResponse(&embedv1alpha1.EmbedResponse{}), nil
				}
				return next(ctx, r)
			},
			failed: failedCase,
		},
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
					return nil, connect.NewError(connect.CodeOf(err), errors.New(strings.Join(r.Msg.Texts, " ")))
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
			// A run that expects the check to fail is one whose stand-in is about the denial.
			o.FailedCheck = tc.failed == failedCase
			failed, _ := run(t, name, wrong{right: service(t, c), embed: tc.embed, caps: tc.caps, blind: tc.blind}, o)
			if !slices.Contains(failed, tc.failed) {
				t.Errorf("failed cases %q, want %s among them", failed, tc.failed)
			}
		})
	}
}
