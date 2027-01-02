package socket

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// metricsPath is the one page of the listener of the metrics.
const metricsPath = "/metrics"

// The limits of the listener of the metrics. A scrape is one short request without a body.
const (
	metricsHeaderBytes = 8 << 10
	metricsReadLimit   = 10 * time.Second
	metricsWriteLimit  = 30 * time.Second
	metricsStopGrace   = time.Second
)

// Metrics is the flag --metrics of a thin main: where it gives its metrics to be read, on a listener of its own. Without the flag
// nothing listens.
//
//	--metrics HOST:PORT    TCP, without TLS and without a check of the caller; an empty host is every interface
//	--metrics unix:PATH    a UNIX socket of mode 0600
//
// The listener answers GET /metrics without a body, and nothing else. What the page says is the program's: it gives an
// [http.Handler], so this package knows nothing about metrics.
type Metrics struct{ network, address string }

// Register adds the flag to fs. Call it before fs.Parse.
func (m *Metrics) Register(fs *flag.FlagSet) {
	fs.Func("metrics", "give the metrics to be read, on a listener of its own: host:port or unix:/path (default: no listener)", m.set)
}

func (m *Metrics) set(s string) error {
	if path, ok := strings.CutPrefix(s, "unix:"); ok {
		if path == "" {
			return errors.New("unix: needs a path")
		}
		m.network, m.address = "unix", path
		return nil
	}
	if _, port, err := net.SplitHostPort(s); err != nil || port == "" {
		return errors.New("host:port or unix:/path")
	}
	m.network, m.address = "tcp", s
	return nil
}

// Wanted says whether the flag was given.
func (m *Metrics) Wanted() bool { return m.address != "" }

// Serve listens and answers GET /metrics with page until stop is called. Without the flag it does nothing, and page may be nil.
func (m *Metrics) Serve(page http.Handler) (stop func(), err error) {
	if !m.Wanted() {
		return func() {}, nil
	}
	if page == nil {
		return nil, errors.New("metrics: there is no page to serve")
	}
	var ln net.Listener
	var file socketFile
	if m.network == "unix" {
		ln, file, err = listen(m.address, 0o600, 0)
	} else {
		ln, err = net.Listen(m.network, m.address)
	}
	if err != nil {
		return nil, fmt.Errorf("metrics: %w", err)
	}
	srv := &http.Server{
		Handler:                      metricsOnly(page),
		ReadTimeout:                  metricsReadLimit,
		WriteTimeout:                 metricsWriteLimit,
		IdleTimeout:                  metricsReadLimit,
		MaxHeaderBytes:               metricsHeaderBytes,
		DisableGeneralOptionsHandler: true,
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), metricsStopGrace)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			_ = srv.Close()
		}
		<-done
		if m.network == "unix" {
			file.remove()
		}
	}, nil
}

// metricsOnly hands GET /metrics without a body to page, and answers everything else itself.
func metricsOnly(page http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path != metricsPath:
			http.NotFound(w, r)
		case r.Method != http.MethodGet:
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		case r.ContentLength != 0:
			// The body is not read, and the connection is not used again.
			w.Header().Set("Connection", "close")
			http.Error(w, "no body", http.StatusRequestEntityTooLarge)
		default:
			page.ServeHTTP(w, r)
		}
	})
}
