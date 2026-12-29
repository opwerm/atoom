package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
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

	"connectrpc.com/connect"

	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
	"atoom.id/embed/gen/atoom/embed/v1alpha1/embedv1alpha1connect"
	"atoom.id/model/modeltest"
)

// canary stands for a text of the host: nothing of telemetry may hold it.
const canary = "canary-5d1e0a7c"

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

// card is a card file whose reference vector is the stand-in's, so that the stand-in passes the check of the space.
func card(t *testing.T, path string) {
	t.Helper()
	const text = "a fixed text"
	var vector []byte
	for _, v := range modeltest.Vector(text) {
		vector = binary.LittleEndian.AppendUint32(vector, math.Float32bits(v))
	}
	raw, err := json.Marshal(map[string]any{
		"name": "stand/model", "revision": "1", "pooling": "cls", "dimensions": modeltest.Dimensions, "normalising": "l2",
		"question_prefix": "q: ", "document_prefix": "d: ",
		"reference": []any{map[string]any{"name": "n", "text": text, "vector": base64.StdEncoding.EncodeToString(vector)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func overSocket(path string) *http.Client {
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}}}
}

// ran is what one run of the program left.
type ran struct{ stderr, page string }

// program starts the built program, makes one call of Embed with the canary, reads the metrics when asked to, and stops it as a
// service manager does.
func program(t *testing.T, binary, model string, metrics bool, env ...string) ran {
	t.Helper()
	dir, err := os.MkdirTemp("", "s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket, page, file := filepath.Join(dir, "s"), filepath.Join(dir, "m"), filepath.Join(dir, "card.json")
	card(t, file)
	args := []string{"serve", "--socket", socket, "--address", model, "--model", "stand-model", "--engine-version", "1",
		"--service", "local", "--reach", "machine", "--card-file", file}
	if metrics {
		args = append(args, "--metrics", "unix:"+page)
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
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("no socket")
		}
	}
	client := overSocket(socket)
	res, err := embedv1alpha1connect.NewEmbedServiceClient(client, "http://program").Embed(t.Context(),
		connect.NewRequest(&embedv1alpha1.EmbedRequest{
			Texts: []string{canary}, Role: embedv1alpha1.Role_ROLE_DOCUMENT, AllowedReach: embedv1alpha1.Reach_REACH_MACHINE,
		}))
	if err != nil || len(res.Msg.GetItems()) != 1 {
		t.Fatalf("Embed: %v", err)
	}
	client.CloseIdleConnections()
	var out ran
	if metrics {
		scrape := overSocket(page)
		r, err := scrape.Get("http://program/metrics")
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		scrape.CloseIdleConnections()
		if err != nil || r.StatusCode != http.StatusOK {
			t.Fatal(r.Status, err)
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

// The program as it is built for a release: the log and the metrics are sent where an address is set, a span only when traces are
// asked for, nothing of a text anywhere, and without an address no connection.
func TestTheTelemetryOfTheProgram(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the program")
	}
	binary := filepath.Join(t.TempDir(), "openai")
	if out, err := exec.Command("go", "build", "-tags", "grpcnotrace", "-o", binary, ".").CombinedOutput(); err != nil { //nolint:gosec // this package
		t.Fatalf("go build: %v\n%s", err, out)
	}
	stand := httptest.NewServer(modeltest.New())
	t.Cleanup(stand.Close)

	for name, tc := range map[string]struct {
		env   []string
		paths []string
	}{
		"traces off": {paths: []string{"/v1/logs", "/v1/metrics"}},
		"traces on":  {env: []string{"OTEL_TRACES_EXPORTER=otlp"}, paths: []string{"/v1/logs", "/v1/metrics", "/v1/traces"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := &recorder{}
			s := httptest.NewServer(c)
			defer s.Close()
			out := program(t, binary, stand.URL, true, append(tc.env, "OTEL_EXPORTER_OTLP_ENDPOINT="+s.URL)...)
			paths, sent := c.got()
			if !slices.Equal(paths, tc.paths) {
				t.Errorf("paths %v, want %v", paths, tc.paths)
			}
			for _, want := range []string{"atoom-embed-openai", "model: an embedding", "rpc.server.call.duration",
				"atoom.embed.v1alpha1.EmbedService/Embed"} {
				if !strings.Contains(sent, want) {
					t.Errorf("%q is not sent", want)
				}
			}
			if !strings.Contains(out.page, `rpc_method="atoom.embed.v1alpha1.EmbedService/Embed"`) {
				t.Errorf("the metrics page does not count the call:\n%s", out.page)
			}
			if !strings.Contains(out.stderr, "INFO model: an embedding outcome=ok") {
				t.Errorf("stderr has no line of the call: %q", out.stderr)
			}
			for where, text := range map[string]string{"what was sent": sent, "the metrics page": out.page, "stderr": out.stderr} {
				if strings.Contains(text, canary) {
					t.Errorf("%s holds the text", where)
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
		out := program(t, binary, stand.URL, false, "OTEL_TRACES_EXPORTER=otlp")
		if n := arrived.Load(); n != 0 {
			t.Errorf("%d connections arrived at port 4318", n)
		}
		if !strings.Contains(out.stderr, "INFO model: an embedding") || strings.Contains(out.stderr, canary) {
			t.Errorf("stderr: %q", out.stderr)
		}
	})
}
