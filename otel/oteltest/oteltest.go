// Package oteltest is the test of the telemetry of a thin main: the program is built as for a release, started, called once and
// stopped, with a stand-in of a collector. It is test support: no program imports it.
package oteltest

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Program says what the test needs to know of a thin main.
type Program struct {
	// Service is the service.name the program sends.
	Service string
	// Procedure is the procedure that Run.Call calls, such as atoom.store.v1alpha1.ItemService/Get.
	Procedure string
	// Line is the message of a log line that one run with one call writes through log/slog. It is empty for a program that writes
	// none: no logs are sent then.
	Line string
	// Canary is a text of the host that the call carries: nothing of telemetry and nothing on stderr may hold it.
	Canary string
	// CanaryLocal says that the program's own log may hold the canary: only what leaves the process is checked for it.
	CanaryLocal bool
	// Start readies one run in dir, a short new directory, where a UNIX socket fits.
	Start func(t *testing.T, dir string) Run
}

// Run is one run of the program.
type Run struct {
	// Args are the arguments, without --metrics, which the test adds.
	Args []string
	// Sockets are the UNIX sockets that are there when the program serves.
	Sockets []string
	// Ready says whether a program that serves no UNIX socket serves.
	Ready func() bool
	// Call makes one call of the port. An answer that the test expects, a refusal among them, is no error.
	Call func(ctx context.Context) error
}

// Client is an HTTP client of the UNIX socket at path: a port's client takes it, with [URL] as the address.
func Client(path string) *http.Client {
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}}}
}

// URL is the address of a client over [Client].
const URL = "http://program"

// recorder is a collector that keeps what arrives.
type recorder struct {
	mu    sync.Mutex
	paths []string
	body  []byte
}

func (c *recorder) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.paths = append(c.paths, r.URL.Path)
	c.body = append(c.body, b...)
}

func (c *recorder) got() ([]string, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	paths := slices.Clone(c.paths)
	slices.Sort(paths)
	return slices.Compact(paths), string(c.body)
}

// ran is what one run of the program left.
type ran struct{ stderr, page string }

// run starts the built program, makes the call, reads the metrics when asked to, and stops it as a service manager does.
func run(t *testing.T, binary string, p Program, metrics bool, env ...string) ran {
	t.Helper()
	dir, err := os.MkdirTemp("", "s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	r := p.Start(t, dir)
	page := filepath.Join(dir, "m")
	args := r.Args
	if metrics {
		args = append(slices.Clone(args), "--metrics", "unix:"+page)
	}
	c := exec.Command(binary, args...) //nolint:gosec // the program this test built
	// Nothing of the telemetry of the machine that runs the test.
	c.Env = slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "OTEL_") })
	c.Env = append(c.Env, env...)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	var waited bool
	t.Cleanup(func() {
		if !waited {
			_ = c.Process.Kill()
			_ = c.Wait()
		}
	})
	ready := func() bool {
		for _, s := range r.Sockets {
			if _, err := os.Stat(s); err != nil {
				return false
			}
		}
		return r.Ready == nil || r.Ready()
	}
	for end := time.Now().Add(time.Minute); !ready(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			_ = c.Process.Kill()
			_ = c.Wait()
			waited = true
			t.Fatalf("the program does not serve: %s", stderr.String())
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := r.Call(ctx); err != nil {
		t.Fatalf("%s: %v", p.Procedure, err)
	}
	var out ran
	if metrics {
		scrape := Client(page)
		res, err := scrape.Get(URL + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		scrape.CloseIdleConnections()
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatal(res.Status, err)
		}
		out.page = string(body)
	} else if _, err := os.Lstat(page); err == nil {
		t.Error("a listener without --metrics")
	}
	if err := c.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waited = true
	if err := c.Wait(); err != nil {
		t.Fatalf("the program: %v\n%s", err, stderr.String())
	}
	out.stderr = stderr.String()
	return out
}

// Check builds the program of the package under test as it is built for a release and holds it to this: where an address is set
// the log and the count of the call are sent, a span only when traces are asked for, and --metrics answers; nothing of the canary
// is anywhere; without an address no connection is made.
func Check(t *testing.T, p Program) {
	t.Helper()
	if testing.Short() {
		t.Skip("builds the program")
	}
	binary := filepath.Join(t.TempDir(), "program")
	build := exec.Command("go", "build", "-tags", "grpcnotrace", "-o", binary, ".") //nolint:gosec // this package
	// As released, without cgo: a driver that confines a child of itself needs that.
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	logged := []string{"/v1/logs", "/v1/metrics"}
	if p.Line == "" {
		logged = []string{"/v1/metrics"}
	}
	for name, tc := range map[string]struct {
		env   []string
		paths []string
	}{
		"traces off": {paths: logged},
		"traces on":  {env: []string{"OTEL_TRACES_EXPORTER=otlp"}, paths: append(slices.Clone(logged), "/v1/traces")},
	} {
		t.Run(name, func(t *testing.T) {
			c := &recorder{}
			s := httptest.NewServer(c)
			defer s.Close()
			out := run(t, binary, p, true, append(tc.env, "OTEL_EXPORTER_OTLP_ENDPOINT="+s.URL)...)
			paths, sent := c.got()
			if !slices.Equal(paths, tc.paths) {
				t.Errorf("paths %v, want %v; stderr: %s", paths, tc.paths, out.stderr)
			}
			for _, want := range []string{p.Service, p.Line, "rpc.server.call.duration", p.Procedure} {
				if !strings.Contains(sent, want) {
					t.Errorf("%q is not sent", want)
				}
			}
			// The counters of a procedure start at 0; only a call makes a count of its duration.
			counted := false
			for line := range strings.Lines(out.page) {
				counted = counted || strings.HasPrefix(line, "rpc_server_call_duration_seconds_count{") &&
					strings.Contains(line, `rpc_method="`+p.Procedure+`"`)
			}
			if !counted {
				t.Errorf("the metrics page does not count the call:\n%s", out.page)
			}
			if !strings.Contains(out.stderr, p.Line) {
				t.Errorf("stderr has no line %q: %q", p.Line, out.stderr)
			}
			texts := map[string]string{"what was sent": sent, "the metrics page": out.page}
			if !p.CanaryLocal {
				texts["stderr"] = out.stderr
			}
			for where, text := range texts {
				if p.Canary != "" && strings.Contains(text, p.Canary) {
					t.Errorf("%s holds the text of the host", where)
				}
			}
		})
	}

	t.Run("no address", func(t *testing.T) {
		// The address the libraries would take by themselves. Where another program holds it, this half of the check is left out.
		var arrived atomic.Int32
		for _, address := range []string{"127.0.0.1:4318", "[::1]:4318"} {
			l, err := net.Listen("tcp", address)
			if err != nil {
				t.Log("not listened:", err)
				continue
			}
			defer func() { _ = l.Close() }()
			go func() {
				for {
					conn, err := l.Accept()
					if err != nil {
						return
					}
					arrived.Add(1)
					_ = conn.Close()
				}
			}()
		}
		out := run(t, binary, p, false, "OTEL_TRACES_EXPORTER=otlp")
		if n := arrived.Load(); n != 0 {
			t.Errorf("%d connections arrived at port 4318", n)
		}
		if !strings.Contains(out.stderr, p.Line) || p.Canary != "" && !p.CanaryLocal && strings.Contains(out.stderr, p.Canary) {
			t.Errorf("stderr: %q", out.stderr)
		}
	})
}
