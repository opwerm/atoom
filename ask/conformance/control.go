package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"atoom.id/ask"
	"atoom.id/socket"
)

// The paths of the control calls of the test driver, beside the port's own on its socket. They are no part of the contract: a
// program that serves them lets its caller answer its own questions, which only a test may.
const (
	ControlPosted = "/kit/posted"
	ControlPress  = "/kit/press"
	ControlNext   = "/kit/next"
)

// Control is the handler of the control calls over a sink.
func Control(s Sink) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+ControlPosted, func(w http.ResponseWriter, r *http.Request) {
		p, err := s.Posted(r.Context())
		if err != nil {
			http.Error(w, "posted", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(p)
	})
	mux.HandleFunc("POST "+ControlPress, func(w http.ResponseWriter, r *http.Request) {
		var p ask.Press
		if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&p) != nil {
			http.Error(w, "press", http.StatusBadRequest)
			return
		}
		v, err := s.Press(r.Context(), p)
		if err != nil {
			http.Error(w, "press", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(v)
	})
	mux.HandleFunc("POST "+ControlNext, func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(io.LimitReader(r.Body, 64))
		if err == nil {
			err = s.Next(r.Context(), Behaviour(b))
		}
		if err != nil {
			http.Error(w, "next", http.StatusBadRequest)
		}
	})
	return mux
}

type socketSink struct{ client *http.Client }

// SocketSink is the sink of a test driver that listens on a UNIX socket.
func SocketSink(path string) Sink { return socketSink{socket.Client(path)} }

func (s socketSink) do(ctx context.Context, method, path string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, "http://ask"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	res, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return errors.New("conformance: the control call failed: " + res.Status)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out)
}

func (s socketSink) Posted(ctx context.Context) (p []Posted, err error) {
	return p, s.do(ctx, http.MethodGet, ControlPosted, nil, &p)
}

func (s socketSink) Press(ctx context.Context, p ask.Press) (v ask.Verdict, err error) {
	b, err := json.Marshal(p)
	if err != nil {
		return 0, err
	}
	return v, s.do(ctx, http.MethodPost, ControlPress, b, &v)
}

func (s socketSink) Next(ctx context.Context, b Behaviour) error {
	return s.do(ctx, http.MethodPost, ControlNext, []byte(b), nil)
}
