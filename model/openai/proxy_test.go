package openai_test

import (
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"

	"atoom.id/model"
)

const proxyChild = "ATOOM_MODEL_PROXY_CHILD"

// No proxy is taken from the environment: the input and the token go where the settings say. The environment is read once in a
// process, so the call is made in a second one. The address is not a loopback one, which a proxy setting would pass by anyway.
func TestNoProxyFromTheEnvironment(t *testing.T) {
	if os.Getenv(proxyChild) != "" {
		_, err := ask(t, newDriver(t, options("http://0.0.0.0:1")))
		_, reason := model.Classify(err)
		_, _ = io.WriteString(os.Stdout, "child reason="+reason+"\n")
		return
	}
	proxy, asked := server(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, answer) })
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestNoProxyFromTheEnvironment$") //nolint:gosec // this test binary
	cmd.Env = append(os.Environ(), proxyChild+"=1", "HTTP_PROXY="+proxy, "http_proxy="+proxy, "NO_PROXY=", "no_proxy=", "REQUEST_METHOD=")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if n := asked.Load(); n != 0 {
		t.Errorf("the proxy got %d requests", n)
	}
	if !strings.Contains(string(out), "child reason=engine") {
		t.Errorf("the child: %s", out)
	}
}
