package otel

import (
	"context"
	"encoding/hex"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"atoom.id/common/call"
	"atoom.id/common/codec"
	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/common/observe"
)

// The table of procedures is what the .proto files of the repository say, no more and no less.
func TestTheProceduresAreThoseOfTheProtos(t *testing.T) {
	pkg := regexp.MustCompile(`(?m)^package\s+([a-z0-9_.]+);`)
	block := regexp.MustCompile(`^service\s+(\w+)`)
	rpc := regexp.MustCompile(`^\s*rpc\s+(\w+)\s*\(`)
	found := map[string]bool{}
	err := filepath.WalkDir("..", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "testdata" || d.Name() == "target" || d.Name() != ".." && strings.HasPrefix(d.Name(), ".")) {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(p, ".proto") {
			return nil
		}
		b, err := os.ReadFile(p) //nolint:gosec // a .proto file of the repository
		if err != nil {
			return err
		}
		m := pkg.FindSubmatch(b)
		if m == nil || !strings.HasPrefix(string(m[1]), "atoom.") {
			return nil
		}
		service := ""
		for _, line := range strings.Split(string(b), "\n") {
			if s := block.FindStringSubmatch(line); s != nil {
				service = string(m[1]) + "." + s[1]
			}
			if r := rpc.FindStringSubmatch(line); r != nil {
				found[service+"/"+r[1]] = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	table := atoomProcedures()
	for p := range found {
		if !table[p] {
			t.Errorf("%s is in a .proto and not in procedures.go", p)
		}
	}
	for p := range table {
		if !found[p] {
			t.Errorf("%s is in procedures.go and in no .proto", p)
		}
	}
	if len(found) < 100 {
		t.Errorf("only %d procedures were read", len(found))
	}
}

func TestTheClassOfAProcedure(t *testing.T) {
	for p, want := range map[string]portClass{
		"atoom.store.v1alpha1.ItemService/Get": classFast, "atoom.embed.v1alpha1.EmbedService/Embed": classModel,
		"atoom.convert.v1alpha1.ConvertService/Draw": classModel, "atoom.key.v1alpha1.KeyStoreService/Sign": classKey,
		"atoom.key.card.v1alpha1.CardService/MakeKey": classKey, "atoom.seal.v1alpha1.SealService/Open": classKey,
		"atoom.token.v1alpha1.TokenService/Sign": classKey, "atoom.key.v9.NewService/NotInTheList": classKey,
		"atoom.key.pinrelease.v1alpha1.PinReleaseService/Begin": classPINRelease, "host.v1.Service/Call": classFast,
	} {
		if got := classOf(p); got != want {
			t.Errorf("%s: class %d, want %d", p, got, want)
		}
	}
}

func TestTheNamesOfAPortsAreChecked(t *testing.T) {
	many := make([]string, maxHostProcedures+1)
	for i := range many {
		many[i] = "host.v1.Service/M" + strings.Repeat("x", i)
	}
	for name, p := range map[string]Ports{
		"a service that is not atoom's": {Serves: []string{"host.v1.Service"}},
		"too many of a host":            {Calls: many},
	} {
		if _, err := Start(context.Background(), Options{Service: "atoom-test", Ports: &p}); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
	r, err := (&Ports{Serves: []string{"atoom.embed.v1alpha1.EmbedService", "/host.v1.Service/Call"}, Calls: many[:200]}).resolve()
	if err != nil {
		t.Fatal(err)
	}
	if !r.known["host.v1.Service/Call"] || !slices.Contains(r.serves, "atoom.embed.v1alpha1.EmbedService/EmbedPicture") {
		t.Errorf("serves %v", r.serves)
	}
}

const (
	embedProcedure   = "/atoom.embed.v1alpha1.EmbedService/Embed"
	storeProcedure   = "/atoom.store.v1alpha1.ItemService/Get"
	signProcedure    = "/atoom.key.v1alpha1.KeyStoreService/Sign"
	releaseProcedure = "/atoom.key.pinrelease.v1alpha1.PinReleaseService/Begin"
	hostProcedure    = "/host.v1.Service/Call"
	strangeProcedure = "/stranger.v1.Service/Call"
)

var allProcedures = []string{embedProcedure, storeProcedure, signProcedure, releaseProcedure, hostProcedure, strangeProcedure}

// seen is what the last handler got.
type seen struct {
	header http.Header
}

// port serves every procedure of the test with the handler options of a port. A request whose reason is set fails with it, and with
// its field_path as the text of the error.
func port(t *testing.T, last *seen, inProcess bool) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	for _, p := range allProcedures {
		mux.Handle(p, connect.NewUnaryHandler(p, func(_ context.Context, req *connect.Request[commonv1alpha1.Refusal]) (*connect.Response[commonv1alpha1.Refusal], error) {
			last.header = req.Header().Clone()
			if reason := req.Msg.GetReason(); reason != "" {
				// As refusal.New, with a text of its own, which must be found nowhere.
				cerr := connect.NewError(connect.CodeAborted, errors.New(req.Msg.GetFieldPath()))
				detail, err := connect.NewErrorDetail(&commonv1alpha1.Refusal{Reason: reason})
				if err != nil {
					return nil, err
				}
				cerr.AddDetail(detail)
				return nil, cerr
			}
			return connect.NewResponse(&commonv1alpha1.Refusal{}), nil
		}, codec.HandlerOptions()...))
	}
	s := httptest.NewUnstartedServer(mux)
	if inProcess {
		s.Config.BaseContext = func(net.Listener) context.Context { return observe.Silence(context.Background()) }
	}
	s.Start()
	t.Cleanup(s.Close)
	return s
}

func invoke(ctx context.Context, s *httptest.Server, procedure, reason, text string) error {
	c := connect.NewClient[commonv1alpha1.Refusal, commonv1alpha1.Refusal](s.Client(), s.URL+procedure, call.ClientOptions()...)
	_, err := c.CallUnary(ctx, connect.NewRequest(&commonv1alpha1.Refusal{Reason: reason, FieldPath: text}))
	return err
}

func page(t *testing.T, tel *Telemetry) string {
	t.Helper()
	rec := httptest.NewRecorder()
	tel.MetricsHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("the page is %d: %s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

func TestTheCallsOfThePortsAreCounted(t *testing.T) {
	c, s := collect(t)
	clean(t, map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": s.URL})
	errs := &lines{}
	tel := start(t, Options{Prometheus: true, Stderr: errs.handler(), Ports: &Ports{
		Serves: []string{"atoom.embed.v1alpha1.EmbedService", "atoom.key.v1alpha1.KeyStoreService"},
		Calls:  []string{"atoom.key.pinrelease.v1alpha1.PinReleaseService", hostProcedure},
	}})

	// Everything known is there at 0 before the first call.
	before := page(t, tel)
	for _, want := range []string{
		`atoom_rpc_active{atoom_side="server",rpc_method="atoom.embed.v1alpha1.EmbedService/Embed"} 0`,
		`atoom_rpc_errors_total{atoom_side="server",error_type="internal",rpc_method="atoom.embed.v1alpha1.EmbedService/Embed"} 0`,
		`atoom_rpc_duration_count_total{atoom_outcome="ok",atoom_side="server",rpc_method="atoom.key.v1alpha1.KeyStoreService/Sign",rpc_system_name="connectrpc"} 0`,
		`atoom_pinrelease_calls_total{atoom_outcome="refused"} 0`,
		`atoom_rpc_active{atoom_side="client",rpc_method="host.v1.Service/Call"} 0`,
	} {
		if !strings.Contains(before, want) {
			t.Errorf("before the first call, no %q in\n%s", want, before)
		}
	}

	var last seen
	server := port(t, &last, false)
	ctx := context.Background()
	for _, p := range allProcedures {
		if err := invoke(ctx, server, p, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{embedProcedure, signProcedure, releaseProcedure} {
		if err := invoke(ctx, server, p, "version", canary); err == nil {
			t.Fatal("the call did not fail")
		}
	}
	after := page(t, tel)
	for _, want := range []string{
		// The ladder of a model and the fast one, each on its own.
		`rpc_server_call_duration_seconds_bucket{atoom_outcome="ok",rpc_method="atoom.embed.v1alpha1.EmbedService/Embed",rpc_system_name="connectrpc",le="900"} 1`,
		`rpc_client_call_duration_seconds_bucket{atoom_outcome="conflict",rpc_method="atoom.embed.v1alpha1.EmbedService/Embed",rpc_system_name="connectrpc",le="900"} 1`,
		`rpc_server_call_duration_seconds_bucket{atoom_outcome="ok",rpc_method="atoom.store.v1alpha1.ItemService/Get",rpc_system_name="connectrpc",le="5"} 1`,
		`rpc_client_call_duration_seconds_count{atoom_outcome="ok",rpc_method="host.v1.Service/Call",rpc_system_name="connectrpc"} 1`,
		`rpc_server_call_duration_seconds_count{atoom_outcome="ok",rpc_method="other",rpc_system_name="connectrpc"} 1`,
		`atoom_rpc_errors_total{atoom_side="server",error_type="version",rpc_method="atoom.embed.v1alpha1.EmbedService/Embed"} 1`,
		`atoom_rpc_errors_total{atoom_side="client",error_type="version",rpc_method="atoom.key.v1alpha1.KeyStoreService/Sign"} 1`,
		`atoom_rpc_duration_buckets_total{atoom_outcome="ok",atoom_side="server",le="+Inf",rpc_method="atoom.key.v1alpha1.KeyStoreService/Sign",rpc_system_name="connectrpc"} 1`,
		`atoom_rpc_duration_count_total{atoom_outcome="conflict",atoom_side="client",rpc_method="atoom.key.v1alpha1.KeyStoreService/Sign",rpc_system_name="connectrpc"} 1`,
		// The PIN release: by outcome, on both sides together.
		`atoom_pinrelease_calls_total{atoom_outcome="ok"} 2`,
		`atoom_pinrelease_calls_total{atoom_outcome="refused"} 2`,
		`atoom_rpc_active{atoom_side="server",rpc_method="atoom.embed.v1alpha1.EmbedService/Embed"} 0`,
	} {
		if !strings.Contains(after, want) {
			t.Errorf("no %q in\n%s", want, after)
		}
	}
	for _, line := range strings.Split(after, "\n") {
		// No histogram and no sum for keys; nothing at all but the count for the PIN release.
		if strings.HasPrefix(line, "rpc_") && (strings.Contains(line, "atoom.key.") || strings.Contains(line, "atoom.seal.")) {
			t.Errorf("a histogram of a key port: %s", line)
		}
		if strings.Contains(line, "pinrelease.") {
			t.Errorf("the PIN release by procedure: %s", line)
		}
		if strings.Contains(line, "stranger") || strings.Contains(line, canary) || strings.Contains(line, "_min") || strings.Contains(line, "_max") {
			t.Errorf("line: %s", line)
		}
	}
	tel.Shutdown(ctx)
	if sent := string(c.all()); strings.Contains(sent, canary) || strings.Contains(sent, "stranger") || !strings.Contains(sent, "atoom.rpc.errors") {
		t.Error("what was sent holds the text of an error or a name of a caller, or no counter")
	}
	if strings.Contains(errs.String(), canary) {
		t.Errorf("stderr holds the text of an error: %s", errs.String())
	}
	// Shutdown took the observer out.
	if _, done := observe.Start(ctx, observe.Op{Procedure: "a.B/C"}); done != nil {
		t.Error("the observer is still connected")
	}
}

func TestNothingIsConnectedWhenNothingIsCollected(t *testing.T) {
	clean(t, nil)
	start(t, Options{Ports: &Ports{}})
	if _, done := observe.Start(context.Background(), observe.Op{Procedure: "a.B/C"}); done != nil {
		t.Error("an observer is connected without an address and without a page")
	}
}

// spans returns the spans that the collector got.
func spans(t *testing.T, c *recorder) []*tracepb.Span {
	t.Helper()
	var out []*tracepb.Span
	for _, r := range c.requests() {
		if r.path != "/v1/traces" {
			continue
		}
		// An export request has the same form as TracesData.
		var data tracepb.TracesData
		if err := proto.Unmarshal(r.body, &data); err != nil {
			t.Fatal(err)
		}
		for _, rs := range data.GetResourceSpans() {
			for _, ss := range rs.GetScopeSpans() {
				out = append(out, ss.GetSpans()...)
			}
		}
	}
	return out
}

func find(t *testing.T, all []*tracepb.Span, name string, kind tracepb.Span_SpanKind) *tracepb.Span {
	t.Helper()
	for _, s := range all {
		if s.GetName() == strings.TrimPrefix(name, "/") && s.GetKind() == kind {
			return s
		}
	}
	t.Fatalf("no span %s of kind %s in %d spans", name, kind, len(all))
	return nil
}

func TestSpansAndTraceparent(t *testing.T) {
	for name, c := range map[string]struct {
		trust, inProcess, child bool
	}{
		"a listener that is not trusted": {},
		"a trusted listener":             {trust: true, child: true},
		"a driver in the process":        {inProcess: true},
	} {
		t.Run(name, func(t *testing.T) {
			col, s := collect(t)
			clean(t, map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": s.URL, "OTEL_TRACES_EXPORTER": "otlp"})
			tel := start(t, Options{Ports: &Ports{TrustTraceparent: c.trust}})
			var last seen
			server := port(t, &last, c.inProcess)
			ctx, parent := tel.TracerProvider().Tracer("test").Start(context.Background(), "host")
			if err := invoke(ctx, server, storeProcedure, "", ""); err != nil {
				t.Fatal(err)
			}
			sent := last.header.Get("Traceparent")
			if !strings.Contains(sent, parent.SpanContext().TraceID().String()) {
				t.Errorf("traceparent %q is not of the trace of the caller", sent)
			}
			if last.header.Get("Tracestate") != "" || last.header.Get("Baggage") != "" {
				t.Error("tracestate or baggage was sent")
			}
			if err := invoke(ctx, server, embedProcedure, "version", canary); err == nil {
				t.Fatal("the call did not fail")
			}
			// A key call has no span and sends nothing, also below a span that is recorded.
			if err := invoke(ctx, server, signProcedure, "", ""); err != nil {
				t.Fatal(err)
			}
			if got := last.header.Get("Traceparent"); got != "" {
				t.Errorf("a key call sent traceparent %q", got)
			}
			parent.End()
			tel.Shutdown(context.Background())

			all := spans(t, col)
			client := find(t, all, storeProcedure, tracepb.Span_SPAN_KIND_CLIENT)
			if hex.EncodeToString(client.GetParentSpanId()) != parent.SpanContext().SpanID().String() {
				t.Error("the client's span is not below the caller's")
			}
			for _, sp := range all {
				if strings.Contains(sp.GetName(), "atoom.key.") {
					t.Errorf("a span of a key call: %s", sp.GetName())
				}
			}
			failed := find(t, all, embedProcedure, tracepb.Span_SPAN_KIND_CLIENT)
			if st := failed.GetStatus(); st.GetCode() != tracepb.Status_STATUS_CODE_ERROR || st.GetMessage() != "aborted" || len(failed.GetEvents()) != 0 {
				t.Errorf("status %v, %d events: want an error with the code word alone", failed.GetStatus(), len(failed.GetEvents()))
			}
			if strings.Contains(string(col.all()), canary) {
				t.Error("the text of an error was sent")
			}
			if c.inProcess {
				for _, sp := range all {
					if sp.GetKind() == tracepb.Span_SPAN_KIND_SERVER {
						t.Errorf("a silent server made a span: %s", sp.GetName())
					}
				}
				return
			}
			server1 := find(t, all, storeProcedure, tracepb.Span_SPAN_KIND_SERVER)
			if same := string(server1.GetTraceId()) == string(client.GetTraceId()); same != c.child {
				t.Errorf("the server's span is in the caller's trace: %t, want %t", same, c.child)
			}
			if c.child != (string(server1.GetParentSpanId()) == string(client.GetSpanId())) {
				t.Errorf("the server's span: parent %x, client %x", server1.GetParentSpanId(), client.GetSpanId())
			}
		})
	}
}

// A driver in the process of its host is silent, and what it calls in turn belongs to the trace of the host's call.
func TestACallOfADriverInTheProcessStaysInTheTrace(t *testing.T) {
	col, s := collect(t)
	clean(t, map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": s.URL, "OTEL_TRACES_EXPORTER": "otlp"})
	tel := start(t, Options{Ports: &Ports{}})
	var last seen
	below := port(t, &last, false)
	mux := http.NewServeMux()
	mux.Handle(embedProcedure, connect.NewUnaryHandler(embedProcedure, func(ctx context.Context, _ *connect.Request[commonv1alpha1.Refusal]) (*connect.Response[commonv1alpha1.Refusal], error) {
		return connect.NewResponse(&commonv1alpha1.Refusal{}), invoke(ctx, below, storeProcedure, "", "")
	}, codec.HandlerOptions()...))
	driver := httptest.NewUnstartedServer(mux)
	driver.Config.BaseContext = func(net.Listener) context.Context { return observe.Silence(context.Background()) }
	driver.Start()
	t.Cleanup(driver.Close)
	if err := invoke(context.Background(), driver, embedProcedure, "", ""); err != nil {
		t.Fatal(err)
	}
	tel.Shutdown(context.Background())
	all := spans(t, col)
	outer := find(t, all, embedProcedure, tracepb.Span_SPAN_KIND_CLIENT)
	inner := find(t, all, storeProcedure, tracepb.Span_SPAN_KIND_CLIENT)
	if string(inner.GetParentSpanId()) != string(outer.GetSpanId()) {
		t.Error("the call of the driver in the process is not below the host's call")
	}
}

func TestNoTraceparentWithoutTraces(t *testing.T) {
	clean(t, nil)
	start(t, Options{Prometheus: true, Ports: &Ports{TrustTraceparent: true}})
	if observe.Propagates() {
		t.Error("the observer carries traces though traces are off")
	}
	var last seen
	server := port(t, &last, false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := invoke(ctx, server, storeProcedure, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := last.header.Get("Traceparent"); got != "" {
		t.Errorf("traceparent %q", got)
	}
}
