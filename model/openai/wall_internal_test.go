package openai

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The wall at dial time: a client for a loopback endpoint connects nowhere else, whatever a name resolved to. 0.0.0.0 is not a
// loopback address, and on this machine it still reaches the listener, so without the wall the request arrives.
func TestALoopbackEndpointIsNotDialledElsewhere(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	_, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://0.0.0.0:"+port+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := client(endpoint{loopback: true}).Do(req)
	if err == nil {
		_ = res.Body.Close()
		t.Fatal("a client for loopback reached another address")
	}
	if !strings.Contains(err.Error(), "does not resolve to loopback") {
		t.Fatalf("refused for another reason: %v", err)
	}
}
