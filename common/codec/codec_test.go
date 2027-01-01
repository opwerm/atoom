package codec_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"atoom.id/common/codec"
	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
)

const procedure = "/atoom.test.v1.Echo/Bytes"

// server answers a BytesValue with a Refusal, whose two fields show how names are written.
func server[Req any](t *testing.T, opts ...connect.HandlerOption) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(procedure, connect.NewUnaryHandler(procedure, func(context.Context, *connect.Request[Req]) (*connect.Response[commonv1alpha1.Refusal], error) {
		return connect.NewResponse(&commonv1alpha1.Refusal{Reason: "a <b> & c", FieldPath: "x.y"}), nil
	}, opts...))
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func post(t *testing.T, s *httptest.Server, contentType string, body []byte) (int, []byte) {
	t.Helper()
	res, err := s.Client().Post(s.URL+procedure, contentType, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	answer, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, answer
}

var jsonTypes = []string{"application/json", "application/json; charset=utf-8"}

// The wire of a valid call is the one of connect-go, byte for byte.
func TestAValidCallIsAsWithoutTheCodec(t *testing.T) {
	plain := server[wrapperspb.BytesValue](t)
	ours := server[wrapperspb.BytesValue](t, codec.HandlerOptions()...)
	for _, contentType := range jsonTypes {
		wantStatus, want := post(t, plain, contentType, []byte(`"aGVsbG8="`))
		status, got := post(t, ours, contentType, []byte(`"aGVsbG8="`))
		if status != http.StatusOK || status != wantStatus || !bytes.Equal(got, want) {
			t.Errorf("%s: %d %s, want %d %s", contentType, status, got, wantStatus, want)
		}
	}
}

// A client that speaks JSON writes the same bytes too, on a POST and on a GET (the stable form).
func TestAJSONClientSendsWhatProtoJSONSends(t *testing.T) {
	var sent []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, r.URL.RawQuery+string(body))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(s.Close)
	message := &commonv1alpha1.Refusal{Reason: "a <b> & c", FieldPath: "x.y"}
	for _, get := range [][]connect.ClientOption{nil, {connect.WithHTTPGet(), connect.WithIdempotency(connect.IdempotencyNoSideEffects)}} {
		sent = nil
		for _, how := range []connect.ClientOption{connect.WithProtoJSON(), codec.JSONClient()} {
			c := connect.NewClient[commonv1alpha1.Refusal, commonv1alpha1.Refusal](s.Client(), s.URL+procedure, append([]connect.ClientOption{how}, get...)...)
			if _, err := c.CallUnary(context.Background(), connect.NewRequest(message)); err != nil {
				t.Fatal(err)
			}
		}
		if len(sent) != 2 || sent[0] != sent[1] || sent[0] == "" {
			t.Errorf("connect-go sent and the codec sent: %q", sent)
		}
	}
}

// What protojson cannot read, it quotes; the codec keeps only the position.
func TestAMalformedMessageIsNotEchoed(t *testing.T) {
	const secret = "made-up-secret!"
	for name, c := range map[string]struct {
		s    *httptest.Server
		body string
	}{
		"bytes that are not base64": {server[wrapperspb.BytesValue](t, codec.HandlerOptions()...), `"` + secret + `"`},
		"a string for a number":     {server[wrapperspb.Int32Value](t, codec.HandlerOptions()...), `"` + secret + `"`},
		"a number too large":        {server[wrapperspb.Int32Value](t, codec.HandlerOptions()...), `918273645918273645`},
		"a bad enum":                {server[structpb.Value](t, codec.HandlerOptions()...), secret},
		"a member given twice":      {server[structpb.Struct](t, codec.HandlerOptions()...), `{"` + secret + `":1,"` + secret + `":2}`},
		"no JSON":                   {server[commonv1alpha1.Refusal](t, codec.HandlerOptions()...), `{"reason":` + secret + `}`},
		"a cut message":             {server[commonv1alpha1.Refusal](t, codec.HandlerOptions()...), `{"reason":"` + secret},
		"a wrong type":              {server[commonv1alpha1.Refusal](t, codec.HandlerOptions()...), `{"reason":918273645}`},
	} {
		for _, contentType := range jsonTypes {
			status, answer := post(t, c.s, contentType, []byte(c.body))
			if status != http.StatusBadRequest || !strings.Contains(string(answer), "invalid JSON") {
				t.Errorf("%s (%s): %d %s", name, contentType, status, answer)
			}
			if strings.Contains(string(answer), "made") || strings.Contains(string(answer), "918273645") {
				t.Errorf("%s (%s): the answer holds a value of the request: %s", name, contentType, answer)
			}
		}
	}
	_, answer := post(t, server[commonv1alpha1.Refusal](t, codec.HandlerOptions()...), "application/json", []byte("{\n\"reason\":1}"))
	if !strings.Contains(string(answer), "invalid JSON at line 2, column 10") {
		t.Errorf("the position: %s", answer)
	}
}

// An unknown member is refused (record 0104), and left out where the refusal is off, as before.
func TestAnUnknownMemberIsRefused(t *testing.T) {
	for _, contentType := range jsonTypes {
		status, answer := post(t, server[commonv1alpha1.Refusal](t, codec.HandlerOptions()...), contentType, []byte(`{"unknown":1}`))
		if status != http.StatusBadRequest || !strings.Contains(string(answer), "unknown_name") {
			t.Errorf("%s: %d %s", contentType, status, answer)
		}
		status, answer = post(t, server[commonv1alpha1.Refusal](t, codec.CoreHandlerOptions()...), contentType, []byte(`{"unknown":1}`))
		if status != http.StatusOK {
			t.Errorf("%s, off: %d %s", contentType, status, answer)
		}
	}
}

// The binary codec of connect-go stays: its errors name no value.
func TestAMalformedBinaryMessageIsNotEchoed(t *testing.T) {
	s := server[commonv1alpha1.Refusal](t, codec.HandlerOptions()...)
	whole, err := proto.Marshal(&commonv1alpha1.Refusal{Reason: "made-up-secret!"})
	if err != nil {
		t.Fatal(err)
	}
	// Cut short, and a string that is not UTF-8.
	for _, body := range [][]byte{whole[:len(whole)-3], append([]byte{0x0a, 0x08}, "made-up\xff"...)} {
		status, answer := post(t, s, "application/proto", body)
		if status != http.StatusBadRequest || strings.Contains(string(answer), "made") {
			t.Errorf("%d %s", status, answer)
		}
	}
}

func TestCheckNoEchoFailsAServerThatEchoes(t *testing.T) {
	plain := server[commonv1alpha1.Refusal](t)
	err := codec.CheckNoEcho(context.Background(), plain.Client(), plain.URL, procedure)
	if err == nil || !strings.Contains(err.Error(), "holds a value") || strings.Contains(err.Error(), "made-up") {
		t.Errorf("a server without the codec: %v", err)
	}
	ours := server[commonv1alpha1.Refusal](t, codec.HandlerOptions()...)
	if err := codec.CheckNoEcho(context.Background(), ours.Client(), ours.URL, procedure); err != nil {
		t.Error(err)
	}
}
