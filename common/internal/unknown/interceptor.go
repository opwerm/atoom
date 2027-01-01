package unknown

import (
	"context"
	"sync/atomic"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
)

// Refused is the cause of the error of this package, so that the observer's interceptor, in this process, can tell it from an error
// of a peer that has the same reason word.
type Refused struct {
	// Field is the field_path of the Refusal.
	Field string
}

// Error returns the reason, as the message of a Refusal of atoom is.
func (*Refused) Error() string { return Reason }

func refuse(place string) *connect.Error {
	err := connect.NewError(connect.CodeInvalidArgument, &Refused{Field: place})
	if d, derr := connect.NewErrorDetail(&commonv1alpha1.Refusal{Reason: Reason, FieldPath: place}); derr == nil {
		err.AddDetail(d)
	}
	return err
}

// Interceptor returns the interceptor of a handler that calls [Check] on every request message. It is put before the host's
// interceptors, so that what they decide from a request is not decided from one that is refused.
func Interceptor() connect.Interceptor { return interceptor{} }

type interceptor struct{}

func (interceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if m, ok := req.Any().(proto.Message); ok && !req.Spec().IsClient {
			if err := Check(m); err != nil {
				return nil, err
			}
		}
		return next(ctx, req)
	}
}

func (interceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

// WrapStreamingHandler checks every message of a request stream. A stream with a refused message ends with the refusal, whatever
// its handler returns, and sends nothing after it.
func (interceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		checked := &handlerConn{StreamingHandlerConn: conn}
		err := next(ctx, checked)
		if refused := checked.refused.Load(); refused != nil {
			return refused
		}
		return err
	}
}

type handlerConn struct {
	connect.StreamingHandlerConn
	// refused is set by the goroutine that receives, and may be read by the one that sends.
	refused atomic.Pointer[connect.Error]
}

func (c *handlerConn) Receive(message any) error {
	if refused := c.refused.Load(); refused != nil {
		return refused
	}
	if err := c.StreamingHandlerConn.Receive(message); err != nil {
		return err
	}
	if m, ok := message.(proto.Message); ok {
		if err := Check(m); err != nil {
			refused := err.(*connect.Error)
			c.refused.Store(refused)
			return refused
		}
	}
	return nil
}

func (c *handlerConn) Send(message any) error {
	if refused := c.refused.Load(); refused != nil {
		return refused
	}
	return c.StreamingHandlerConn.Send(message)
}
