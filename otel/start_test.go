package otel

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	otelapi "go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

func start(t *testing.T, o Options) *Telemetry {
	t.Helper()
	if o.Service == "" {
		o.Service = "atoom-test"
	}
	if o.Stderr == nil {
		// Not slog.DiscardHandler: the level of Stderr is the level of what is sent, and that one takes none.
		o.Stderr = slog.NewJSONHandler(io.Discard, nil)
	}
	tel, err := Start(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tel.Shutdown(context.Background()) })
	return tel
}

// use makes one of each signal.
func use(t *testing.T, tel *Telemetry) {
	t.Helper()
	ctx, span := tel.TracerProvider().Tracer("test").Start(context.Background(), "step")
	tel.Logger().InfoContext(ctx, "one line", "bytes", 3)
	count, err := tel.MeterProvider().Meter("test").Int64Counter("atoom.test.calls")
	if err != nil {
		t.Fatal(err)
	}
	count.Add(ctx, 1)
	took, err := tel.MeterProvider().Meter("test").Float64Histogram("atoom.test.duration", metric.WithUnit("s"))
	if err != nil {
		t.Fatal(err)
	}
	took.Record(ctx, 0.2, metric.WithAttributes(attribute.String("outcome", "ok")))
	span.End()
}

func TestNothingIsSentWithoutAnAddress(t *testing.T) {
	_, s := collect(t)
	for name, c := range map[string]struct {
		env   map[string]string
		fails bool
	}{
		"no variable":   {},
		"empty":         {env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": ""}},
		"traces wanted": {env: map[string]string{"OTEL_TRACES_EXPORTER": "otlp"}},
		"headers alone": {env: map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": "a=b"}},
		"disabled":      {env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": s.URL, "OTEL_SDK_DISABLED": "TRUE"}},
		"all none": {env: map[string]string{
			"OTEL_EXPORTER_OTLP_ENDPOINT": s.URL, "OTEL_LOGS_EXPORTER": "none", "OTEL_METRICS_EXPORTER": "none",
		}},
		"bad address": {env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "localhost:4318"}, fails: true},
		"no host":     {env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://"}, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			clean(t, c.env)
			dials, visitors := countDials(t), listenDefault(t)
			tel, err := Start(context.Background(), Options{Service: "atoom-test", Stderr: slog.DiscardHandler, Prometheus: true})
			if c.fails {
				if err == nil {
					t.Fatal("Start took the address")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			use(t, tel)
			tel.Shutdown(context.Background())
			time.Sleep(50 * time.Millisecond)
			if n, m := dials.Load(), visitors.Load(); n != 0 || m != 0 {
				t.Errorf("%d connections opened, %d arrived at port 4318; want none", n, m)
			}
		})
	}
}

func TestSendsToTheAddress(t *testing.T) {
	c, s := collect(t)
	clean(t, map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT":    s.URL + "/base",
		"OTEL_TRACES_EXPORTER":           "otlp",
		"OTEL_EXPORTER_OTLP_HEADERS":     "x-token=abc%20d",
		"OTEL_EXPORTER_OTLP_COMPRESSION": "gzip",
		"OTEL_RESOURCE_ATTRIBUTES":       "deployment.environment.name=made-up",
	})
	tel := start(t, Options{Version: "1.2.3"})
	use(t, tel)
	tel.Shutdown(context.Background())
	if got, want := c.paths(), []string{"/base/v1/logs", "/base/v1/metrics", "/base/v1/traces"}; !slices.Equal(got, want) {
		t.Fatalf("paths %v, want %v", got, want)
	}
	for _, r := range c.requests() {
		if r.header.Get("X-Token") != "abc d" || r.header.Get("Content-Encoding") != "gzip" {
			t.Errorf("%s: headers %v: want the header of OTEL_EXPORTER_OTLP_HEADERS and gzip", r.path, r.header)
		}
		for _, want := range []string{"atoom-test", "1.2.3", "made-up"} {
			if !strings.Contains(string(r.body), want) {
				t.Errorf("%s does not say %q", r.path, want)
			}
		}
	}
}

func TestTheOperatorNamesTheService(t *testing.T) {
	c, s := collect(t)
	clean(t, map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": s.URL, "OTEL_SERVICE_NAME": "named-by-the-operator"})
	tel := start(t, Options{Service: "named-by-the-program"})
	use(t, tel)
	tel.Shutdown(context.Background())
	if sent := string(c.all()); !strings.Contains(sent, "named-by-the-operator") || strings.Contains(sent, "named-by-the-program") {
		t.Error("OTEL_SERVICE_NAME did not replace Options.Service")
	}
}

func TestAnAddressOfASignalIsUsedAsItIs(t *testing.T) {
	c, s := collect(t)
	clean(t, map[string]string{"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": s.URL + "/in"})
	tel := start(t, Options{})
	use(t, tel)
	tel.Shutdown(context.Background())
	if got := c.paths(); !slices.Equal(got, []string{"/in"}) {
		t.Fatalf("paths %v, want only the logs, at /in", got)
	}
}

func TestTracesAreOffUnlessAskedFor(t *testing.T) {
	c, s := collect(t)
	clean(t, map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": s.URL})
	tel := start(t, Options{})
	_, span := tel.TracerProvider().Tracer("test").Start(context.Background(), "step")
	if span.SpanContext().IsValid() || span.IsRecording() {
		t.Error("a span records with traces off")
	}
	span.End()
	use(t, tel)
	tel.Shutdown(context.Background())
	if got, want := c.paths(), []string{"/v1/logs", "/v1/metrics"}; !slices.Equal(got, want) {
		t.Fatalf("paths %v, want %v", got, want)
	}
}

func TestTheIntervalsOfTheLibraries(t *testing.T) {
	c, s := collect(t)
	clean(t, map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": s.URL, "OTEL_TRACES_EXPORTER": "otlp",
		"OTEL_METRIC_EXPORT_INTERVAL": "50", "OTEL_BLRP_SCHEDULE_DELAY": "50", "OTEL_BSP_SCHEDULE_DELAY": "50",
	})
	use(t, start(t, Options{}))
	eventually(t, func() bool { return len(c.paths()) == 3 })
}

func eventually(t *testing.T, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not within 5 seconds")
		}
	}
}

func TestTheTimeLimitOfTheSettings(t *testing.T) {
	var gaveUp atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		began := time.Now()
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
			gaveUp.CompareAndSwap(0, int64(time.Since(began))+1)
		case <-time.After(3 * time.Second):
		}
	}))
	t.Cleanup(s.Close)
	clean(t, map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": s.URL, "OTEL_EXPORTER_OTLP_TIMEOUT": "100", "OTEL_BLRP_SCHEDULE_DELAY": "10",
		"OTEL_METRICS_EXPORTER": "none",
	})
	start(t, Options{}).Logger().Info("one line")
	eventually(t, func() bool { return gaveUp.Load() != 0 })
	if d := time.Duration(gaveUp.Load()); d > time.Second {
		t.Errorf("the client gave up after %s, want about 100ms", d)
	}
}

func writePEM(t *testing.T, name, kind string, der []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// x509Key is the key of the server's certificate, which the test uses as a client's too.
func x509Key(s *httptest.Server) ([]byte, error) {
	return x509.MarshalPKCS8PrivateKey(s.TLS.Certificates[0].PrivateKey)
}

func TestTheCertificateFiles(t *testing.T) {
	c := &recorder{}
	var clients atomic.Int32
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clients.Store(int32(len(r.TLS.PeerCertificates))) //nolint:gosec // 0 or 1
		c.ServeHTTP(w, r)
	}))
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.TLS = &tls.Config{ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS12}
	s.StartTLS()
	t.Cleanup(s.Close)

	cert := writePEM(t, "cert.pem", "CERTIFICATE", s.Certificate().Raw)

	// Without the file the collector's certificate is not trusted: nothing arrives, and the fault is named by its kind.
	clean(t, map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": s.URL, "OTEL_METRICS_EXPORTER": "none"})
	errs := &lines{}
	tel := start(t, Options{Stderr: errs.handler()})
	// Every report gets its line here: the libraries have one error handler for the process, and a late fault of an earlier test
	// would take the one line of this minute.
	var minutes atomic.Int64
	tel.report.mu.Lock()
	tel.report.now = func() time.Time { return time.Unix(60*minutes.Add(1), 0) }
	tel.report.mu.Unlock()
	tel.Logger().Info("one line")
	tel.Shutdown(context.Background())
	if len(c.requests()) != 0 {
		t.Fatal("sent to a certificate that nothing vouches for")
	}
	if !strings.Contains(errs.String(), `"error.type":"certificate"`) {
		t.Errorf("stderr %s: want the fault of a certificate", errs.String())
	}

	key, err := x509Key(s)
	if err != nil {
		t.Fatal(err)
	}
	clean(t, map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": s.URL, "OTEL_METRICS_EXPORTER": "none",
		"OTEL_EXPORTER_OTLP_CERTIFICATE":             cert,
		"OTEL_EXPORTER_OTLP_LOGS_CLIENT_CERTIFICATE": cert,
		"OTEL_EXPORTER_OTLP_LOGS_CLIENT_KEY":         writePEM(t, "key.pem", "PRIVATE KEY", key),
	})
	tel = start(t, Options{})
	tel.Logger().Info("one line")
	tel.Shutdown(context.Background())
	if len(c.requests()) != 1 || clients.Load() != 1 {
		t.Fatalf("%d requests with %d client certificates, want 1 and 1", len(c.requests()), clients.Load())
	}
}

func TestACertificateFileThatCannotBeReadIsNamedByItsVariable(t *testing.T) {
	clean(t, map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": "https://127.0.0.1:1", "OTEL_EXPORTER_OTLP_CERTIFICATE": "/no/such/secret-path",
	})
	_, err := Start(context.Background(), Options{Service: "atoom-test"})
	if err == nil || !strings.Contains(err.Error(), "OTEL_EXPORTER_OTLP_CERTIFICATE") || strings.Contains(err.Error(), "secret-path") {
		t.Fatalf("err = %v", err)
	}
}

func TestAPlainHTTPHostThatIsNotLoopback(t *testing.T) {
	clean(t, map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector.invalid:4318"})
	if _, err := Start(context.Background(), Options{Service: "atoom-test"}); err == nil {
		t.Fatal("Start took http to another host without the leave")
	}
	start(t, Options{AllowPlainHTTP: true}) // opens nothing
}

// A collector that is away, slow, broken or that sends elsewhere: the program's calls do not wait, Shutdown keeps its time, and
// stderr gets one line that holds no address.
func TestACollectorThatFails(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	t.Cleanup(other.Close)
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(slow.Close)
	t.Cleanup(func() { close(release) })
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "a body with a secret", http.StatusInternalServerError)
	}))
	t.Cleanup(broken.Close)
	busy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	t.Cleanup(busy.Close)
	redirect := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	t.Cleanup(redirect.Close)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	away := "http://" + l.Addr().String()
	_ = l.Close()

	for name, address := range map[string]string{
		"away": away, "slow": slow.URL, "500": broken.URL, "503": busy.URL, "redirect": redirect.URL,
	} {
		t.Run(name, func(t *testing.T) {
			clean(t, map[string]string{
				"OTEL_EXPORTER_OTLP_ENDPOINT": address, "OTEL_TRACES_EXPORTER": "otlp",
				"OTEL_METRIC_EXPORT_INTERVAL": "20", "OTEL_BLRP_SCHEDULE_DELAY": "20", "OTEL_BSP_SCHEDULE_DELAY": "20",
			})
			errs := &lines{}
			tel := start(t, Options{Stderr: slog.NewJSONHandler(errs, &slog.HandlerOptions{Level: slog.LevelWarn})})
			began := time.Now()
			for range 3000 {
				tel.Logger().Warn("one line", "bytes", 3)
				_, span := tel.TracerProvider().Tracer("test").Start(context.Background(), "step")
				span.End()
			}
			use(t, tel)
			if d := time.Since(began); d > 2*time.Second {
				t.Errorf("the calls took %s", d)
			}
			time.Sleep(100 * time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			began = time.Now()
			tel.Shutdown(ctx)
			if d := time.Since(began); d > time.Second {
				t.Errorf("Shutdown took %s with a limit of 300ms", d)
			}
			var reports []string
			for _, line := range strings.Split(errs.String(), "\n") {
				if strings.Contains(line, "telemetry:") {
					reports = append(reports, line)
				}
			}
			if len(reports) > 1 {
				t.Errorf("%d reports within a minute", len(reports))
			}
			for _, r := range reports {
				if strings.Contains(r, "127.0.0.1") || strings.Contains(r, "secret") {
					t.Errorf("the report holds an address or an answer: %s", r)
				}
			}
			if elsewhere.Load() != 0 {
				t.Error("a redirect was followed")
			}
		})
	}
}

func TestShutdownSendsWhenTheContextOfTheSignalIsCanceled(t *testing.T) {
	c, s := collect(t)
	clean(t, map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": s.URL})
	tel := start(t, Options{})
	use(t, tel)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tel.Shutdown(ctx)
	tel.Shutdown(ctx)
	if got, want := c.paths(), []string{"/v1/logs", "/v1/metrics"}; !slices.Equal(got, want) {
		t.Fatalf("paths %v, want %v", got, want)
	}
}

func TestMetricsAreReadWithoutAnAddress(t *testing.T) {
	clean(t, nil)
	tel := start(t, Options{Prometheus: true, Version: "1.2.3"})
	use(t, tel)
	rec := httptest.NewRecorder()
	tel.MetricsHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	text := rec.Body.String()
	for _, want := range []string{
		`atoom_test_calls_total 1`,
		`atoom_test_duration_seconds_bucket{outcome="ok",le="0.001"} 0`,
		`atoom_test_duration_seconds_bucket{outcome="ok",le="0.25"} 1`,
		`atoom_test_duration_seconds_bucket{outcome="ok",le="5"} 1`,
		`service_version="1.2.3"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
	for _, not := range []string{"otel_scope", `le="10000"`, "go_goroutines"} {
		if strings.Contains(text, not) {
			t.Errorf("%q in\n%s", not, text)
		}
	}
	// The registry is its own: the default one knows nothing of it.
	if tel.MetricsHandler() == nil || start(t, Options{}).MetricsHandler() != nil {
		t.Error("the handler is there exactly when it is asked for")
	}
}

// An exemplar is one exact value with its time and the id of its trace: none is read and none is sent, whatever the variable says.
func TestNoExemplars(t *testing.T) {
	c, s := collect(t)
	clean(t, map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": s.URL, "OTEL_TRACES_EXPORTER": "otlp", "OTEL_METRICS_EXEMPLAR_FILTER": "always_on",
	})
	tel := start(t, Options{Prometheus: true})
	ctx, span := tel.TracerProvider().Tracer("test").Start(context.Background(), "step")
	id := span.SpanContext().TraceID()
	if !span.SpanContext().IsSampled() {
		t.Fatal("the span is not sampled: the test tests nothing")
	}
	took, err := tel.MeterProvider().Meter("test").Float64Histogram("atoom.test.duration", metric.WithUnit("s"))
	if err != nil {
		t.Fatal(err)
	}
	count, err := tel.MeterProvider().Meter("test").Int64Counter("atoom.test.calls")
	if err != nil {
		t.Fatal(err)
	}
	took.Record(ctx, 0.0123456)
	count.Add(ctx, 1)
	span.End()

	// The protocol buffer form of the page carries exemplars, which its text form leaves out.
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Accept", "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited")
	rec := httptest.NewRecorder()
	tel.MetricsHandler().ServeHTTP(rec, req)
	if !strings.Contains(rec.Header().Get("Content-Type"), "protobuf") || !strings.Contains(rec.Body.String(), "atoom_test_calls_total") {
		t.Fatalf("not the protocol buffer page: %q", rec.Header().Get("Content-Type"))
	}
	if page := rec.Body.String(); strings.Contains(page, "trace_id") || strings.Contains(page, id.String()) {
		t.Error("the page holds an exemplar")
	}
	tel.Shutdown(context.Background())
	var metrics []byte
	for _, r := range c.requests() {
		if r.path == "/v1/metrics" {
			metrics = append(metrics, r.body...)
		}
	}
	if len(metrics) == 0 {
		t.Fatal("no metrics were sent")
	}
	if bytes.Contains(metrics, id[:]) {
		t.Error("what was sent holds the id of the trace")
	}
}

func TestAnInstrumentMayAskForTheBucketsOfAModel(t *testing.T) {
	clean(t, nil)
	tel := start(t, Options{Prometheus: true})
	h, err := tel.MeterProvider().Meter("test").Float64Histogram("atoom.test.model", metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(ModelBuckets()...))
	if err != nil {
		t.Fatal(err)
	}
	h.Record(context.Background(), 100)
	rec := httptest.NewRecorder()
	tel.MetricsHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if want := `atoom_test_model_seconds_bucket{le="900"} 1`; !strings.Contains(rec.Body.String(), want) {
		t.Errorf("no %q in\n%s", want, rec.Body.String())
	}
}

func TestReportsAtMostOneLineAMinute(t *testing.T) {
	errs := &lines{}
	r := newReporter(errs.handler())
	now := time.Unix(1000, 0)
	r.now = func() time.Time { return now }
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() { r.Handle(context.DeadlineExceeded) })
	}
	wg.Wait()
	now = now.Add(time.Minute)
	r.Handle(io.ErrUnexpectedEOF)
	got := strings.Split(strings.TrimSpace(errs.String()), "\n")
	if len(got) != 2 || !strings.Contains(got[0], `"error.type":"timeout"`) || !strings.Contains(got[1], `"suppressed":9`) {
		t.Fatalf("lines %q", got)
	}
}

func TestTheLibrariesDoNotWriteAValueToStderr(t *testing.T) {
	_, s := collect(t)
	clean(t, map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": s.URL, "OTEL_EXPORTER_OTLP_HEADERS": "secret-token-without-equals"})
	errs := &lines{}
	tel := start(t, Options{Stderr: errs.handler()})
	otelapi.Handle(context.Canceled)
	tel.Shutdown(context.Background())
	if strings.Contains(errs.String(), "secret-token") {
		t.Errorf("stderr holds the value of a variable: %s", errs.String())
	}
	if !strings.Contains(errs.String(), "telemetry:") {
		t.Errorf("no report of the bad header: %s", errs.String())
	}
}
