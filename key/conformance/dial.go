package conformance

import (
	"context"
	"net"
	"net/http"

	"atoom.id/common/call"
	"atoom.id/common/codec"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
)

// Dial returns a client of the key-store service of the driver that listens on a UNIX socket. It speaks HTTP/2 without TLS (h2c), which
// is what the thin mains and sluis's hosts serve beside HTTP/1.1; a socket that serves only HTTP/1.1 is reached with DialHTTP1. The
// client carries the call: the deadline of the context of a call goes out as Connect-Timeout-Ms, and the correlation id of the context
// (call.WithCorrelationID) as its header (docs/call-context.md).
func Dial(socket string) Client {
	return dial(socket, false)
}

// DialHTTP1 is Dial for a driver that serves HTTP/1.1 only.
func DialHTTP1(socket string) Client {
	return dial(socket, true)
}

// CheckNoEcho is the case of the kit for a request the driver cannot read: a malformed JSON request to Encrypt is refused, and the
// answer holds no value of it (codec.CheckNoEcho). It is apart from Run, because a Client sends no malformed request. http1 is as
// for DialHTTP1.
func CheckNoEcho(ctx context.Context, socket string, http1 bool) error {
	return codec.CheckNoEcho(ctx, httpClient(socket, http1), "http://key", keyv1alpha1connect.KeyStoreServiceEncryptProcedure)
}

func dial(socket string, http1 bool) Client {
	return keyv1alpha1connect.NewKeyStoreServiceClient(httpClient(socket, http1), "http://key", call.ClientOptions()...)
}

func httpClient(socket string, http1 bool) *http.Client {
	var protocols http.Protocols
	if http1 {
		protocols.SetHTTP1(true)
	} else {
		protocols.SetUnencryptedHTTP2(true)
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
		Protocols: &protocols,
	}
	return &http.Client{Transport: tr}
}
