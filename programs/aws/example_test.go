package atoomaws

import (
	"os"
	"strings"
	"testing"
)

// In the sidecar example the program makes the socket and the application only connects to it: the application's mount of the socket
// directory is read-only, so it cannot put a socket of its own in the program's place.
func TestTheSidecarExampleMountsTheSocketsReadOnlyForTheCaller(t *testing.T) {
	b, err := os.ReadFile("docs/examples/kubernetes-sidecar.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, app, found := strings.Cut(string(b), "\n      containers:\n")
	app, _, more := strings.Cut(app, "\n      volumes:\n")
	if !found || !more || !strings.Contains(app, "- {name: sockets, mountPath: /run/atoom, readOnly: true}") {
		t.Errorf("the application does not mount the sockets read-only:\n%s", app)
	}
}
