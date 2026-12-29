package scanblocks

// The layout server finds the blocks of a page and their reading order. It takes the picture as it came, at POST /v1/layout, and
// answers with the pieces to be read.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"atoom.id/convert"
	"atoom.id/model"
	client "atoom.id/model/openai"
)

// The most that is taken of an answer of the layout server.
const (
	maxLayoutBytes = 1 << 20
	maxPieces      = 1000
	maxRetryAfter  = 24 * time.Hour
)

// Layout are the settings of the layout server.
type Layout struct {
	// Address is the server, in the forms of the model server's: "http://host:port", "https://..." or "unix:/path".
	Address string
	// AllowPlainHTTP lets the driver speak http without TLS to an address that is not loopback.
	AllowPlainHTTP bool
	// Reach is how far the picture travels to it; required: machine or network. A hosted one is refused.
	Reach model.Reach
	// Build is what the server must say of itself; required. An answer of another build is refused as engine, so that the build of
	// the driver stays true.
	Build string
}

type layout struct {
	server *client.Server
	build  string
	logger *slog.Logger
}

func newLayout(o Layout, logger *slog.Logger) (*layout, error) {
	switch {
	case o.Reach != model.ReachMachine && o.Reach != model.ReachNetwork:
		return nil, errors.New("scan-blocks: the reach of the layout server is required: machine or network")
	case o.Build == "" || len(o.Build) > 256 || strings.ContainsFunc(o.Build, unicode.IsControl):
		return nil, errors.New("scan-blocks: the build of the layout server is required, at most 256 bytes and one line")
	}
	s, err := client.NewServer(o.Address, o.Reach, o.AllowPlainHTTP, "layout")
	if err != nil {
		return nil, errors.New("scan-blocks: the layout server: " + strings.TrimPrefix(err.Error(), "openai: "))
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &layout{server: s, build: o.Build, logger: logger}, nil
}

// found is an answer of the layout server.
type found struct {
	Build  string  `json:"build"`
	Width  int     `json:"width"`
	Height int     `json:"height"`
	Pieces []block `json:"pieces"`
}

// block is one piece of a page: one box, or several that are read as one picture.
type block struct {
	Label  string   `json:"label"`
	Boxes  [][]int  `json:"boxes"`
	Aligns []string `json:"aligns"`
}

// failure is why there is no answer.
type failure struct {
	reason     string
	sent       bool // the picture left the driver
	status     int
	cause      string // for the log: where it failed
	retryAfter time.Duration
}

// find asks once for the pieces of the picture, whose bytes are data of the media type kind, width by height when upright.
func (l *layout) find(ctx context.Context, data []byte, kind string, width, height int) ([]block, *failure) {
	start := time.Now()
	pieces, f := l.ask(ctx, data, kind, width, height)
	seen, outcome := f, "ok"
	if seen == nil {
		seen = &failure{sent: true, status: http.StatusOK}
	} else {
		outcome = seen.reason
		if errors.Is(ctx.Err(), context.Canceled) {
			outcome = "cancelled"
		}
	}
	l.logger.LogAttrs(ctx, slog.LevelInfo, "layout: a call",
		slog.String("outcome", outcome), slog.Bool("sent", seen.sent), slog.Int("status", seen.status),
		slog.String("failed_at", seen.cause), slog.Int("pieces", len(pieces)), slog.Int("request_bytes", len(data)),
		slog.Int64("ms", time.Since(start).Milliseconds()))
	return pieces, f
}

func (l *layout) ask(ctx context.Context, data []byte, kind string, width, height int) ([]block, *failure) {
	wrote := new(atomic.Bool)
	tctx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteHeaders: func() { wrote.Store(true) }})
	req, err := http.NewRequestWithContext(tctx, http.MethodPost, l.server.URL, bytes.NewReader(data))
	if err != nil {
		return nil, &failure{reason: convert.ReasonKilled, cause: "request"}
	}
	req.GetBody = nil // never sent again
	req.Header.Set("Content-Type", kind)
	req.Header.Set("Accept", "application/json")
	res, err := l.server.HTTP.Do(req)
	if err != nil {
		f := &failure{reason: convert.ReasonEngine, sent: wrote.Load(), cause: "connection"}
		if f.sent {
			f.reason = convert.ReasonKilled
		}
		return nil, f
	}
	defer func() { _ = res.Body.Close() }()
	f := &failure{reason: convert.ReasonKilled, sent: true, status: res.StatusCode, cause: "status"}
	if res.StatusCode != http.StatusOK {
		// The body is not read: the reason is in the status.
		f.ofStatus(res.Header.Get("Retry-After"))
		return nil, f
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxLayoutBytes+1))
	var a found
	switch {
	case err != nil:
		f.cause = "read"
	case len(raw) > maxLayoutBytes:
		f.cause = "size"
	case json.Unmarshal(raw, &a) != nil:
		f.cause = "body"
	case a.Build != l.build:
		f.reason, f.cause = convert.ReasonEngine, "build"
	case a.Width != width || a.Height != height:
		f.reason, f.cause = convert.ReasonEngine, "picture size"
	case !a.fits():
		f.cause = "pieces"
	default:
		return a.Pieces, nil
	}
	return nil, f
}

// ofStatus sorts an answer that is not 200.
func (f *failure) ofStatus(retryAfter string) {
	switch f.status {
	case http.StatusBadRequest:
		f.reason = convert.ReasonBroken
	case http.StatusRequestEntityTooLarge:
		f.reason = convert.ReasonBound
	case http.StatusTooManyRequests:
		f.reason = convert.ReasonQuota
		if s, err := strconv.ParseUint(retryAfter, 10, 31); err == nil {
			f.retryAfter = min(time.Duration(s)*time.Second, maxRetryAfter)
		}
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		f.reason = convert.ReasonDenied
	case http.StatusRequestTimeout:
		f.reason = convert.ReasonSlow
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		f.reason = convert.ReasonEngine
	}
}

// fits says that the pieces can be cut from the picture the answer speaks of.
func (a *found) fits() bool {
	if len(a.Pieces) > maxPieces {
		return false
	}
	for _, p := range a.Pieces {
		if len(p.Boxes) == 0 || len(p.Aligns) != len(p.Boxes)-1 {
			return false
		}
		for _, b := range p.Boxes {
			if len(b) != 4 || b[0] < 0 || b[0] >= b[2] || b[2] > a.Width || b[1] < 0 || b[1] >= b[3] || b[3] > a.Height {
				return false
			}
		}
		for _, align := range p.Aligns {
			if align != "left" && align != "right" && align != "center" {
				return false
			}
		}
	}
	return true
}
