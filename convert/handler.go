package convert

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

	"atoom.id/common/codec"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
)

// Upload bounds how long a driver waits for the bytes of a file. A host that freezes would otherwise keep its place: the end of a
// call's context does not interrupt a read of the request. The bounds hold while the request is read and no longer: they never cut the
// conversion.
type Upload struct {
	// Idle is the longest one read of the request may wait; 0 is [DefaultUploadIdle]. Where the server hands on whole messages, as
	// socket.Serve does, one read is one message.
	Idle time.Duration
	// Max is the longest the whole request may take; 0 is [DefaultUploadMax]. A call that names a shorter timeout gets that one.
	Max time.Duration
}

// The bounds of an [Upload] that sets none.
const (
	DefaultUploadIdle = 30 * time.Second
	DefaultUploadMax  = 10 * time.Minute
)

// ReadMaxBytes is the most bytes a handler of [NewHandler] reads of one message of a request, also once decompressed: a larger
// one is resource_exhausted. [Send] makes chunks of [ChunkBytes].
const ReadMaxBytes = 4 << 20

// NewHandler returns the path and the handler of a driver's service: the Connect handler with the codecs that echo nothing, behind
// the bounds of the upload, with at most [ReadMaxBytes] of a message unless an option of the host's says otherwise. Every driver
// serves itself through it.
func NewHandler(svc convertv1alpha1connect.ConvertServiceHandler, upload Upload, opts ...connect.HandlerOption) (string, http.Handler) {
	path, h := convertv1alpha1connect.NewConvertServiceHandler(svc, codec.HandlerOptions(append([]connect.HandlerOption{connect.WithReadMaxBytes(ReadMaxBytes)}, opts...)...)...)
	return path, LimitUpload(upload, h)
}

// LimitUpload is the middleware of [NewHandler]: it gives the request of Convert and of Draw a read deadline on its connection or stream
// (http.ResponseController), so it needs a server that supports one, as net/http does over HTTP/1.1 and HTTP/2. A read that passes the
// deadline ends the call with deadline_exceeded and no reason.
func LimitUpload(u Upload, next http.Handler) http.Handler {
	if u.Idle <= 0 {
		u.Idle = DefaultUploadIdle
	}
	if u.Max <= 0 {
		u.Max = DefaultUploadMax
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, convertv1alpha1connect.ConvertServiceConvertProcedure) &&
			!strings.HasSuffix(r.URL.Path, convertv1alpha1connect.ConvertServiceDrawProcedure) {
			next.ServeHTTP(w, r)
			return
		}
		limit := u.Max
		if t, ok := callTimeout(r.Header); ok && t < limit {
			limit = t
		}
		body := &timedBody{ReadCloser: r.Body, rc: http.NewResponseController(w), end: time.Now().Add(limit), idle: u.Idle}
		r2 := r.WithContext(r.Context())
		r2.Body = body
		body.deadline(body.end)
		next.ServeHTTP(w, r2)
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
