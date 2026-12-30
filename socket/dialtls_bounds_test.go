package socket_test

// What bounds a connection of DialTLS: the time it may take to be made, and the ping that finds one that died without a word.

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"atoom.id/socket"
	"atoom.id/socket/sockettest"
)

func TestDialTLSGivesUpADialThatGoesNowhere(t *testing.T) {
	ca := sockettest.NewCA(t, "atoom test CA")
	for name, tc := range map[string]struct{ set, atLeast, atMost time.Duration }{
		"as set":     {300 * time.Millisecond, 200 * time.Millisecond, 5 * time.Second},
		"by default": {0, socket.DefaultDialTimeout - time.Second, socket.DefaultDialTimeout + 5*time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// The address takes the connection and never says a word.
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ln.Close() })
			closed := make(chan time.Duration, 1)
			go func() {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				began := time.Now()
				_, _ = io.Copy(io.Discard, c)
				closed <- time.Since(began)
				_ = c.Close()
			}()
			hc, err := socket.DialTLS(socket.DialConfig{Address: ln.Addr().String(), CAFile: ca.File(), TokenFile: tokenFile(t, "a"), DialTimeout: tc.set})
			if err != nil {
				t.Fatal(err)
			}
			// The request ends long before the dial does: the limit is the dial's own.
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://seal/", nil)
			if res, err := hc.Do(req); err == nil {
				_ = res.Body.Close()
				t.Fatal("answered")
			}
			select {
			case d := <-closed:
				if d < tc.atLeast || d > tc.atMost {
					t.Errorf("the connection was given up after %v", d)
				}
			case <-time.After(tc.atMost):
				t.Errorf("the connection is still open after %v", tc.atMost)
			}
		})
	}
}

// silencer passes connections on to a target; freeze makes those of now silent without closing them.
func silencer(t *testing.T, target string) (addr string, freeze func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	var frozen []*atomic.Bool
	pass := func(dst, src net.Conn, off *atomic.Bool) {
		b := make([]byte, 32<<10)
		for {
			n, err := src.Read(b)
			if err != nil {
				_ = dst.Close()
				return
			}
			if !off.Load() {
				_, _ = dst.Write(b[:n])
			}
		}
	}
	go func() {
		for {
			a, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", target)
			if err != nil {
				_ = a.Close()
				continue
			}
			off := &atomic.Bool{}
			mu.Lock()
			conns, frozen = append(conns, a, b), append(frozen, off)
			mu.Unlock()
			go pass(a, b, off)
			go pass(b, a, off)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return ln.Addr().String(), func() {
		mu.Lock()
		defer mu.Unlock()
		for _, f := range frozen {
			f.Store(true)
		}
	}
}

func TestDialTLSPingsOnlyWhenItIsAskedTo(t *testing.T) {
	ca := sockettest.NewCA(t, "atoom test CA")
	certFile, keyFile := ca.ServerFiles(t, "127.0.0.1")
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	for name, ping := range map[string]time.Duration{"asked": 200 * time.Millisecond, "not asked": 0} {
		t.Run(name, func(t *testing.T) {
			addr, freeze := silencer(t, strings.TrimPrefix(srv.URL, "https://"))
			hc, err := socket.DialTLS(socket.DialConfig{Address: addr, CAFile: ca.File(), TokenFile: tokenFile(t, "a"), SendPingTimeout: ping, PingTimeout: ping})
			if err != nil {
				t.Fatal(err)
			}
			get := func() error {
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://seal/", nil)
				res, err := hc.Do(req)
				if err != nil {
					return err
				}
				if res.ProtoMajor != 2 {
					t.Fatalf("HTTP/%d", res.ProtoMajor)
				}
				return res.Body.Close()
			}
			if err := get(); err != nil {
				t.Fatal(err)
			}
			freeze()
			time.Sleep(time.Second)
			if err := get(); (err == nil) != (ping > 0) {
				t.Errorf("the request after the silence: %v", err)
			}
		})
	}
}
