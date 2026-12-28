package otel

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"syscall"
	"time"
)

// dialControl is the seam of the tests: it sees every connection that the client opens. A test replaces it and restores it.
var dialControl = func(string) {}

// newClient is the HTTP client of one signal. The libraries get it with WithHTTPClient, which replaces their own time limit, TLS
// settings and proxy, so those are set here: the time limit of the settings, the certificate files of the settings, and no proxy.
// It follows no redirect, so that nothing goes to an address that the settings do not name. Without allowPlain an http address is
// dialled only when it resolves to loopback.
func newClient(t target, allowPlain bool) (*http.Client, error) {
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if t.ca != "" {
		pem, err := os.ReadFile(t.ca)
		if err != nil {
			// The error of os.ReadFile holds the path, which is the value of the variable.
			return nil, fmt.Errorf("otel: the file of %s cannot be read", t.caVar)
		}
		tc.RootCAs = x509.NewCertPool()
		if !tc.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("otel: the file of %s holds no certificate", t.caVar)
		}
	}
	if t.cert != "" {
		pair, err := tls.LoadX509KeyPair(t.cert, t.key)
		if err != nil {
			return nil, fmt.Errorf("otel: the files of %s and %s are not a certificate and its key", t.certVar, t.keyVar)
		}
		tc.Certificates = []tls.Certificate{pair}
	}
	plain := t.endpoint.Scheme == "http" && !allowPlain
	// Read here: a connection of an earlier client can still be opening when a test replaces the seam.
	seen := dialControl
	dialer := &net.Dialer{
		Timeout: t.timeout,
		Control: func(_, address string, _ syscall.RawConn) error {
			seen(address)
			if !plain {
				return nil
			}
			host, _, err := net.SplitHostPort(address)
			if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
				return errors.New("otel: the address does not resolve to loopback")
			}
			return nil
		},
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                  nil,
			DialContext:            dialer.DialContext,
			TLSClientConfig:        tc,
			ForceAttemptHTTP2:      true,
			MaxIdleConns:           4,
			IdleConnTimeout:        90 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       t.timeout,
	}, nil
}
