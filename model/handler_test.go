package model_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/model"
	modelv1alpha1 "atoom.id/model/gen/atoom/model/v1alpha1"
	"atoom.id/model/gen/atoom/model/v1alpha1/modelv1alpha1connect"
)

// uploadService reads the whole request and answers nothing.
type uploadService struct {
	modelv1alpha1connect.UnimplementedModelServiceHandler
}

func (uploadService) Generate(_ context.Context, stream *connect.ClientStream[modelv1alpha1.GenerateRequest]) (*connect.Response[modelv1alpha1.GenerateResponse], error) {
	for stream.Receive() {
		continue
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}
	return connect.NewResponse(&modelv1alpha1.GenerateResponse{}), nil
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
		path, h := model.NewHandler(uploadService{}, model.Upload{}, c.handler...)
		mux := http.NewServeMux()
		mux.Handle(path, h)
		server := httptest.NewServer(mux)
		client := modelv1alpha1connect.NewModelServiceClient(server.Client(), server.URL, c.client...)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		_, err := model.Send(ctx, client, model.NewRequest("i", "v", 1, modelv1alpha1.Reach_REACH_MACHINE).Text(strings.Repeat("a", c.text)))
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

// A host that sends its task and then nothing does not keep its place: the handler gives the read up after Upload.Idle.
func TestAnIdleUploadIsGivenUp(t *testing.T) {
	path, h := model.NewHandler(uploadService{}, model.Upload{Idle: 100 * time.Millisecond})
	returned := make(chan struct{})
	mux := http.NewServeMux()
	mux.Handle(path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r)
		close(returned)
	}))
	server := httptest.NewServer(mux)
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel() // before server.Close, which waits for the handler
	stream := modelv1alpha1connect.NewModelServiceClient(server.Client(), server.URL).Generate(ctx)
	if err := stream.Send(&modelv1alpha1.GenerateRequest{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Error("the handler still waits for the rest of the request")
	}
}
