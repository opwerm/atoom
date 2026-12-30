package openbao

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"net/http"
	"regexp"
	"strconv"

	"connectrpc.com/connect"

	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/purpose"
)

// The limits of the root layer.
const (
	// maxPlaintext is the most that Encrypt takes, in octets: the limit of the port.
	maxPlaintext = 4096
	// maxBlob is the longest blob that is sent to OpenBao: that of maxPlaintext is under 6 KiB.
	maxBlob = 8 << 10
)

// The specs of a data key and of a data key pair, as the port names them.
const (
	specAES256 = "AES-256"
	specP256   = "P-256"
	specP384   = "P-384"
)

// blobPattern is the form of a Transit ciphertext: the version of the key and standard base64.
var blobPattern = regexp.MustCompile(`^vault:v[1-9][0-9]{0,9}:[A-Za-z0-9+/]+={0,2}$`)

// associatedData is the associated data of a context of the port: one byte string for one context. The five keys come in a fixed order,
// domain, installation, scope, purpose and generation (in decimal), each key and each value preceded by its length in four octets,
// big-endian, so that no two contexts have the same encoding: the form of the root layer of key/software. It is a part of every stored
// blob (record 0079): it never changes.
func associatedData(c *keyv1alpha1.EncryptionContext) []byte {
	var b []byte
	for _, f := range [...]struct{ k, v string }{
		{"domain", c.GetDomain()}, {"installation", c.GetInstallation()}, {"scope", c.GetScope()}, {"purpose", c.GetPurpose()},
		{"generation", strconv.FormatUint(c.GetGeneration(), 10)},
	} {
		b = binary.BigEndian.AppendUint32(b, uint32(len(f.k))) //nolint:gosec // a key of this list
		b = append(b, f.k...)
		b = binary.BigEndian.AppendUint32(b, uint32(len(f.v))) //nolint:gosec // a value of at most purpose.MaxContextValue octets
		b = append(b, f.v...)
	}
	return b
}

// Encrypt encrypts key material under the root of a purpose: Transit encrypt with the context as associated data, under the newest
// version of the key. The blob is Transit's own ciphertext, "vault:v<version>:...", as octets.
func (s *Service) Encrypt(ctx context.Context, req *connect.Request[keyv1alpha1.EncryptRequest]) (*connect.Response[keyv1alpha1.EncryptResponse], error) {
	k, aad, err := s.rootCall(ctx, "Encrypt", req.Msg.GetPurpose(), purpose.Encrypt, req.Msg.GetContext())
	if err != nil {
		return nil, err
	}
	if n := len(req.Msg.GetPlaintext()); n < 1 || n > maxPlaintext {
		return nil, s.refuse(ctx, "Encrypt", connect.CodeInvalidArgument, reasonPlaintext, "plaintext")
	}
	blob, id, err := s.encrypt(ctx, k, aad, req.Msg.GetPlaintext())
	if err != nil {
		return nil, s.failed(ctx, "Encrypt", err)
	}
	return connect.NewResponse(&keyv1alpha1.EncryptResponse{Blob: blob, KeyId: k.keyID, StoreRequestId: id}), nil
}

// encrypt is Transit encrypt under the root k. It returns the blob and the request id.
func (s *Service) encrypt(ctx context.Context, k *key, aad, plaintext []byte) ([]byte, string, error) {
	var out struct {
		Ciphertext string `json:"ciphertext"`
	}
	id, err := s.transit(ctx, "encrypt/"+k.name, map[string]any{"plaintext": plaintext, "associated_data": aad}, &out)
	if err != nil {
		return nil, "", err
	}
	if len(out.Ciphertext) > maxBlob || !blobPattern.MatchString(out.Ciphertext) {
		return nil, "", errAnswer
	}
	return []byte(out.Ciphertext), id, nil
}

// Decrypt opens a blob under the root of a purpose and the context it was made with.
func (s *Service) Decrypt(ctx context.Context, req *connect.Request[keyv1alpha1.DecryptRequest]) (*connect.Response[keyv1alpha1.DecryptResponse], error) {
	k, aad, err := s.rootCall(ctx, "Decrypt", req.Msg.GetPurpose(), purpose.Decrypt, req.Msg.GetContext())
	if err != nil {
		return nil, err
	}
	blob := req.Msg.GetBlob()
	if len(blob) > maxBlob || !blobPattern.Match(blob) {
		return nil, s.refuse(ctx, "Decrypt", connect.CodeInvalidArgument, reasonBlob, "blob")
	}
	var out struct {
		Plaintext []byte `json:"plaintext"`
	}
	id, err := s.transit(ctx, "decrypt/"+k.name, map[string]any{"ciphertext": string(blob), "associated_data": aad}, &out)
	if err != nil {
		// A blob that does not open is the caller's: another context, another root, or a changed blob. Transit answers 400 and cannot say
		// which, so the port does not either.
		// A version of the key below min_decryption_version ("disallowed by policy (too old)") is the same answer: the blob does not open.
		var status *statusError
		if errors.As(err, &status) && status.status == http.StatusBadRequest &&
			(status.says("message authentication failed") || status.says("invalid ciphertext") ||
				(status.says("disallowed by policy") && status.says("too old"))) {
			return nil, s.refuse(ctx, "Decrypt", connect.CodeInvalidArgument, reasonBlob, "blob")
		}
		return nil, s.failed(ctx, "Decrypt", err)
	}
	if len(out.Plaintext) == 0 {
		return nil, s.failed(ctx, "Decrypt", errAnswer)
	}
	return connect.NewResponse(&keyv1alpha1.DecryptResponse{Plaintext: out.Plaintext, KeyId: k.keyID, StoreRequestId: id}), nil
}

// GenerateDataKey asks OpenBao for a new AES-256 data key under the root: Transit datakey, plaintext, with the context as associated data.
func (s *Service) GenerateDataKey(ctx context.Context, req *connect.Request[keyv1alpha1.GenerateDataKeyRequest]) (*connect.Response[keyv1alpha1.GenerateDataKeyResponse], error) {
	k, aad, err := s.rootCall(ctx, "GenerateDataKey", req.Msg.GetPurpose(), purpose.DataKey, req.Msg.GetContext())
	if err != nil {
		return nil, err
	}
	if req.Msg.GetSpec() != specAES256 {
		return nil, s.refuse(ctx, "GenerateDataKey", connect.CodeInvalidArgument, reasonSpec, "spec")
	}
	var out struct {
		Plaintext  []byte `json:"plaintext"`
		Ciphertext string `json:"ciphertext"`
	}
	id, err := s.transit(ctx, "datakey/plaintext/"+k.name, map[string]any{"bits": 256, "associated_data": aad}, &out)
	if err != nil {
		return nil, s.failed(ctx, "GenerateDataKey", err)
	}
	if len(out.Plaintext) != 32 || len(out.Ciphertext) > maxBlob || !blobPattern.MatchString(out.Ciphertext) {
		return nil, s.failed(ctx, "GenerateDataKey", errAnswer)
	}
	return connect.NewResponse(&keyv1alpha1.GenerateDataKeyResponse{
		Plaintext: out.Plaintext, Blob: []byte(out.Ciphertext), KeyId: k.keyID, StoreRequestId: id,
	}), nil
}

// GenerateDataKeyPairWithoutPlaintext makes an ECDSA key pair in this process and answers its public key and its private key, as PKCS#8
// DER, in a blob under the root: Transit has no call that makes a pair (record 0048: a driver without a call of its own generates and
// encrypts). The private key is never answered in the clear, and its DER is cleared once it is sent.
func (s *Service) GenerateDataKeyPairWithoutPlaintext(ctx context.Context, req *connect.Request[keyv1alpha1.GenerateDataKeyPairWithoutPlaintextRequest]) (*connect.Response[keyv1alpha1.GenerateDataKeyPairWithoutPlaintextResponse], error) {
	const method = "GenerateDataKeyPairWithoutPlaintext"
	k, aad, err := s.rootCall(ctx, method, req.Msg.GetPurpose(), purpose.Encrypt, req.Msg.GetContext())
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
	blob, id, err := s.encrypt(ctx, k, aad, der)
	if err != nil {
		return nil, s.failed(ctx, method, err)
	}
	return connect.NewResponse(&keyv1alpha1.GenerateDataKeyPairWithoutPlaintextResponse{
		SpkiDer: spki, PrivateBlob: blob, KeyId: k.keyID, StoreRequestId: id,
	}), nil
}

// rootCall is the start of every call of the root layer, in the order of the other drivers: the purpose, that it is a root, the operation
// the host allowed for it, the encryption context, and then the key (found and never made).
func (s *Service) rootCall(ctx context.Context, method, name string, op purpose.Operation, c *keyv1alpha1.EncryptionContext) (*key, []byte, error) {
	decl, ok := s.purposes.Lookup(name)
	if !ok {
		return nil, nil, s.refuse(ctx, method, connect.CodeInvalidArgument, reasonPurpose, "purpose")
	}
	if decl.Algorithm != ROOT {
		return nil, nil, s.refuse(ctx, method, connect.CodeFailedPrecondition, reasonAlgorithm, "purpose")
	}
	// encrypt includes data_key.
	if !decl.Allows(op) && (op != purpose.DataKey || !decl.Allows(purpose.Encrypt)) {
		return nil, nil, s.refuse(ctx, method, connect.CodeInvalidArgument, reasonPurpose, "purpose")
	}
	if field := purpose.ValidateContext(c); field != "" {
		return nil, nil, s.refuse(ctx, method, connect.CodeInvalidArgument, reasonContext, field)
	}
	k, err := s.load(ctx, name)
	if err != nil {
		return nil, nil, s.failed(ctx, method, err)
	}
	return k, associatedData(c), nil
}
