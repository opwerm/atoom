package yubikey

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"

	cardv1alpha1 "atoom.id/key/gen/atoom/key/card/v1alpha1"
	"atoom.id/key/gen/atoom/key/card/v1alpha1/cardv1alpha1connect"
	"atoom.id/key/pivattest/pivtest"
)

// What the handler of the card service reads: the requests carry secrets.

// cardServer is the card service alone, over HTTP/2 so that gRPC can call it, with the count of the calls that the host's rule was
// asked about.
func cardServer(t *testing.T, opts ...connect.HandlerOption) (srv *httptest.Server, c *fakeCard, asked *int) {
	t.Helper()
	w := newWorld(t)
	c = w.addCard(pivtest.Options{}, attestAs{})
	asked = new(int)
	o := cardOptions()
	o.Card.Allow = func(context.Context, CardCall) error { *asked++; return nil }
	s, err := w.start(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	path, h, err := s.CardHandler(opts...)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle(path, h)
	srv = httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, c, asked
}

// protocols are the three that a client of the handler may speak.
func protocols() map[string][]connect.ClientOption {
	return map[string][]connect.ClientOption{"Connect": nil, "gRPC": {connect.WithGRPC()}, "gRPC-Web": {connect.WithGRPCWeb()}}
}

// post sends a body as it is to ChangePin and returns the whole answer: the status, the headers, the body and the trailers.
func post(t *testing.T, srv *httptest.Server, contentType string, body []byte) string {
	t.Helper()
	res, err := srv.Client().Post(srv.URL+cardv1alpha1connect.CardServiceChangePinProcedure, contentType, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	out.WriteString(res.Status + " ")
	_ = res.Header.Write(&out)
	out.Write(b)
	_ = res.Trailer.Write(&out)
	return out.String()
}

// The three protocols work with binary Protobuf; JSON is refused before the body is read, and no answer repeats what was sent.
func TestTheCardServiceTakesBinaryProtobufOnly(t *testing.T) {
	srv, c, asked := cardServer(t)
	before := len(c.card.Log())
	// A value that is no base64: a decoder of JSON repeats it in its error.
	const secret = "my.pin!"
	jsonBody := []byte(`{"currentPin":"` + secret + `","newPin":"x"}`)
	enveloped := append([]byte{0, 0, 0, 0, byte(len(jsonBody) & 0xFF)}, jsonBody...)
	for _, v := range []struct {
		contentType string
		body        []byte
	}{
		{"application/json", jsonBody},
		{"application/json; charset=utf-8", jsonBody},
		{"application/json; charset=UTF-8", jsonBody},
		{"application/grpc+json", enveloped},
		{"application/grpc-web+json", enveloped},
		{"application/proto", jsonBody},
		{"application/grpc", enveloped},
		{"application/grpc-web+proto", enveloped},
	} {
		if answer := post(t, srv, v.contentType, v.body); strings.Contains(answer, "pin!") {
			t.Errorf("%s: the answer repeats the request: %s", v.contentType, answer)
		}
	}
	if answer := post(t, srv, "application/json", jsonBody); !strings.Contains(answer, `"code":"invalid_argument"`) ||
		!strings.Contains(answer, "binary Protobuf messages only") {
		t.Errorf("JSON: %s", answer)
	}
	if *asked != 0 {
		t.Errorf("the rule was asked %d times about requests that cannot be read", *asked)
	}
	_, err := cardv1alpha1connect.NewCardServiceClient(srv.Client(), srv.URL, connect.WithProtoJSON()).
		Describe(context.Background(), connect.NewRequest(&cardv1alpha1.DescribeRequest{}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument || outcomeOf(err) != nil {
		t.Errorf("Describe in JSON: %v", err)
	}
	if len(c.card.Log()) != before {
		t.Error("the card was used")
	}
	for name, opts := range protocols() {
		client := cardv1alpha1connect.NewCardServiceClient(srv.Client(), srv.URL, opts...)
		if _, err := client.Describe(context.Background(), connect.NewRequest(&cardv1alpha1.DescribeRequest{})); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A PIN field of a wrong JSON type: the answer does not hold the value. The control shows that the body is one whose value a
// handler of the generated code, built with no options, puts in its answer.
func TestTheCardServiceDoesNotRepeatAPINOfAWrongType(t *testing.T) {
	const pin = "918273645"
	body := []byte(`{"currentPin":` + pin + `,"newPin":"eHh4eHh4"}`)

	path, h := cardv1alpha1connect.NewCardServiceHandler(cardv1alpha1connect.UnimplementedCardServiceHandler{})
	mux := http.NewServeMux()
	mux.Handle(path, h)
	control := httptest.NewTLSServer(mux)
	t.Cleanup(control.Close)
	if answer := post(t, control, "application/json", body); !strings.Contains(answer, pin) {
		t.Fatalf("the control does not quote the value, so the test proves nothing: %s", answer)
	}

	srv, c, asked := cardServer(t)
	before := len(c.card.Log())
	for _, contentType := range []string{"application/json", "application/json; charset=utf-8"} {
		answer := post(t, srv, contentType, body)
		if strings.Contains(answer, pin) {
			t.Errorf("%s: the answer holds the PIN: %s", contentType, answer)
		}
		if !strings.Contains(answer, `"code":"invalid_argument"`) {
			t.Errorf("%s: %s", contentType, answer)
		}
	}
	if *asked != 0 || len(c.card.Log()) != before {
		t.Errorf("the rule was asked %d times, or the card was used", *asked)
	}
}

// A request is read to 16 KiB at most. A host may set a lower limit and no higher one, and a compressed request is not inflated.
func TestTheCardServiceReadsARequestToALimit(t *testing.T) {
	big := &cardv1alpha1.ChangePinRequest{CurrentPin: bytes.Repeat([]byte{'1'}, 16<<10), NewPin: []byte(testPIN)}
	small := &cardv1alpha1.ChangePinRequest{CurrentPin: bytes.Repeat([]byte{'1'}, 200), NewPin: []byte(testPIN)}
	for name, v := range map[string]struct {
		host    []connect.HandlerOption
		request *cardv1alpha1.ChangePinRequest
	}{
		"the default":    {nil, big},
		"a lower limit":  {[]connect.HandlerOption{connect.WithReadMaxBytes(64)}, small},
		"a higher limit": {[]connect.HandlerOption{connect.WithReadMaxBytes(1 << 20)}, big},
		"no limit asked": {[]connect.HandlerOption{connect.WithReadMaxBytes(0)}, big},
	} {
		srv, _, asked := cardServer(t, v.host...)
		for protocol, opts := range protocols() {
			client := cardv1alpha1connect.NewCardServiceClient(srv.Client(), srv.URL, opts...)
			_, err := client.ChangePin(context.Background(), connect.NewRequest(v.request))
			if connect.CodeOf(err) != connect.CodeResourceExhausted {
				t.Errorf("%s, %s: %v", name, protocol, err)
			}
		}
		if *asked != 0 {
			t.Errorf("%s: the rule was asked", name)
		}
	}
	srv, _, asked := cardServer(t)
	_, err := cardv1alpha1connect.NewCardServiceClient(srv.Client(), srv.URL, connect.WithSendGzip()).
		ChangePin(context.Background(), connect.NewRequest(small))
	if connect.CodeOf(err) != connect.CodeUnimplemented || *asked != 0 {
		t.Errorf("a compressed request: %v, asked %d", err, *asked)
	}
}
