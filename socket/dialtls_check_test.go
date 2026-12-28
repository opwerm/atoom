package socket_test

import (
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"atoom.id/socket"
	"atoom.id/socket/sockettest"
)

// CheckToken is asked about the token before each request, and a token that it refuses is not sent: the server is never dialled.
func TestDialTLSAsksAboutTheTokenBeforeItSends(t *testing.T) {
	ca := sockettest.NewCA(t, "check CA")
	file := tokenFile(t, "first")
	var dialled atomic.Int32
	addr := countingListener(t, &dialled)
	wrong := errors.New("not for this server")
	var asked []string
	hc, err := socket.DialTLS(socket.DialConfig{Address: addr, CAFile: ca.File(), TokenFile: file, CheckToken: func(token string) error {
		asked = append(asked, token)
		return wrong
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"first", "second"} {
		sockettest.WriteFile(t, file, []byte(token+"\n"))
		_, err := hc.Get("https://server/")
		if !errors.Is(err, wrong) || errors.Is(err, socket.ErrTokenFile) {
			t.Fatalf("a refused token: %v", err)
		}
		if strings.Contains(err.Error(), token) {
			t.Fatalf("the error holds the token: %v", err)
		}
	}
	if len(asked) != 2 || asked[0] != "first" || asked[1] != "second" {
		t.Fatalf("asked about %q", asked)
	}
	if n := dialled.Load(); n != 0 {
		t.Fatalf("the server was dialled %d times", n)
	}
}

func TestDialTLSNamesATokenFileThatGivesNoToken(t *testing.T) {
	ca := sockettest.NewCA(t, "check CA")
	for name, file := range map[string]string{
		"missing": filepath.Join(t.TempDir(), "none"),
		"empty":   tokenFile(t, ""),
	} {
		hc, err := socket.DialTLS(socket.DialConfig{Address: "127.0.0.1:1", CAFile: ca.File(), TokenFile: file})
		if err != nil {
			t.Fatal(err)
		}
		_, err = hc.Do(mustGet(t))
		if !errors.Is(err, socket.ErrTokenFile) {
			t.Errorf("%s: %v", name, err)
		}
		if name == "missing" && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the cause is lost: %v", name, err)
		}
	}
}

// countingListener is a port of the loopback that counts the connections made to it and closes each.
func countingListener(t *testing.T, n *atomic.Int32) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n.Add(1)
			_ = c.Close()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return ln.Addr().String()
}

func mustGet(t *testing.T) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://server/", nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
