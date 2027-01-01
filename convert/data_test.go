package convert_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/common/codec"
	"atoom.id/common/refusal"
	"atoom.id/convert"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
)

type oneJob struct{ fail error }

func (j *oneJob) Write(p []byte) (int, error) { return len(p), nil }
func (j *oneJob) Close() error                { return nil }
func (j *oneJob) Convert(context.Context) (*convertv1alpha1.ConvertResponse, error) {
	if j.fail != nil {
		return nil, j.fail
	}
	return &convertv1alpha1.ConvertResponse{}, nil
}

type gated struct {
	convertv1alpha1connect.UnimplementedConvertServiceHandler
	gate *convert.Gate
	job  *oneJob
}

func (g gated) Convert(ctx context.Context, s *connect.ClientStream[convertv1alpha1.ConvertRequest]) (*connect.Response[convertv1alpha1.ConvertResponse], error) {
	res, err := g.gate.Do(ctx, s, func(*convertv1alpha1.Source) (convert.Job, error) { return g.job, nil })
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// send makes one call through a gate and gives the error.
func send(t *testing.T, data *convertv1alpha1.DataFlow, src *convertv1alpha1.Source, fail error, host ...connect.HandlerOption) error {
	t.Helper()
	var opts []convert.GateOption
	if data != nil {
		opts = append(opts, convert.WithData(data))
	}
	gate, err := convert.NewGate([]string{"a/b"}, &convertv1alpha1.Limits{InputBytes: 10, Concurrency: 1, TextBytes: 1 << 10}, opts...)
	if err != nil {
		t.Fatal(err)
	}
	path, h := convert.NewHandler(gated{gate: gate, job: &oneJob{fail: fail}}, convert.Upload{}, host...)
	mux := http.NewServeMux()
	mux.Handle(path, h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	src.Size, src.MediaType = 1, "a/b"
	_, err = convert.Send(t.Context(), convertv1alpha1connect.NewConvertServiceClient(srv.Client(), srv.URL), src, strings.NewReader("x"))
	return err
}

// A source without a reach, as a host of an earlier release sends, is taken by a driver that stays on its machine and by no other.
func TestTheGateHoldsTheReach(t *testing.T) {
	const (
		machine = convertv1alpha1.Reach_REACH_MACHINE
		network = convertv1alpha1.Reach_REACH_NETWORK
		hosted  = convertv1alpha1.Reach_REACH_HOSTED
	)
	away := func(r convertv1alpha1.Reach, regions ...string) *convertv1alpha1.DataFlow {
		return &convertv1alpha1.DataFlow{Reach: r, Regions: regions}
	}
	for name, c := range map[string]struct {
		data    *convertv1alpha1.DataFlow
		allowed convertv1alpha1.Reach
		regions []string
		reason  string
		field   string
		host    connect.HandlerOption
	}{
		"an earlier host, a driver that says nothing": {},
		"an earlier host, a driver on its machine":    {data: away(machine)},
		"an earlier host, a driver on the network":    {data: away(network), reason: "reach", field: "source.allowed_reach"},
		"network allowed, hosted driver":              {data: away(hosted), allowed: network, reason: "reach", field: "source.allowed_reach"},
		"hosted allowed, network driver":              {data: away(network), allowed: hosted},
		"an unknown reach":                            {data: away(machine), allowed: 9, reason: codec.ReasonUnknownName, field: "source.allowed_reach"},
		"an unknown reach, a host that ignores them":  {data: away(machine), allowed: 9, host: codec.IgnoreUnknown(), reason: "schema", field: "source.allowed_reach"},
		"a region that is allowed":                    {data: away(hosted, "eu-1"), allowed: hosted, regions: []string{"eu-1", "eu-2"}},
		"a region that is not":                        {data: away(hosted, "eu-1", "us-1"), allowed: hosted, regions: []string{"eu-1"}, reason: "reach", field: "source.allowed_regions"},
		"regions that are not stated":                 {data: away(hosted), allowed: hosted, regions: []string{"eu-1"}, reason: "reach", field: "source.allowed_regions"},
		"regions, and a driver that is not hosted":    {data: away(network), allowed: network, regions: []string{"eu-1"}},
	} {
		t.Run(name, func(t *testing.T) {
			var host []connect.HandlerOption
			if c.host != nil {
				host = append(host, c.host)
			}
			err := send(t, c.data, &convertv1alpha1.Source{AllowedReach: c.allowed, AllowedRegions: c.regions}, nil, host...)
			if c.reason == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			reason, _ := refusal.Reason(err)
			field, _ := refusal.FieldPath(err)
			if reason != c.reason || field != c.field {
				t.Fatalf("reason %q at %q (%v), want %q at %q", reason, field, err, c.reason, c.field)
			}
		})
	}
}

// The new reasons of a job keep their codes, their class and the Attempt detail; a job's refusal without one has none.
func TestARefusalOfAModelCarriesItsAttempt(t *testing.T) {
	tokens := uint64(12)
	attempt := &convertv1alpha1.Attempt{Build: "b", Usage: &convertv1alpha1.Usage{InputTokens: &tokens}}
	for reason, want := range map[string]struct {
		class convert.Class
		code  connect.Code
	}{
		convert.ReasonDeclined: {convert.Never, connect.CodeFailedPrecondition},
		convert.ReasonQuota:    {convert.Pace, connect.CodeResourceExhausted},
		convert.ReasonDenied:   {convert.Denied, connect.CodePermissionDenied},
	} {
		err := send(t, nil, &convertv1alpha1.Source{}, convert.RefuseSent(reason, attempt))
		class, got := convert.Classify(err)
		a, ok := convert.AttemptOf(err)
		if got != reason || class != want.class || connect.CodeOf(err) != want.code || !ok || a.GetUsage().GetInputTokens() != 12 {
			t.Errorf("%s: class %d, code %s, attempt %v: %v", reason, class, connect.CodeOf(err), a, err)
		}
		if _, ok := convert.AttemptOf(send(t, nil, &convertv1alpha1.Source{}, convert.Refuse(reason))); ok {
			t.Errorf("%s: an attempt where nothing was sent", reason)
		}
	}
}
