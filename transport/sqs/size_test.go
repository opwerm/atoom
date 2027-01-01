package sqs_test

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	awssqs "github.com/aws/aws-sdk-go-v2/service/sqs"
	"google.golang.org/protobuf/proto"

	transportv1alpha1 "atoom.id/transport/gen/atoom/transport/v1alpha1"
	"atoom.id/transport/sqs"
	"atoom.id/transport/sqs/internal/sqsfake"
)

// weighed is the fake that notes the size of the last message sent, as SQS counts it: the body, and of each attribute its name, its data
// type and its value.
type weighed struct {
	*sqsfake.Fake
	size int
}

func (w *weighed) SendMessage(ctx context.Context, in *awssqs.SendMessageInput, opts ...func(*awssqs.Options)) (*awssqs.SendMessageOutput, error) {
	w.size = len(*in.MessageBody)
	for name, v := range in.MessageAttributes {
		w.size += len(name) + len(*v.DataType) + len(*v.StringValue)
	}
	return w.Fake.SendMessage(ctx, in, opts...)
}

// The largest message under the longest name fits the queue it is bounded for, and one of three octets more would not. The fake and
// ElasticMQ count no attribute, so this is where the sum is held.
func TestTheLargestMessageFitsTheQueueWithItsAttribute(t *testing.T) {
	for _, tc := range []struct {
		what              string
		set, bound, queue int
	}{
		{"default", 0, sqs.MessageMax, 256 * 1024},
		{"the most a host may set", sqs.MessageMaxLimit, sqs.MessageMaxLimit, 1024 * 1024},
	} {
		t.Run(tc.what, func(t *testing.T) {
			w := &weighed{Fake: sqsfake.New()}
			opts := fakeOpts(w.Fake)
			opts.SQS = w
			opts.MessageMax = tc.set
			opts.Emitter = strings.Repeat("e", sqs.EmitterMax)
			c, _ := mount(t, opts)
			// The id "u" takes three octets, the payload's tag one and its length three.
			m := &transportv1alpha1.Message{Id: "u", Payload: make([]byte, tc.bound-7)}
			if proto.Size(m) != tc.bound {
				t.Fatalf("a message of %d octets, want %d", proto.Size(m), tc.bound)
			}
			if _, err := c.Emit(context.Background(), connect.NewRequest(&transportv1alpha1.EmitRequest{Message: m})); err != nil {
				t.Fatal(err)
			}
			if w.size > tc.queue || w.size+4 <= tc.queue {
				t.Fatalf("%d octets for a queue of %d", w.size, tc.queue)
			}
		})
	}
}
