package atoomaws

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
	"atoom.id/largefile/gen/atoom/largefile/v1alpha1/largefilev1alpha1connect"
	"atoom.id/socket"
)

// An instance of largefile-s3 serves the delete service only when its settings ask for it, and never on a network listener.
func TestDeletingIsOffUnlessAnInstanceAsks(t *testing.T) {
	// A stand-in of S3 whose bucket holds no version of any key.
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<ListVersionsResult><IsTruncated>false</IsTruncated></ListVersionsResult>`)
	}))
	t.Cleanup(s3.Close)
	dir := shortDir(t)
	off, on := filepath.Join(dir, "off"), filepath.Join(dir, "on")
	running(t, write(t, "c", fmt.Sprintf(`{"drivers":[
		{"name":"off","driver":"largefile-s3","socket":%q,"endpoint":%q,"settings":{"bucket":"b","pathStyle":true}},
		{"name":"on","driver":"largefile-s3","socket":%q,"endpoint":%q,"settings":{"bucket":"b","pathStyle":true,"allowDelete":true}}]}`,
		off, s3.URL, on, s3.URL)))
	for path, want := range map[string]connect.Code{off: connect.CodeUnimplemented, on: 0} {
		hc := socket.Client(path)
		_, err := largefilev1alpha1connect.NewLargeFileDeleteServiceClient(hc, "http://largefile").Delete(context.Background(),
			connect.NewRequest(&largefilev1alpha1.DeleteRequest{Path: "a"}))
		if (want == 0 && err != nil) || (want != 0 && connect.CodeOf(err) != want) {
			t.Errorf("%s: %v", filepath.Base(path), err)
		}
		// The first service is there either way.
		if _, err := largefilev1alpha1connect.NewLargeFileServiceClient(hc, "http://largefile").Capabilities(context.Background(),
			connect.NewRequest(&largefilev1alpha1.CapabilitiesRequest{})); err != nil {
			t.Errorf("%s: %v", filepath.Base(path), err)
		}
	}
	listening := write(t, "c", `{"drivers":[{"name":"a","driver":"largefile-s3","settings":{"bucket":"b","allowDelete":true},
		"listen":{"address":"127.0.0.1:9","tlsCert":"/c","tlsKey":"/k","tokenIssuer":"https://issuer.example","tokenAudience":"atoom",
		"allow":["sa:ns/app"]}}]}`)
	if code, _, errb := invoke("check", "--config", listening); code != 2 || !strings.Contains(errb, "allowDelete is for a socket") {
		t.Errorf("a listener that deletes: %d %q", code, errb)
	}
}
