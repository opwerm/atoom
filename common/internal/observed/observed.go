// Package observed is the interceptor that tells atoom.id/common/observe of the calls of Connect, on both sides. codec.HandlerOptions
// and call.ClientOptions put it first, which makes it the outermost one.
package observed

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"

	"connectrpc.com/connect"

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
	return observe.Classify(code.String(), reason)
}

// panicked is the outcome of a call whose handler panicked: what recovers it, further out, answers so.
func panicked() observe.Outcome { return observe.Classify(connect.CodeInternal.String(), "") }

func (interceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		ctx, done := start(ctx, req.Spec())
		if done == nil {
			return next(ctx, req)
		}
		returned := false
		defer func() {
			if !returned {
				done(panicked())
			}
		}()
		res, err := next(ctx, req)
		returned = true
		done(outcome(err))
		return res, err
	}
}

func (interceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		ctx, done := start(ctx, conn.Spec())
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
		return &clientConn{StreamingClientConn: next(ctx, spec), ctx: ctx, done: done}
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
