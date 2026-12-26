package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"atoom.id/socket"
)

// The paths of the control calls of the test driver, beside the port's own on its socket. They are no part of the contract.
const (
	ControlTaken = "/kit/taken"
	ControlNext  = "/kit/next"
)

// Control is the handler of the control calls over a sink: how the test driver shows the kit what it was given.
func Control(s Sink) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+ControlTaken, func(w http.ResponseWriter, r *http.Request) {
		d, err := s.Taken(r.Context())
		if err != nil {
			http.Error(w, "taken", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(d)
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

func (s socketSink) do(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://notify"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	res, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err == nil && res.StatusCode != http.StatusOK {
		err = errors.New("conformance: the control call failed: " + res.Status)
	}
	return b, err
}

func (s socketSink) Taken(ctx context.Context) ([]Delivery, error) {
	b, err := s.do(ctx, http.MethodGet, ControlTaken, nil)
	if err != nil {
		return nil, err
	}
	var d []Delivery
	return d, json.Unmarshal(b, &d)
}

func (s socketSink) Next(ctx context.Context, b Behaviour) error {
	_, err := s.do(ctx, http.MethodPost, ControlNext, []byte(b))
	return err
}
