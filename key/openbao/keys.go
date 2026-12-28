package openbao

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"strconv"
	"time"

	"atoom.id/key/keyid"
	"atoom.id/key/purpose"
)

// The algorithms of the key-store port that the driver serves.
const (
	ES384 = purpose.ES384 // a Transit key of the type ecdsa-p384; the digest is SHA-384
	ES256 = purpose.ES256 // ecdsa-p256; SHA-256
	RS256 = purpose.RS256 // rsa-2048, signing with pkcs1v15; SHA-256
	ROOT  = purpose.ROOT  // aes256-gcm96, with the encryption context as the associated data
)

// shape is how an algorithm is a Transit key: its type, and the name of the hash of the digest that sign takes.
type shape struct {
	keyType string
	hash    string
}

var shapes = map[string]shape{
	ES384: {"ecdsa-p384", "sha2-384"},
	ES256: {"ecdsa-p256", "sha2-256"},
	RS256: {"rsa-2048", "sha2-256"},
	ROOT:  {"aes256-gcm96", ""},
}

// key is a Transit key as it was read once.
type key struct {
	name      string // the Transit key
	algorithm string
	version   int    // the version that signs, the newest at the time of the read; a root encrypts with the newest of the time of the call
	keyID     string // the key_id of the port
	spki      []byte // none for a root
	public    crypto.PublicKey
	createdAt time.Time
}

// Sentinel errors of the key operations; the service maps them to refusals.
var (
	errAbsent     = errors.New("openbao: no key for the purpose")
	errMount      = errors.New("openbao: there is no engine at the mount")
	errAlgorithm  = errors.New("openbao: the key is of another type, is derived, or was imported")
	errExportable = errors.New("openbao: the key may be exported or backed up in plaintext")
	errState      = errors.New("openbao: the key is deleted or has no version that can be used")
)

// keyInfo is what a read of a Transit key answers, as far as the driver reads it. A member of keys is an object for an asymmetric key and
// the time of its making, in seconds, for a symmetric one.
type keyInfo struct {
	Type                 string                     `json:"type"`
	Derived              bool                       `json:"derived"`
	Exportable           *bool                      `json:"exportable"`
	AllowPlaintextBackup *bool                      `json:"allow_plaintext_backup"`
	ImportedKey          bool                       `json:"imported_key"`
	SoftDeleted          bool                       `json:"soft_deleted"`
	LatestVersion        int                        `json:"latest_version"`
	Keys                 map[string]json.RawMessage `json:"keys"`
}

// load returns the key of a declared purpose: from memory when it was read before, else from OpenBao. Two calls that read the same purpose
// at once both ask, and the one that stores first wins: both return that key.
func (s *Service) load(ctx context.Context, name string) (*key, error) {
	s.mu.Lock()
	k := s.keys[name]
	s.mu.Unlock()
	if k != nil {
		return k, nil
	}
	decl, ok := s.purposes.Lookup(name)
	if !ok {
		return nil, errAbsent
	}
	k, err := s.read(ctx, s.names[name], decl.Algorithm)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if first := s.keys[name]; first != nil {
		return first, nil
	}
	s.keys[name] = k
	return k, nil
}

// read reads a Transit key and holds it to the algorithm of its purpose.
func (s *Service) read(ctx context.Context, name, algorithm string) (*key, error) {
	res, err := s.bao.call(ctx, http.MethodGet, s.mount+"/keys/"+name, nil)
	var status *statusError
	switch {
	case errors.As(err, &status) && status.status == http.StatusNotFound:
		// A key that is not there has no text; a mount that is not there says so.
		if len(status.texts) > 0 {
			return nil, errMount
		}
		return nil, errAbsent
	case err != nil:
		return nil, err
	}
	var info keyInfo
	if err := json.Unmarshal(res.Data, &info); err != nil {
		return nil, errAnswer
	}
	switch {
	case info.Type != shapes[algorithm].keyType || info.Derived || info.ImportedKey:
		return nil, errAlgorithm
	case info.Exportable == nil || info.AllowPlaintextBackup == nil:
		// An answer that does not say is not one that says no.
		return nil, errAnswer
	case *info.Exportable || *info.AllowPlaintextBackup:
		return nil, errExportable
	case info.SoftDeleted || info.LatestVersion < 1:
		return nil, errState
	}
	raw, ok := info.Keys[strconv.Itoa(info.LatestVersion)]
	if !ok {
		return nil, errState
	}
	k := &key{name: name, algorithm: algorithm, version: info.LatestVersion, keyID: s.mount + "/" + name}
	if algorithm == ROOT {
		// The key_id of a root has no version: its versions are the store's business, and a blob names its own.
		var made int64
		if err := json.Unmarshal(raw, &made); err != nil {
			return nil, errAnswer
		}
		if made > 0 {
			k.createdAt = time.Unix(made, 0).UTC()
		}
		return k, nil
	}
	var v struct {
		PublicKey    string    `json:"public_key"`
		CreationTime time.Time `json:"creation_time"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, errAnswer
	}
	if k.public, k.spki, err = publicKey(v.PublicKey, algorithm); err != nil {
		return nil, err
	}
	k.createdAt = v.CreationTime
	k.keyID += ":v" + strconv.Itoa(k.version) + "#" + keyid.Fingerprint(k.spki)
	return k, nil
}

// publicKey reads the PEM public key of a version and holds it to the algorithm. It returns it parsed and as SubjectPublicKeyInfo in DER.
func publicKey(text, algorithm string) (crypto.PublicKey, []byte, error) {
	block, _ := pem.Decode([]byte(text))
	if block == nil {
		return nil, nil, errAnswer
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, nil, errAnswer
	}
	fits := false
	switch p := pub.(type) {
	case *ecdsa.PublicKey:
		fits = (algorithm == ES384 && p.Curve == elliptic.P384()) || (algorithm == ES256 && p.Curve == elliptic.P256())
	case *rsa.PublicKey:
		fits = algorithm == RS256 && p.N.BitLen() == 2048
	}
	if !fits {
		return nil, nil, errAlgorithm
	}
	spki, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, nil, errAnswer
	}
	return pub, spki, nil
}

// verifies says whether the signature over the digest is one of the public key. An ECDSA signature is ASN.1 DER.
func verifies(pub crypto.PublicKey, digest, signature []byte) bool {
	switch p := pub.(type) {
	case *ecdsa.PublicKey:
		return ecdsa.VerifyASN1(p, digest, signature)
	case *rsa.PublicKey:
		return rsa.VerifyPKCS1v15(p, crypto.SHA256, digest, signature) == nil
	}
	return false
}
