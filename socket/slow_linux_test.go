package socket_test

import (
	"crypto/tls"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"atoom.id/socket"
)

// A reader that takes a little at a time gets the whole answer: what counts is that bytes go on leaving, not that a third of a
// send buffer of the system is free within the time.
func TestASlowReaderOverHTTP1GetsTheWholeAnswer(t *testing.T) {
	const size = 16 << 20
	n := limitsTLS(t, socket.TLSConfig{AnswerTimeout: 3 * time.Second}, nil)
	p := new(http.Protocols)
	p.SetHTTP1(true)
	// Not compressed: the answer is to be as large on the line as it is.
	rt := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: poolOf(t, n.ca), MinVersion: tls.VersionTLS13}, Protocols: p, DisableCompression: true}
	req, err := http.NewRequest(http.MethodPost, "https://"+n.addr+unaryPath, strings.NewReader(`{"fieldPath":"`+strconv.Itoa(size)+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer ns/name")
	req.Header.Set("Content-Type", "application/json")
	res, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	// 256 KiB a second for 12 seconds, then as fast as it comes.
	got, buf, until := 0, make([]byte, 128<<10), time.Now().Add(12*time.Second)
	for {
		if time.Now().Before(until) {
			time.Sleep(500 * time.Millisecond)
		}
		m, err := io.ReadFull(res.Body, buf)
		got += m
		if err != nil {
			if got < size || res.StatusCode != http.StatusOK {
				t.Fatalf("status %d, %d of %d bytes: %v", res.StatusCode, got, size, err)
			}
			return
		}
	}
}
