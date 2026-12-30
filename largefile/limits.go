package largefile

import (
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"atoom.id/largefile/gen/atoom/largefile/v1alpha1/largefilev1alpha1connect"
)

// Limits bound how long a driver waits for a caller. They never bound the work of the store itself. A host sets no default
// deadline on Create and Read: a large file takes what it takes.
type Limits struct {
	// UploadIdle is the longest one read of an upload may wait; 0 is [DefaultUploadIdle].
	UploadIdle time.Duration
	// UploadMax is the longest a whole upload may take to arrive; 0 is [DefaultUploadMax]. A call that names a shorter timeout
	// gets that one. It allows for the speed that a host limits a copy to.
	UploadMax time.Duration
	// DownloadIdle is the longest one write of a download may wait for the caller to take it; 0 is [DefaultDownloadIdle]. There is
	// no largest time for a download.
	DownloadIdle time.Duration
}

// The bounds of [Limits] that set none.
const (
	DefaultUploadIdle   = 30 * time.Second
	DefaultUploadMax    = 6 * time.Hour
	DefaultDownloadIdle = 2 * time.Minute
)

func (l Limits) filled() Limits {
	if l.UploadIdle <= 0 {
		l.UploadIdle = DefaultUploadIdle
	}
	if l.UploadMax <= 0 {
		l.UploadMax = DefaultUploadMax
	}
	if l.DownloadIdle <= 0 {
		l.DownloadIdle = DefaultDownloadIdle
	}
	return l
}

// limit gives the request of Create a read deadline, and each write of the answer of Read a write deadline, on the connection or
// stream (http.ResponseController), so it needs a server that supports them, as net/http does over HTTP/1.1 and HTTP/2.
func limit(l Limits, next http.Handler) http.Handler {
	l = l.filled()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, largefilev1alpha1connect.LargeFileServiceCreateProcedure),
			strings.HasSuffix(r.URL.Path, largefilev1alpha1connect.LargeFileServicePartProcedure):
			most := l.UploadMax
			if t, ok := callTimeout(r.Header); ok && t < most {
				most = t
			}
			body := &timedBody{ReadCloser: r.Body, rc: http.NewResponseController(w), end: time.Now().Add(most), idle: l.UploadIdle}
			r2 := r.WithContext(r.Context())
			r2.Body = body
			body.deadline(body.end)
			next.ServeHTTP(w, r2)
		case strings.HasSuffix(r.URL.Path, largefilev1alpha1connect.LargeFileServiceReadProcedure):
			next.ServeHTTP(&timedWriter{ResponseWriter: w, rc: http.NewResponseController(w), idle: l.DownloadIdle}, r)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

type timedBody struct {
	io.ReadCloser
	rc   *http.ResponseController
	end  time.Time
	idle time.Duration
}

// deadline sets the read deadline. A server with no deadlines (an adapter that has the whole request already) says so, and needs none.
func (b *timedBody) deadline(t time.Time) { _ = b.rc.SetReadDeadline(t) }

func (b *timedBody) Read(p []byte) (int, error) {
	d := time.Now().Add(b.idle)
	if b.end.Before(d) {
		d = b.end
	}
	b.deadline(d)
	n, err := b.ReadCloser.Read(p)
	switch {
	case errors.Is(err, io.EOF):
		b.deadline(time.Time{}) // the request is whole: nothing that follows is bounded here
	case errors.Is(err, os.ErrDeadlineExceeded):
		err = connect.NewError(connect.CodeDeadlineExceeded, errors.New("the request took too long to arrive"))
	default:
		b.deadline(b.end) // the time the driver takes with these bytes is not idle time of the caller
	}
	return n, err
}

// timedWriter bounds each write and flush, and nothing between them: the time the driver takes to read its file is not the
// caller's.
type timedWriter struct {
	http.ResponseWriter
	rc   *http.ResponseController
	idle time.Duration
}

func (w *timedWriter) arm()    { _ = w.rc.SetWriteDeadline(time.Now().Add(w.idle)) }
func (w *timedWriter) disarm() { _ = w.rc.SetWriteDeadline(time.Time{}) }

func (w *timedWriter) Write(p []byte) (int, error) {
	w.arm()
	defer w.disarm()
	return w.ResponseWriter.Write(p)
}

// Flush makes the writer an [http.Flusher], which the Connect handler of a stream needs.
func (w *timedWriter) Flush() {
	w.arm()
	defer w.disarm()
	_ = w.rc.Flush()
}

// Unwrap lets [http.ResponseController] reach the server's writer.
func (w *timedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// callTimeout is the timeout the caller named, in the header of the Connect or the gRPC protocol.
func callTimeout(h http.Header) (time.Duration, bool) {
	value, unit := h.Get("Connect-Timeout-Ms"), time.Millisecond
	if value == "" {
		g := h.Get("Grpc-Timeout")
		if len(g) < 2 {
			return 0, false
		}
		units := map[byte]time.Duration{'H': time.Hour, 'M': time.Minute, 'S': time.Second, 'm': time.Millisecond, 'u': time.Microsecond, 'n': time.Nanosecond}
		var ok bool
		if unit, ok = units[g[len(g)-1]]; !ok {
			return 0, false
		}
		value = g[:len(g)-1]
	}
	n, err := strconv.ParseUint(value, 10, 32)
	if err != nil || time.Duration(n) > math.MaxInt64/unit {
		return 0, false // unreadable, or longer than any bound here
	}
	return time.Duration(n) * unit, true
}
