package service

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"slices"
	"strconv"
	"time"

	"connectrpc.com/connect"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	"atoom.id/common/refusal"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/purpose"
)

// The limits of the root layer.
const (
	// maxPlaintext is the most that Encrypt takes, in octets: the limit of the port.
	maxPlaintext = 4096
	// maxBlob is the longest blob that is sent to the service, above the envelope of maxPlaintext.
	maxBlob = 8 << 10
	// envelopeOverhead is what an envelope of the seal block is longer than what is in it (record 0083).
	envelopeOverhead = 34
)

// The specs of a data key and of a data key pair, as the port names them.
const (
	specAES256 = "AES-256"
	specP256   = "P-256"
	specP384   = "P-384"
)

// The reasons of the refusals of the port (a closed list; docs/key-port.md of the key port).
const (
	reasonPurpose   = "purpose"
	reasonAlgorithm = "algorithm"
	reasonContext   = "context"
	reasonPlaintext = "plaintext"
	reasonBlob      = "blob"
	reasonSpec      = "spec"
	reasonAbsent    = "absent"
	reasonStore     = "store"
	reasonDenied    = "denied"
	reasonLocked    = "locked"
	reasonBusy      = "busy"
	reasonSlow      = "slow"
)

// addressForm is the first part of the address of every blob. The address is a stored form: it never changes (record 0079).
const addressForm = "atoom.key.root.v1"

// address is the address of a context of the port: the form, then the five fields in the port's order, the generation in decimal. Each
// is a part of its own, and the service binds the parts with their lengths, so no two contexts have the same address.
func address(c *keyv1alpha1.EncryptionContext) []string {
	return []string{addressForm, c.GetDomain(), c.GetInstallation(), c.GetScope(), c.GetPurpose(), strconv.FormatUint(c.GetGeneration(), 10)}
}

// keyID is the key_id of a root: where its data key is in the service. The blob names its own generation of it.
func keyID(t Target) string { return t.Purpose + "/" + t.Scope }

// refuse logs a refusal, with the method and the reason and no value, and returns it.
func (s *Service) refuse(ctx context.Context, method string, code connect.Code, reason, field string) *connect.Error {
	s.log().Warn("refused", s.withCaller(ctx, "method", method, "code", code.String(), "reason", reason, "field", field)...)
	return refusal.New(code, reason, field)
}

// withCaller adds the caller to the attributes of a journal line, when the host names one.
func (s *Service) withCaller(ctx context.Context, attrs ...any) []any {
	if s.caller != nil {
		if name := s.caller(ctx); name != "" {
			attrs = append(attrs, "caller", name)
		}
	}
	return attrs
}

// failed maps the error of a call to the service to its refusal. The journal has the cause and the service's code and reason word.
func (s *Service) failed(ctx context.Context, method string, err error) *connect.Error {
	var ce *callError
	if !errors.As(err, &ce) {
		s.log().Error("the call failed", s.withCaller(ctx, "method", method)...)
		return refusal.New(connect.CodeInternal, reasonStore, "")
	}
	code, reason, field := connect.CodeInternal, reasonStore, ""
	switch ce.kind {
	case kindCaller:
		if ce.code == connect.CodeCanceled {
			return refusal.New(connect.CodeCanceled, "canceled", "")
		}
		return refusal.New(connect.CodeDeadlineExceeded, reasonSlow, "")
	case kindOpen:
		return s.refuse(ctx, method, connect.CodeInvalidArgument, reasonBlob, "blob")
	case kindLocked:
		code, reason = connect.CodeFailedPrecondition, reasonLocked
	case kindAway:
		code = connect.CodeUnavailable
		// No answer in the time of a try: nothing says that anything behind the service is at fault.
		if ce.cause == "timeout" {
			reason = reasonSlow
		}
	case kindBusy:
		code, reason = connect.CodeResourceExhausted, reasonBusy
	case kindDenied:
		code, reason = connect.CodePermissionDenied, reasonDenied
	case kindSetting:
		code = connect.CodeFailedPrecondition
		if ce.cause == "token_file" {
			code = connect.CodeUnavailable
		}
	}
	attrs := []any{"method", method, "code", code.String(), "reason", reason, "cause", ce.cause, "serviceCode", ce.code.String()}
	if ce.reason != "" {
		attrs = append(attrs, "serviceReason", ce.reason)
	}
	s.log().Error("the key service failed", s.withCaller(ctx, attrs...)...)
	refused := refusal.New(code, reason, field)
	if ce.kind == kindBusy && ce.after > 0 {
		// When the caller may try again, in whole seconds.
		refused.Meta().Set("Retry-After", strconv.FormatInt(int64((ce.after+time.Second-1)/time.Second), 10))
	}
	return refused
}

// seal is one Seal at the service.
func (s *Service) seal(ctx context.Context, t Target, addr []string, plaintext []byte) ([]byte, error) {
	sl := &slot{s: s}
	defer sl.free()
	req := &sealv1alpha1.SealRequest{Purpose: t.Purpose, Scope: t.Scope, Address: addr, Plaintext: plaintext}
	envelope, err := ask(ctx, s, sl, -1, func(ctx context.Context, c sealv1alpha1connect.SealServiceClient) ([]byte, error) {
		res, err := c.Seal(ctx, connect.NewRequest(req))
		if err != nil {
			return nil, err
		}
		return res.Msg.GetEnvelope(), nil
	})
	if err != nil {
		return nil, err
	}
	// Anything else is not an envelope of what was sent, and a new key under it might never be opened.
	if len(envelope) != len(plaintext)+envelopeOverhead {
		return nil, errAnswer
	}
	return envelope, nil
}

// unseal opens one envelope of the service and holds the answer to the limits of key material.
func (s *Service) unseal(ctx context.Context, t Target, addr []string, envelope []byte) ([]byte, error) {
	plaintext, err := s.open(ctx, &sealv1alpha1.OpenItem{Purpose: t.Purpose, Scope: t.Scope, Address: addr, Envelope: envelope})
	if err != nil {
		return nil, err
	}
	if len(plaintext) == 0 || len(plaintext) > maxPlaintext {
		clear(plaintext)
		return nil, errAnswer
	}
	return plaintext, nil
}

// Encrypt seals key material under the root of a purpose: Seal, with the context as the address.
func (s *Service) Encrypt(ctx context.Context, req *connect.Request[keyv1alpha1.EncryptRequest]) (*connect.Response[keyv1alpha1.EncryptResponse], error) {
	t, addr, err := s.rootCall(ctx, "Encrypt", req.Msg.GetPurpose(), req.Msg.GetContext(), purpose.Encrypt)
	if err != nil {
		return nil, err
	}
	if n := len(req.Msg.GetPlaintext()); n < 1 || n > maxPlaintext {
		return nil, s.refuse(ctx, "Encrypt", connect.CodeInvalidArgument, reasonPlaintext, "plaintext")
	}
	blob, err := s.seal(ctx, t, addr, req.Msg.GetPlaintext())
	if err != nil {
		return nil, s.failed(ctx, "Encrypt", err)
	}
	return connect.NewResponse(&keyv1alpha1.EncryptResponse{Blob: blob, KeyId: keyID(t)}), nil
}

// Decrypt opens a blob under the root of a purpose and the context it was made with: Open, gathered with the opens that wait.
func (s *Service) Decrypt(ctx context.Context, req *connect.Request[keyv1alpha1.DecryptRequest]) (*connect.Response[keyv1alpha1.DecryptResponse], error) {
	t, addr, err := s.rootCall(ctx, "Decrypt", req.Msg.GetPurpose(), req.Msg.GetContext(), purpose.Decrypt)
	if err != nil {
		return nil, err
	}
	blob := req.Msg.GetBlob()
	if len(blob) == 0 || len(blob) > maxBlob {
		return nil, s.refuse(ctx, "Decrypt", connect.CodeInvalidArgument, reasonBlob, "blob")
	}
	plaintext, err := s.unseal(ctx, t, addr, blob)
	if err != nil {
		return nil, s.failed(ctx, "Decrypt", err)
	}
	return connect.NewResponse(&keyv1alpha1.DecryptResponse{Plaintext: plaintext, KeyId: keyID(t)}), nil
}

// GenerateDataKey makes an AES-256 data key in this process and answers it with its blob under the root (record 0048: a driver without
// a call of its own generates and encrypts). It takes data_key, or encrypt, which covers it.
func (s *Service) GenerateDataKey(ctx context.Context, req *connect.Request[keyv1alpha1.GenerateDataKeyRequest]) (*connect.Response[keyv1alpha1.GenerateDataKeyResponse], error) {
	const method = "GenerateDataKey"
	t, addr, err := s.rootCall(ctx, method, req.Msg.GetPurpose(), req.Msg.GetContext(), purpose.Encrypt, purpose.DataKey)
	if err != nil {
		return nil, err
	}
	if req.Msg.GetSpec() != specAES256 {
		return nil, s.refuse(ctx, method, connect.CodeInvalidArgument, reasonSpec, "spec")
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, s.failed(ctx, method, err)
	}
	blob, err := s.seal(ctx, t, addr, key)
	if err != nil {
		clear(key)
		return nil, s.failed(ctx, method, err)
	}
	return connect.NewResponse(&keyv1alpha1.GenerateDataKeyResponse{Plaintext: key, Blob: blob, KeyId: keyID(t)}), nil
}

// GenerateDataKeyPairWithoutPlaintext makes an ECDSA key pair in this process and answers its public key and its private key, as PKCS#8
// DER, in a blob under the root. The private key is never answered in the clear, and its DER is cleared once it is sealed.
func (s *Service) GenerateDataKeyPairWithoutPlaintext(ctx context.Context, req *connect.Request[keyv1alpha1.GenerateDataKeyPairWithoutPlaintextRequest]) (*connect.Response[keyv1alpha1.GenerateDataKeyPairWithoutPlaintextResponse], error) {
	const method = "GenerateDataKeyPairWithoutPlaintext"
	t, addr, err := s.rootCall(ctx, method, req.Msg.GetPurpose(), req.Msg.GetContext(), purpose.Encrypt)
	if err != nil {
		return nil, err
	}
	var curve elliptic.Curve
	switch req.Msg.GetSpec() {
	case specP256:
		curve = elliptic.P256()
	case specP384:
		curve = elliptic.P384()
	default:
		return nil, s.refuse(ctx, method, connect.CodeInvalidArgument, reasonSpec, "spec")
	}
	priv, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		return nil, s.failed(ctx, method, err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		return nil, s.failed(ctx, method, err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, s.failed(ctx, method, err)
	}
	defer clear(der)
	blob, err := s.seal(ctx, t, addr, der)
	if err != nil {
		return nil, s.failed(ctx, method, err)
	}
	return connect.NewResponse(&keyv1alpha1.GenerateDataKeyPairWithoutPlaintextResponse{SpkiDer: spki, PrivateBlob: blob, KeyId: keyID(t)}), nil
}

// rootCall is the start of every call of the root layer, in the order of the other drivers: the purpose, that the host allowed one of
// the operations for it, and the encryption context. Nothing is asked of the service before all three hold.
func (s *Service) rootCall(ctx context.Context, method, name string, c *keyv1alpha1.EncryptionContext, ops ...purpose.Operation) (Target, []string, error) {
	decl, ok := s.purposes.Lookup(name)
	if !ok || !slices.ContainsFunc(ops, decl.Allows) {
		return Target{}, nil, s.refuse(ctx, method, connect.CodeInvalidArgument, reasonPurpose, "purpose")
	}
	if field := purpose.ValidateContext(c); field != "" {
		return Target{}, nil, s.refuse(ctx, method, connect.CodeInvalidArgument, reasonContext, field)
	}
	return s.targets[name], address(c), nil
}

// Capabilities says what the store can do: the root layer alone, the purposes the host declared, and no attestation.
func (s *Service) Capabilities(context.Context, *connect.Request[keyv1alpha1.CapabilitiesRequest]) (*connect.Response[keyv1alpha1.CapabilitiesResponse], error) {
	return connect.NewResponse(&keyv1alpha1.CapabilitiesResponse{
		Store: "key-service", Attests: false, Algorithms: []string{purpose.ROOT}, Purposes: s.purposes.Infos(),
	}), nil
}

// Ensure finds the root of a purpose: the service declares its seal purpose. A root has no public key, and the driver makes none.
func (s *Service) Ensure(ctx context.Context, req *connect.Request[keyv1alpha1.EnsureRequest]) (*connect.Response[keyv1alpha1.EnsureResponse], error) {
	decl, ok := s.purposes.Lookup(req.Msg.GetPurpose())
	if !ok {
		return nil, s.refuse(ctx, "Ensure", connect.CodeInvalidArgument, reasonPurpose, "purpose")
	}
	switch req.Msg.GetAlgorithm() {
	case decl.Algorithm:
	case purpose.ES256, purpose.ES384, purpose.RS256, purpose.ECDHP384:
		return nil, s.refuse(ctx, "Ensure", connect.CodeFailedPrecondition, reasonAlgorithm, "algorithm")
	default:
		return nil, s.refuse(ctx, "Ensure", connect.CodeInvalidArgument, reasonAlgorithm, "algorithm")
	}
	served, err := s.sealPurposes(ctx)
	if err != nil {
		return nil, s.failed(ctx, "Ensure", err)
	}
	if !served[s.targets[decl.Name].Purpose] {
		return nil, s.refuse(ctx, "Ensure", connect.CodeNotFound, reasonAbsent, "purpose")
	}
	return connect.NewResponse(&keyv1alpha1.EnsureResponse{}), nil
}

// noKey is the answer of the calls that take a key other than a root: a purpose that the host declared is a root.
func (s *Service) noKey(ctx context.Context, method, name string) *connect.Error {
	if _, ok := s.purposes.Lookup(name); !ok {
		return s.refuse(ctx, method, connect.CodeInvalidArgument, reasonPurpose, "purpose")
	}
	return s.refuse(ctx, method, connect.CodeFailedPrecondition, reasonAlgorithm, "purpose")
}

// Sign is refused: the driver has no signing key.
func (s *Service) Sign(ctx context.Context, req *connect.Request[keyv1alpha1.SignRequest]) (*connect.Response[keyv1alpha1.SignResponse], error) {
	if a := req.Msg.GetAlgorithm(); a != purpose.ES384 && a != purpose.ES256 && a != purpose.RS256 {
		if _, ok := s.purposes.Lookup(req.Msg.GetPurpose()); ok {
			return nil, s.refuse(ctx, "Sign", connect.CodeInvalidArgument, reasonAlgorithm, "algorithm")
		}
	}
	return nil, s.noKey(ctx, "Sign", req.Msg.GetPurpose())
}

// Ecdh is refused: the driver has no wrapping key.
func (s *Service) Ecdh(ctx context.Context, req *connect.Request[keyv1alpha1.EcdhRequest]) (*connect.Response[keyv1alpha1.EcdhResponse], error) {
	return nil, s.noKey(ctx, "Ecdh", req.Msg.GetPurpose())
}

// PublicKey is refused: a root has none.
func (s *Service) PublicKey(ctx context.Context, req *connect.Request[keyv1alpha1.PublicKeyRequest]) (*connect.Response[keyv1alpha1.PublicKeyResponse], error) {
	return nil, s.noKey(ctx, "PublicKey", req.Msg.GetPurpose())
}
