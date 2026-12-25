package model_test

// The walls of an upload, held on a client stream of a plain message: the library has no contract of its own.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"atoom.id/common/codec"
	"atoom.id/model"
)

const procedure = "/atoom.test.v1.TestService/Upload"

// read reads the whole request and answers nothing.
func read(_ context.Context, stream *connect.ClientStream[wrapperspb.StringValue]) (*connect.Response[wrapperspb.StringValue], error) {
	for stream.Receive() {
		continue
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}
	return connect.NewResponse(&wrapperspb.StringValue{}), nil
}

func handler(upload model.Upload, opts ...connect.HandlerOption) http.Handler {
	return model.LimitUpload(upload, procedure, connect.NewClientStreamHandler(procedure, read, codec.HandlerOptions(append([]connect.HandlerOption{connect.WithReadMaxBytes(model.ReadMaxBytes)}, opts...)...)...))
}

func client(server *httptest.Server, opts ...connect.ClientOption) *connect.Client[wrapperspb.StringValue, wrapperspb.StringValue] {
	return connect.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](server.Client(), server.URL+procedure, opts...)
}

// A message over ReadMaxBytes is not read, also when it arrives compressed and small; an option of the host's may say otherwise.
func TestAMessageOverTheReadLimitIsRefused(t *testing.T) {
	for name, c := range map[string]struct {
		text    int
		handler []connect.HandlerOption
		client  []connect.ClientOption
		code    connect.Code
	}{
		"under":           {text: model.ReadMaxBytes - 1024},
		"over":            {text: model.ReadMaxBytes + 1, code: connect.CodeResourceExhausted},
		"over, gzip":      {text: model.ReadMaxBytes + 1, client: []connect.ClientOption{connect.WithSendGzip()}, code: connect.CodeResourceExhausted},
		"under, gzip":     {text: model.ReadMaxBytes - 1024, client: []connect.ClientOption{connect.WithSendGzip()}},
		"the host's word": {text: model.ReadMaxBytes + 1, handler: []connect.HandlerOption{connect.WithReadMaxBytes(2 * model.ReadMaxBytes)}},
	} {
		server := httptest.NewServer(handler(model.Upload{}, c.handler...))
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		stream := client(server, c.client...).CallClientStream(ctx)
		_ = stream.Send(&wrapperspb.StringValue{Value: strings.Repeat("a", c.text)})
		_, err := stream.CloseAndReceive()
		cancel()
		server.Close()
		switch {
		case c.code == 0 && err != nil:
			t.Errorf("%s: %v", name, err)
		case c.code != 0 && connect.CodeOf(err) != c.code:
			t.Errorf("%s: %v, want %v", name, err, c.code)
		}
	}
}

// A host that sends its first message and then nothing does not keep its place: the handler gives the read up after Upload.Idle.
func TestAnIdleUploadIsGivenUp(t *testing.T) {
	h := handler(model.Upload{Idle: 100 * time.Millisecond})
	returned := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r)
		close(returned)
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel() // before server.Close, which waits for the handler
	stream := client(server).CallClientStream(ctx)
	if err := stream.Send(&wrapperspb.StringValue{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Error("the handler still waits for the rest of the request")
	}
}
