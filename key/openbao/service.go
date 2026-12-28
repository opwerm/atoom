package openbao

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"atoom.id/common/refusal"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/purpose"
)

// The reasons of the refusals of the port (a closed list; docs/key-port.md of the key port).
const (
	reasonPurpose   = "purpose"
	reasonAlgorithm = "algorithm"
	reasonDigest    = "digest"
	reasonAbsent    = "absent"
	reasonStore     = "store"
	// The reasons of the root layer.
	reasonContext   = "context"
	reasonPlaintext = "plaintext"
	reasonBlob      = "blob"
	reasonSpec      = "spec"
	// OpenBao refused the driver's own token or login (403), on any call.
	reasonDenied = "denied"
)

// refuse logs a refusal, with the method and the reason and no value, and returns it.
func (s *Service) refuse(ctx context.Context, method string, code connect.Code, reason, field string) *connect.Error {
	s.log().Warn("refused", "method", method, "code", code.String(), "reason", reason, "field", field, "caller", s.callerOf(ctx))
	return refusal.New(code, reason, field)
}

// Capabilities says what the store can do: the three signing algorithms and the root, the purposes the host declared, and no attestation.
// ECDH-P384 is not listed: Transit has no key agreement.
func (s *Service) Capabilities(context.Context, *connect.Request[keyv1alpha1.CapabilitiesRequest]) (*connect.Response[keyv1alpha1.CapabilitiesResponse], error) {
	return connect.NewResponse(&keyv1alpha1.CapabilitiesResponse{
		Store: "openbao", Attests: false, Algorithms: []string{ES384, ES256, RS256, ROOT}, Purposes: s.purposes.Infos(),
	}), nil
}

// Ensure finds the key of a purpose and returns its public key. It never makes one: a key is the deployment's. A ROOT key has no public
// key.
func (s *Service) Ensure(ctx context.Context, req *connect.Request[keyv1alpha1.EnsureRequest]) (*connect.Response[keyv1alpha1.EnsureResponse], error) {
	name, algorithm := req.Msg.GetPurpose(), req.Msg.GetAlgorithm()
	decl, ok := s.purposes.Lookup(name)
	if !ok {
		return nil, s.refuse(ctx, "Ensure", connect.CodeInvalidArgument, reasonPurpose, "purpose")
	}
	if _, ok := shapes[algorithm]; !ok && algorithm != purpose.ECDHP384 {
		return nil, s.refuse(ctx, "Ensure", connect.CodeInvalidArgument, reasonAlgorithm, "algorithm")
	}
	if algorithm != decl.Algorithm {
		return nil, s.refuse(ctx, "Ensure", connect.CodeFailedPrecondition, reasonAlgorithm, "algorithm")
	}
	k, err := s.load(ctx, name)
	if err != nil {
		return nil, s.failed(ctx, "Ensure", err)
	}
	res := &keyv1alpha1.EnsureResponse{SpkiDer: bytes.Clone(k.spki)}
	if !k.createdAt.IsZero() {
		res.CreatedAt = timestamppb.New(k.createdAt)
	}
	return connect.NewResponse(res), nil
}

// Sign signs a digest with the key of a purpose, in place: Transit sign with prehashed, of the version that PublicKey answers. An ES256 or
// ES384 signature is ASN.1 DER (marshaling_algorithm asn1) and an RS256 signature the PKCS#1 v1.5 octets. The signature is checked against
// the public key before it is answered, so that a key that was made again under the same name never signs under the old key_id.
func (s *Service) Sign(ctx context.Context, req *connect.Request[keyv1alpha1.SignRequest]) (*connect.Response[keyv1alpha1.SignResponse], error) {
	name := req.Msg.GetPurpose()
	decl, ok := s.purposes.Lookup(name)
	if !ok {
		return nil, s.refuse(ctx, "Sign", connect.CodeInvalidArgument, reasonPurpose, "purpose")
	}
	want := decl.Algorithm
	if a := req.Msg.GetAlgorithm(); (a != ES384 && a != ES256 && a != RS256) || (want != ROOT && a != want) {
		return nil, s.refuse(ctx, "Sign", connect.CodeInvalidArgument, reasonAlgorithm, "algorithm")
	}
	if want == ROOT {
		return nil, s.refuse(ctx, "Sign", connect.CodeFailedPrecondition, reasonAlgorithm, "purpose")
	}
	if !decl.Allows(purpose.Sign) {
		return nil, s.refuse(ctx, "Sign", connect.CodeInvalidArgument, reasonPurpose, "purpose")
	}
	// Transit signs a prehashed input of any length, so the length is checked here.
	digest := req.Msg.GetDigest()
	if len(digest) != purpose.DigestLen(want) {
		return nil, s.refuse(ctx, "Sign", connect.CodeInvalidArgument, reasonDigest, "digest")
	}
	k, err := s.load(ctx, name)
	if err != nil {
		return nil, s.failed(ctx, "Sign", err)
	}
	in := map[string]any{"input": digest, "prehashed": true, "hash_algorithm": shapes[want].hash, "key_version": k.version}
	if want == RS256 {
		in["signature_algorithm"] = "pkcs1v15"
	} else {
		in["marshaling_algorithm"] = "asn1"
	}
	var out struct {
		Signature string `json:"signature"`
	}
	if _, err := s.transit(ctx, "sign/"+k.name, in, &out); err != nil {
		return nil, s.failed(ctx, "Sign", err)
	}
	text, ok := strings.CutPrefix(out.Signature, "vault:v"+strconv.Itoa(k.version)+":")
	if !ok {
		return nil, s.failed(ctx, "Sign", errAnswer)
	}
	sig, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return nil, s.failed(ctx, "Sign", errAnswer)
	}
	if !verifies(k.public, digest, sig) {
		return nil, s.failed(ctx, "Sign", errState)
	}
	return connect.NewResponse(&keyv1alpha1.SignResponse{SignatureDer: sig, KeyId: k.keyID}), nil
}

// PublicKey returns the public key of a purpose: that of the version that signs, read once.
func (s *Service) PublicKey(ctx context.Context, req *connect.Request[keyv1alpha1.PublicKeyRequest]) (*connect.Response[keyv1alpha1.PublicKeyResponse], error) {
	name := req.Msg.GetPurpose()
	decl, ok := s.purposes.Lookup(name)
	if !ok {
		return nil, s.refuse(ctx, "PublicKey", connect.CodeInvalidArgument, reasonPurpose, "purpose")
	}
	if decl.Algorithm == ROOT {
		return nil, s.refuse(ctx, "PublicKey", connect.CodeFailedPrecondition, reasonAlgorithm, "purpose")
	}
	k, err := s.load(ctx, name)
	if err != nil {
		return nil, s.failed(ctx, "PublicKey", err)
	}
	return connect.NewResponse(&keyv1alpha1.PublicKeyResponse{SpkiDer: bytes.Clone(k.spki), KeyId: k.keyID}), nil
}

// Ecdh is refused for every purpose: Transit has no key agreement, and no purpose of the driver is declared for it.
func (s *Service) Ecdh(ctx context.Context, req *connect.Request[keyv1alpha1.EcdhRequest]) (*connect.Response[keyv1alpha1.EcdhResponse], error) {
	if _, ok := s.purposes.Lookup(req.Msg.GetPurpose()); !ok {
		return nil, s.refuse(ctx, "Ecdh", connect.CodeInvalidArgument, reasonPurpose, "purpose")
	}
	return nil, s.refuse(ctx, "Ecdh", connect.CodeFailedPrecondition, reasonAlgorithm, "purpose")
}

// transit posts one operation of the engine and reads its data into out. It returns the request id of the answer, or "".
func (s *Service) transit(ctx context.Context, path string, in any, out any) (string, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return "", errAnswer
	}
	defer clear(body) // it may hold key material
	res, err := s.bao.call(ctx, http.MethodPost, s.mount+"/"+path, body)
	var status *statusError
	switch {
	case errors.As(err, &status) && status.status == http.StatusBadRequest && status.says("key not found"):
		return "", errAbsent // the key was deleted after it was read
	case err != nil:
		return "", err
	}
	defer clear(res.Data)
	if err := json.Unmarshal(res.Data, out); err != nil {
		return "", errAnswer
	}
	return requestID(res.RequestID), nil
}

// requestID is the identifier that OpenBao gave the request, when it is one that a caller may carry: a short word.
func requestID(id string) string {
	if len(id) > 128 || strings.ContainsFunc(id, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return ""
	}
	return id
}

// describe is the text of an error for the start of a program and for the journal: the driver's own words, never OpenBao's, which can
// name a path.
func describe(err error) string {
	var status *statusError
	switch {
	case errors.As(err, &status) && status.status == http.StatusForbidden:
		return "OpenBao denied the request (403): the token or its policy"
	case errors.As(err, &status) && status.status == http.StatusServiceUnavailable:
		return "OpenBao is sealed or has no active node (503)"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "the deadline passed"
	}
	return strings.TrimPrefix(err.Error(), "openbao: ")
}

// failed maps an error to its refusal. What OpenBao said goes nowhere: a refusal names a reason and never a value, and the journal has the
// status.
func (s *Service) failed(ctx context.Context, method string, err error) *connect.Error {
	var status *statusError
	switch {
	case errors.Is(err, errAbsent):
		return s.refuse(ctx, method, connect.CodeNotFound, reasonAbsent, "purpose")
	case errors.Is(err, errAlgorithm):
		return s.refuse(ctx, method, connect.CodeFailedPrecondition, reasonAlgorithm, "purpose")
	case errors.Is(err, context.Canceled):
		return refusal.New(connect.CodeCanceled, "canceled", "")
	case errors.Is(err, context.DeadlineExceeded):
		return refusal.New(connect.CodeDeadlineExceeded, reasonStore, "")
	case errors.Is(err, errLogin), errors.As(err, &status) && status.status == http.StatusForbidden:
		// The token or the policy does not allow it: not a fault of the store and not the caller's request.
		s.log().Error("OpenBao denied the call", "method", method, "caller", s.callerOf(ctx))
		return refusal.New(connect.CodePermissionDenied, reasonDenied, "")
	}
	code := connect.CodeInternal
	switch {
	case errors.Is(err, errTransport), errors.Is(err, errSecret):
		code = connect.CodeUnavailable
	case errors.Is(err, errMount), errors.Is(err, errExportable), errors.Is(err, errState), errors.Is(err, errIgnored):
		code = connect.CodeFailedPrecondition
	case status != nil:
		code = codeOfStatus(status)
	}
	number := 0
	if status != nil {
		number = status.status
	}
	s.log().Error("OpenBao failed", "method", method, "code", code.String(), "status", number, "error", describe(err))
	return refusal.New(code, reasonStore, "")
}

// codeOfStatus maps the status of an answer to the Connect code of the refusal. The ones that a retry may cure are unavailable: a sealed
// server, a standby that does not forward, a rate limit and a fault of the server.
func codeOfStatus(e *statusError) connect.Code {
	switch {
	case e.status >= 500, e.status == http.StatusTooManyRequests, e.status == http.StatusPreconditionFailed,
		e.status == http.StatusTemporaryRedirect:
		return connect.CodeUnavailable
	case e.status == http.StatusNotFound, e.says("disallowed by policy"), e.says("minimum encryption version"):
		return connect.CodeFailedPrecondition
	}
	return connect.CodeInternal
}

// callerOf names the caller for the journal, or "" when the host names none.
func (s *Service) callerOf(ctx context.Context) string {
	if s.caller == nil {
		return ""
	}
	return s.caller(ctx)
}
