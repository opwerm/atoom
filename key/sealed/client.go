package sealed

import (
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	"atoom.id/common/call"
	"atoom.id/common/refusal"
	"atoom.id/socket"
)

// maxResponseBytes is above the largest answer: 64 roots of 1000 versions are about 2.3 MB.
const maxResponseBytes = 4 << 20

// errAudience is a token without the audience of the settings. It is not sent.
var errAudience = errors.New("sealed: the token does not have the audience of the settings")

// dial makes the client of the service of the settings.
func dial(s *settings) (*http.Client, sealv1alpha1connect.SealServiceClient, error) {
	cfg := socket.DialConfig{
		Address: s.Service.Address, ServerName: s.Service.ServerName, CAFile: s.Service.CAFile,
		TokenFile: s.Service.TokenFile, CertFile: s.Service.CertFile, KeyFile: s.Service.KeyFile,
	}
	if audience := s.Service.Audience; audience != "" {
		cfg.CheckToken = func(token string) error { return hasAudience(token, audience) }
	}
	hc, err := socket.DialTLS(cfg)
	if err != nil {
		// The address and the CA file are checked already, and the error of DialTLS may hold a path.
		return nil, nil, errors.New("sealed: the settings file: service.certFile or service.keyFile cannot be read, or they do not match")
	}
	opts := append(call.ClientOptions(),
		connect.WithReadMaxBytes(maxResponseBytes),
		// A compressed answer would leave the keys in pooled buffers of the decompressor too.
		connect.WithAcceptCompression("gzip", nil, nil),
	)
	return hc, sealv1alpha1connect.NewSealServiceClient(hc, "https://seal", opts...), nil
}

// hasAudience reads the claim aud of a JWT, a string or a list, without a check of the signature: the service checks the token. This
// keeps a token of something else from being sent at all.
func hasAudience(token, audience string) error {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return errAudience
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return errAudience
	}
	defer clear(payload)
	var claims struct {
		Audience any `json:"aud"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return errAudience
	}
	switch a := claims.Audience.(type) {
	case string:
		if a == audience {
			return nil
		}
	case []any:
		if slices.Contains(a, any(audience)) {
			return nil
		}
	}
	return errAudience
}

// word is the shape of a refusal reason. A reason is a word of a closed list, and what the other side sends in its place is not repeated.
var word = regexp.MustCompile(`^[a-z_]{1,32}$`)

// outcome names what went wrong with a call, for the log and the state, with no message of the other side, and says whether a later try
// can succeed (record 0092, section 4).
func outcome(err error) (code connect.Code, reason string, later bool) {
	code = connect.CodeOf(err)
	var op *net.OpError
	var certificate *tls.CertificateVerificationError
	var alert tls.AlertError
	var header tls.RecordHeaderError
	switch {
	case errors.Is(err, errAudience):
		return code, "token_audience", true
	case errors.Is(err, socket.ErrTokenFile):
		return code, "token_file", true
	case connect.IsWireError(err):
		if r, ok := refusal.Reason(err); ok && word.MatchString(r) {
			reason = r
		} else if code == connect.CodeDeadlineExceeded {
			reason = "timeout" // the service knows the time of the call too, and its answer can be here first
		}
	case errors.As(err, &certificate), errors.As(err, &alert), errors.As(err, &header):
		reason = "tls"
	case code == connect.CodeDeadlineExceeded:
		reason = "timeout"
	case errors.As(err, &op):
		reason = "unreachable"
		if op.Op == "remote error" || op.Op == "local error" { // crypto/tls
			reason = "tls"
		}
	}
	switch code {
	case connect.CodeUnavailable, connect.CodeResourceExhausted, connect.CodeAborted, connect.CodeInternal, connect.CodeUnknown,
		connect.CodeUnauthenticated,
		// The call ended before an answer. The caller's own context is looked at before this.
		connect.CodeDeadlineExceeded, connect.CodeCanceled:
		return code, reason, true
	}
	return code, reason, false
}

// failure is the error of a call for a person: the code and the reason, never a message of the other side or of the transport.
func failure(code connect.Code, reason string) string {
	if reason == "" {
		return code.String()
	}
	return fmt.Sprintf("%s, %s", code, reason)
}
