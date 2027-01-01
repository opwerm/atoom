package start_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/emptypb"

	"atoom.id/common/refusal"
	"atoom.id/common/start"
)

func TestTemporary(t *testing.T) {
	text := errors.New("text")
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"nil":                          {nil, ""},
		"any error":                    {text, ""},
		"unavailable from the other":   {connect.NewWireError(connect.CodeUnavailable, text), "unavailable"},
		"unavailable, wrapped":         {fmt.Errorf("x: %w", connect.NewWireError(connect.CodeUnavailable, text)), "unavailable"},
		"unavailable of a refusal":     {refusal.New(connect.CodeUnavailable, "engine", ""), "unavailable"},
		"unavailable of the client":    {connect.NewError(connect.CodeUnavailable, text), "connection lost"},
		"deadline of the other":        {connect.NewWireError(connect.CodeDeadlineExceeded, text), "no answer in time"},
		"deadline of the client":       {connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded), "no answer in time"},
		"a deadline":                   {context.DeadlineExceeded, "no answer in time"},
		"a deadline, wrapped":          {fmt.Errorf("x: %w", context.DeadlineExceeded), "no answer in time"},
		"busy":                         {refusal.New(connect.CodeResourceExhausted, "busy", ""), "busy"},
		"locked":                       {refusal.New(connect.CodeFailedPrecondition, "locked", ""), "locked"},
		"busy under another code":      {refusal.New(connect.CodeFailedPrecondition, "busy", ""), ""},
		"locked under another code":    {refusal.New(connect.CodePermissionDenied, "locked", ""), ""},
		"too large":                    {connect.NewWireError(connect.CodeResourceExhausted, text), ""},
		"another refusal":              {refusal.New(connect.CodeFailedPrecondition, "no_key", ""), ""},
		"denied":                       {connect.NewWireError(connect.CodePermissionDenied, text), ""},
		"cancelled":                    {context.Canceled, ""},
		"cancelled, as Connect has it": {connect.NewError(connect.CodeCanceled, context.Canceled), ""},
		"cancelled under unavailable":  {connect.NewError(connect.CodeUnavailable, context.Canceled), ""},
	} {
		if got := start.Temporary(c.err); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// The same through a real client, for what Connect itself makes of an answer and of a connection that does not come.
func TestTemporaryOfACall(t *testing.T) {
	var answer error
	server := httptest.NewServer(connect.NewUnaryHandler("/t.S/M",
		func(context.Context, *connect.Request[emptypb.Empty]) (*connect.Response[emptypb.Empty], error) {
			return nil, answer
		}))
	defer server.Close()
	call := func() error {
		client := connect.NewClient[emptypb.Empty, emptypb.Empty](http.DefaultClient, server.URL+"/t.S/M")
		_, err := client.CallUnary(t.Context(), connect.NewRequest(&emptypb.Empty{}))
		return err
	}
	for want, sent := range map[string]error{
		"unavailable": connect.NewError(connect.CodeUnavailable, errors.New("x")),
		"busy":        refusal.New(connect.CodeResourceExhausted, "busy", ""),
		"locked":      refusal.New(connect.CodeFailedPrecondition, "locked", ""),
		"":            connect.NewError(connect.CodePermissionDenied, errors.New("x")),
	} {
		answer = sent
		if err := call(); start.Temporary(err) != want {
			t.Errorf("%v: %q, want %q", err, start.Temporary(err), want)
		}
	}
	server.Close()
	if err := call(); start.Temporary(err) != "connection lost" {
		t.Errorf("a server that is gone: %v: %q", err, start.Temporary(err))
	}
}
