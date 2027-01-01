package start_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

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
		"a reset connection":           {connect.NewError(connect.CodeCanceled, fmt.Errorf("read: %w", syscall.ECONNRESET)), "connection lost"},
		"a broken pipe":                {connect.NewError(connect.CodeCanceled, fmt.Errorf("write: %w", syscall.EPIPE)), "connection lost"},
		"cancelled by the other side":  {connect.NewWireError(connect.CodeCanceled, syscall.ECONNRESET), ""},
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

// A server that resets two connections and then answers: the program waits for it.
func TestTemporaryOfAReset(t *testing.T) {
	var calls atomic.Int32
	answers := connect.NewUnaryHandler("/t.S/M",
		func(context.Context, *connect.Request[emptypb.Empty]) (*connect.Response[emptypb.Empty], error) {
			return connect.NewResponse(&emptypb.Empty{}), nil
		})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > 2 {
			answers.ServeHTTP(w, r)
			return
		}
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		// With no time to linger, Close sends a reset and no orderly end.
		if err := conn.(*net.TCPConn).SetLinger(0); err != nil {
			t.Error(err)
		}
		_ = conn.Close()
	}))
	defer server.Close()
	transport := &http.Transport{DisableKeepAlives: true}
	client := connect.NewClient[emptypb.Empty, emptypb.Empty](&http.Client{Transport: transport}, server.URL+"/t.S/M")

	var reasons []string
	err := start.Wait{Max: time.Minute, Cap: time.Millisecond, Log: quiet()}.Do(t.Context(), "the server",
		func(ctx context.Context) error {
			_, err := client.CallUnary(ctx, connect.NewRequest(&emptypb.Empty{}))
			if err != nil && !errors.Is(err, syscall.ECONNRESET) {
				t.Errorf("not a reset: %v", err)
			}
			return err
		}, func(err error) string {
			reasons = append(reasons, start.Temporary(err))
			return start.Temporary(err)
		})
	if err != nil || !slices.Equal(reasons, []string{"connection lost", "connection lost"}) {
		t.Fatalf("%v, reasons %q", err, reasons)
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
