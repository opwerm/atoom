package socket_test

import (
	"crypto/tls"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"atoom.id/socket"
)

// Calls whose message stops.

// halfAMessage makes a call whose message stops half way and is never ended, and returns the answer's status and body.
func halfAMessage(t *testing.T, hc *http.Client, url, timeoutMS string) (int, string) {
	t.Helper()
	r, w := io.Pipe()
	t.Cleanup(func() { _ = w.Close() })
	go func() { _, _ = io.WriteString(w, `{"fieldPath":"1`) }()
	req, err := http.NewRequest(http.MethodPost, url, r)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer ns/name")
	req.Header.Set("Content-Type", "application/json")
	if timeoutMS != "" {
		req.Header.Set("Connect-Timeout-Ms", timeoutMS)
	}
	res, err := hc.Do(req)
	if err != nil {
		t.Fatalf("no answer: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(body)
}

func overOneProtocol(t *testing.T, n network, h2 bool) *http.Client {
	t.Helper()
	p := new(http.Protocols)
	p.SetHTTP1(!h2)
	p.SetHTTP2(h2)
	hc := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: poolOf(t, n.ca), MinVersion: tls.VersionTLS13}, Protocols: p}}
	t.Cleanup(hc.CloseIdleConnections)
	return hc
}

func TestAMessageThatStopsEndsAtTheDeadlineOfTheCall(t *testing.T) {
	for _, deadline := range []struct {
		name      string
		byDefault time.Duration
		header    string
	}{
		{"the default deadline", 300 * time.Millisecond, ""},
		{"the caller's deadline", 0, "300"},
	} {
		t.Run(deadline.name, func(t *testing.T) {
			n := limitsTLS(t, socket.TLSConfig{DefaultDeadline: deadline.byDefault}, nil)
			for _, h2 := range []bool{false, true} {
				status, body := halfAMessage(t, overOneProtocol(t, n, h2), "https://"+n.addr+unaryPath, deadline.header)
				if !strings.Contains(body, "deadline_exceeded") {
					t.Errorf("HTTP/2 %v: %d %s", h2, status, body)
				}
			}
		})
	}
}

// A call that sends its message in time leaves its connection to the next one, long after the deadline of the first.
func TestADeadlineLeavesACompleteRequestAlone(t *testing.T) {
	n := limitsTLS(t, socket.TLSConfig{DefaultDeadline: 300 * time.Millisecond}, nil)
	for _, h2 := range []bool{false, true} {
		hc := overOneProtocol(t, n, h2)
		for i := range 3 {
			req, err := http.NewRequest(http.MethodPost, "https://"+n.addr+unaryPath, strings.NewReader(`{"fieldPath":"3"}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer ns/name")
			req.Header.Set("Content-Type", "application/json")
			res, err := hc.Do(req)
			if err != nil {
				t.Fatalf("HTTP/2 %v, call %d: %v", h2, i, err)
			}
			body, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Errorf("HTTP/2 %v, call %d: %d %s", h2, i, res.StatusCode, body)
			}
			time.Sleep(600 * time.Millisecond)
		}
	}
}
