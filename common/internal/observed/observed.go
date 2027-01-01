// Package observed is the interceptor that tells atoom.id/common/observe of the calls of Connect, on both sides. codec.HandlerOptions
// and call.ClientOptions put it first, which makes it the outermost one.
package observed

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	"connectrpc.com/connect"

	"atoom.id/common/internal/unknown"
	"atoom.id/common/observe"
	"atoom.id/common/refusal"
)

// Interceptor returns the interceptor. The side of a call is the one its spec says.
func Interceptor() connect.Interceptor { return interceptor{} }

type interceptor struct{}

func start(ctx context.Context, spec connect.Spec) (context.Context, func(observe.Outcome)) {
	side := observe.Server
	if spec.IsClient {
		side = observe.Client
	}
	return observe.Start(ctx, observe.Op{Side: side, Procedure: strings.TrimPrefix(spec.Procedure, "/"), Stream: spec.StreamType != connect.StreamTypeUnary})
}

// The one header that carries a trace.
const traceparent = "Traceparent"

// incoming hands the traceparent of a server's call to the observer, when it carries traces.
func incoming(ctx context.Context, spec connect.Spec, header func() http.Header) context.Context {
	if spec.IsClient || !observe.Propagates() {
		return ctx
	}
	if v := header().Get(traceparent); v != "" {
		return observe.Incoming(ctx, v)
	}
	return ctx
}

// outgoing writes the traceparent of a client's call, when the observer carries traces: the one of the call that is recorded, and
// none otherwise, also when the request is one that was sent before.
func outgoing(ctx context.Context, spec connect.Spec, header func() http.Header) {
	if !spec.IsClient || !observe.Propagates() {
		return
	}
	if v := observe.Outgoing(ctx); v != "" {
		header().Set(traceparent, v)
		return
	}
	header().Del(traceparent)
}

// outcome reads the error of a call. An error of a context that no Connect error wraps yet has the code Connect gives it.
func outcome(err error) observe.Outcome {
	if err == nil {
		return observe.Outcome{}
	}
	code := connect.CodeUnknown
	var cerr *connect.Error
	switch {
	case errors.As(err, &cerr):
		code = cerr.Code()
	case errors.Is(err, context.Canceled):
		code = connect.CodeCanceled
	case errors.Is(err, context.DeadlineExceeded):
		code = connect.CodeDeadlineExceeded
	}
	// A code that Connect does not name is a number of the peer.
	if code < connect.CodeCanceled || code > connect.CodeUnauthenticated {
		code = connect.CodeUnknown
	}
	reason, _ := refusal.Reason(err)
	out := observe.Classify(code.String(), reason)
	var refused *unknown.Refused
	if errors.As(err, &refused) {
		out.UnknownField = refused.Field
	}
	return out
}

// panicked is the outcome of a call whose handler panicked: what recovers it, further out, answers so.
func panicked() observe.Outcome { return observe.Classify(connect.CodeInternal.String(), "") }

func (interceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		spec := req.Spec()
		ctx = incoming(ctx, spec, req.Header)
		ctx, done := start(ctx, spec)
		if done == nil {
			return next(ctx, req)
		}
		returned := false
		defer func() {
			if !returned {
				done(panicked())
			}
		}()
		outgoing(ctx, spec, req.Header)
		res, err := next(ctx, req)
		returned = true
		done(outcome(err))
		return res, err
	}
}

func (interceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		spec := conn.Spec()
		ctx = incoming(ctx, spec, conn.RequestHeader)
		ctx, done := start(ctx, spec)
		if done == nil {
			return next(ctx, conn)
		}
		returned := false
		defer func() {
			if !returned {
				done(panicked())
			}
		}()
		err := next(ctx, conn)
		returned = true
		done(outcome(err))
		return err
	}
}

func (interceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		ctx, done := start(ctx, spec)
		if done == nil {
			return next(ctx, spec)
		}
		conn := next(ctx, spec)
		outgoing(ctx, spec, conn.RequestHeader)
		return &clientConn{StreamingClientConn: conn, ctx: ctx, done: done}
	}
}

// clientConn ends the call of a client's stream at the first of: Receive returns an error or io.EOF, CloseResponse. done counts its
// first use only.
type clientConn struct {
	connect.StreamingClientConn
	ctx    context.Context
	done   func(observe.Outcome)
	failed atomic.Pointer[error] // of the client's own sending: CloseResponse may be all that follows it
}

// keep notes an error of sending. io.EOF says that the server has ended the call, and Receive says how.
func (c *clientConn) keep(err error) error {
	if err != nil && !errors.Is(err, io.EOF) {
		kept := err
		c.failed.CompareAndSwap(nil, &kept)
	}
	return err
}

func (c *clientConn) Send(message any) error { return c.keep(c.StreamingClientConn.Send(message)) }

func (c *clientConn) CloseRequest() error { return c.keep(c.StreamingClientConn.CloseRequest()) }

func (c *clientConn) Receive(message any) error {
	err := c.StreamingClientConn.Receive(message)
	switch {
	case errors.Is(err, io.EOF):
		c.done(observe.Outcome{})
	case err != nil:
		c.done(outcome(err))
	}
	return err
}

func (c *clientConn) CloseResponse() error {
	err := c.StreamingClientConn.CloseResponse()
	end := err
	if failed := c.failed.Load(); failed != nil {
		end = *failed
	} else if end == nil {
		end = c.ctx.Err() // a stream closed because its context ended
	}
	c.done(outcome(end))
	return err
}
