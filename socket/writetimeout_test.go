package socket_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"atoom.id/socket"
)

// A host that makes its server itself keeps the WriteTimeout it set on it.
func TestAHostsOwnWriteTimeoutIsKept(t *testing.T) {
	const hosts = 300 * time.Millisecond
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(3 * hosts)
		_, _ = w.Write([]byte("late"))
	}))
	s.EnableHTTP2 = true
	s.Config.WriteTimeout = hosts
	socket.LimitServer(s.Config)
	s.StartTLS()
	defer s.Close()
	res, err := s.Client().Get(s.URL)
	if err != nil {
		return
	}
	defer func() { _ = res.Body.Close() }()
	if body, err := io.ReadAll(res.Body); err == nil && string(body) == "late" {
		t.Errorf("an answer written after the host's WriteTimeout arrived, over %s", res.Proto)
	}
}
