package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
)

// event and result are the parts of the HTTP API's event, form 2.0, that this program uses. (httptest.ResponseRecorder is a plain recorder of
// an answer; a released program would have its own.)
type event struct {
	RawPath        string `json:"rawPath"`
	Body           string `json:"body"`
	Base64         bool   `json:"isBase64Encoded"`
	RequestContext struct {
		HTTP struct {
			Method string `json:"method"`
		} `json:"http"`
	} `json:"requestContext"`
}

type result struct {
	Status int    `json:"statusCode"`
	Body   string `json:"body"`
}

// function is the loop of a Lambda function over the Runtime API: one event at a time, each a request to h.
func function(ctx context.Context, api string, h http.Handler) error {
	base := "http://" + api + "/2018-06-01/runtime/invocation/"
	ask := func(method, path string, body []byte) (*http.Response, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(body)) //nolint:gosec // Lambda's own API, at the address that Lambda gives
		if err != nil {
			return nil, nil, err
		}
		res, err := http.DefaultClient.Do(req) //nolint:gosec // Lambda's own API, at the address that Lambda gives
		if err != nil {
			return nil, nil, err
		}
		defer func() { _ = res.Body.Close() }()
		answer, err := io.ReadAll(res.Body)
		if err == nil && res.StatusCode/100 != 2 {
			err = fmt.Errorf("the Runtime API: %s", res.Status)
		}
		return res, answer, err
	}
	for {
		res, body, err := ask(http.MethodGet, "next", nil)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		out := result{Status: http.StatusBadRequest}
		var e event
		if json.Unmarshal(body, &e) == nil {
			text := []byte(e.Body)
			if e.Base64 {
				text, err = base64.StdEncoding.DecodeString(e.Body)
			}
			req, bad := http.NewRequestWithContext(ctx, e.RequestContext.HTTP.Method, e.RawPath, bytes.NewReader(text))
			if err == nil && bad == nil {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				out = result{Status: w.Code, Body: w.Body.String()}
			}
		}
		answer, err := json.Marshal(out)
		if err != nil {
			return err
		}
		if _, _, err := ask(http.MethodPost, res.Header.Get("Lambda-Runtime-Aws-Request-Id")+"/response", answer); err != nil {
			return err
		}
	}
}
