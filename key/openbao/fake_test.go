package openbao_test

import (
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/openbao"
	"atoom.id/key/purpose"
)

const fakeToken = "test-token"

// fake answers the part of OpenBao's API that the driver calls, with real cryptography, as OpenBao 2.7 answers it.
type fake struct {
	mu   sync.Mutex
	keys map[string]*fakeKey
	// seen is every request as "METHOD path", and bodies the parsed bodies of the posts.
	seen   []string
	bodies []map[string]any
	// answer, when set, answers a request instead of the fake and says so.
	answer func(w http.ResponseWriter, r *http.Request) bool
	// logins counts the logins; a login gives a new token, and only the newest is taken.
	logins int
	token  string
	lease  int
}

type fakeKey struct {
	typ      string
	versions []any // crypto.Signer, or cipher.AEAD
	extra    map[string]any
}

func newFake(t *testing.T) (*fake, string) {
	t.Helper()
	f := &fake{keys: map[string]*fakeKey{}, token: fakeToken}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv.URL
}

// add makes a key, or a new version of one.
func (f *fake) add(t *testing.T, name, typ string) *fakeKey {
	t.Helper()
	var v any
	var err error
	switch typ {
	case "ecdsa-p256":
		v, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	case "ecdsa-p384":
		v, err = ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	case "rsa-2048":
		v, err = rsa.GenerateKey(rand.Reader, 2048)
	case "rsa-4096":
		v, err = rsa.GenerateKey(rand.Reader, 4096)
	case "aes256-gcm96":
		key := make([]byte, 32)
		_, _ = rand.Read(key)
		block, berr := aes.NewCipher(key)
		if berr != nil {
			t.Fatal(berr)
		}
		v, err = cipher.NewGCM(block)
	default:
		t.Fatalf("the fake has no key type %s", typ)
	}
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	k := f.keys[name]
	if k == nil {
		k = &fakeKey{typ: typ, extra: map[string]any{}}
		f.keys[name] = k
	}
	k.versions = append(k.versions, v)
	return k
}

func reply(w http.ResponseWriter, data any, warnings ...string) {
	_ = json.NewEncoder(w).Encode(map[string]any{"request_id": "fake-request", "data": data, "warnings": warnings})
}

func fail(w http.ResponseWriter, status int, texts ...string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": append([]string{}, texts...)})
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/v1/")
	f.seen = append(f.seen, r.Method+" "+path)
	var body map[string]any
	if r.Method == http.MethodPost {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			fail(w, http.StatusBadRequest, "not JSON")
			return
		}
		f.bodies = append(f.bodies, body)
	}
	if f.answer != nil && f.answer(w, r) {
		return
	}
	if strings.HasPrefix(path, "auth/") && strings.HasSuffix(path, "/login") {
		if body["jwt"] != "a.jwt.value" || body["role"] != "atoom" {
			fail(w, http.StatusBadRequest, "invalid role or JWT")
			return
		}
		f.logins++
		f.token = "login-" + strconv.Itoa(f.logins)
		_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": f.token, "lease_duration": f.lease}})
		return
	}
	if r.Header.Get("X-Vault-Token") != f.token {
		fail(w, http.StatusForbidden, "permission denied")
		return
	}
	rest, ok := strings.CutPrefix(path, "transit/")
	if !ok {
		fail(w, http.StatusNotFound, "no handler for route")
		return
	}
	op, name := rest[:strings.LastIndex(rest, "/")], rest[strings.LastIndex(rest, "/")+1:]
	k := f.keys[name]
	switch {
	case r.Method == http.MethodGet && op == "keys" && k == nil:
		fail(w, http.StatusNotFound)
	case k == nil:
		fail(w, http.StatusBadRequest, "encryption key not found")
	case r.Method == http.MethodGet && op == "keys":
		f.read(w, k)
	case op == "sign":
		f.sign(w, k, body)
	case op == "encrypt":
		f.encrypt(w, k, body, false)
	case op == "datakey/plaintext":
		f.encrypt(w, k, body, true)
	case op == "decrypt":
		f.decrypt(w, k, body)
	default:
		fail(w, http.StatusNotFound, "unsupported path")
	}
}

func (f *fake) read(w http.ResponseWriter, k *fakeKey) {
	versions := map[string]any{}
	for i, v := range k.versions {
		if s, ok := v.(crypto.Signer); ok {
			der, _ := x509.MarshalPKIXPublicKey(s.Public())
			versions[strconv.Itoa(i+1)] = map[string]any{
				"public_key": string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), "creation_time": time.Unix(1700000000, 0).UTC(),
			}
		} else {
			versions[strconv.Itoa(i+1)] = 1700000000
		}
	}
	data := map[string]any{
		"type": k.typ, "derived": false, "exportable": false, "allow_plaintext_backup": false, "imported_key": false, "soft_deleted": false,
		"latest_version": len(k.versions), "keys": versions,
	}
	for name, v := range k.extra {
		data[name] = v
		if v == nil {
			delete(data, name)
		}
	}
	reply(w, data)
}

func b64(v any) []byte {
	s, _ := v.(string)
	b, _ := base64.StdEncoding.DecodeString(s)
	return b
}

func (f *fake) sign(w http.ResponseWriter, k *fakeKey, body map[string]any) {
	version := len(k.versions)
	if v, ok := body["key_version"].(float64); ok {
		version = int(v)
	}
	digest := b64(body["input"])
	hash := crypto.SHA256
	if body["hash_algorithm"] == "sha2-384" {
		hash = crypto.SHA384
	}
	signer, ok := k.versions[version-1].(crypto.Signer)
	if !ok || body["prehashed"] != true {
		fail(w, http.StatusBadRequest, "key type does not support signing")
		return
	}
	var opts crypto.SignerOpts = hash
	if _, isRSA := signer.(*rsa.PrivateKey); isRSA && body["signature_algorithm"] != "pkcs1v15" {
		opts = &rsa.PSSOptions{Hash: hash}
	}
	sig, err := signer.Sign(rand.Reader, digest, opts)
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	reply(w, map[string]any{"signature": fmt.Sprintf("vault:v%d:%s", version, base64.StdEncoding.EncodeToString(sig))})
}

func (f *fake) encrypt(w http.ResponseWriter, k *fakeKey, body map[string]any, datakey bool) {
	aead, ok := k.versions[len(k.versions)-1].(cipher.AEAD)
	if !ok {
		fail(w, http.StatusBadRequest, "key type does not support encryption")
		return
	}
	plaintext := b64(body["plaintext"])
	if datakey {
		plaintext = make([]byte, 32)
		_, _ = rand.Read(plaintext)
	}
	nonce := make([]byte, aead.NonceSize())
	_, _ = rand.Read(nonce)
	out := map[string]any{"ciphertext": fmt.Sprintf("vault:v%d:%s", len(k.versions),
		base64.StdEncoding.EncodeToString(aead.Seal(nonce, nonce, plaintext, b64(body["associated_data"]))))}
	if datakey {
		out["plaintext"] = plaintext
	}
	reply(w, out)
}

func (f *fake) decrypt(w http.ResponseWriter, k *fakeKey, body map[string]any) {
	ciphertext, _ := body["ciphertext"].(string)
	parts := strings.Split(ciphertext, ":")
	version, err := strconv.Atoi(strings.TrimPrefix(parts[1], "v"))
	if err != nil || version > len(k.versions) {
		fail(w, http.StatusBadRequest, "invalid ciphertext: version is too new")
		return
	}
	raw, err := base64.StdEncoding.DecodeString(parts[2])
	aead := k.versions[version-1].(cipher.AEAD)
	if err != nil || len(raw) < aead.NonceSize() {
		fail(w, http.StatusBadRequest, "invalid ciphertext: could not decode base64")
		return
	}
	plaintext, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], b64(body["associated_data"]))
	if err != nil {
		fail(w, http.StatusBadRequest, "cipher: message authentication failed")
		return
	}
	reply(w, map[string]any{"plaintext": plaintext})
}

// typeOf is the Transit key type of an algorithm.
func typeOf(algorithm string) string {
	return map[string]string{
		purpose.ES256: "ecdsa-p256", purpose.ES384: "ecdsa-p384", purpose.RS256: "rsa-2048", purpose.ROOT: "aes256-gcm96",
	}[algorithm]
}

// withoutAgreement is the declaration without the purposes that agree, which the driver refuses.
func withoutAgreement(decls []purpose.Declaration) []purpose.Declaration {
	var out []purpose.Declaration
	for _, d := range decls {
		if d.Algorithm != purpose.ECDHP384 {
			out = append(out, d)
		}
	}
	return out
}

func writeFile(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil { //nolint:gosec // a file in the test directory
		t.Fatal(err)
	}
	return path
}

// options are the options of a driver over the server at url with the fake's token.
func options(t *testing.T, url string, decls ...purpose.Declaration) openbao.Options {
	t.Helper()
	return openbao.Options{Address: url, TokenFile: writeFile(t, fakeToken+"\n"), Purposes: decls}
}

// serve mounts the driver and returns a client of it.
func serve(t *testing.T, opts openbao.Options) keyv1alpha1connect.KeyStoreServiceClient {
	t.Helper()
	svc, err := openbao.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle(svc.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return keyv1alpha1connect.NewKeyStoreServiceClient(srv.Client(), srv.URL)
}

// wantRefusal fails the test unless err is the refusal with the code and the reason.
func wantRefusal(t *testing.T, err error, code connect.Code, reason string) {
	t.Helper()
	if err == nil {
		t.Errorf("want %s/%s, got success", code, reason)
		return
	}
	got, _ := refusal.Reason(err)
	if connect.CodeOf(err) != code || got != reason {
		t.Errorf("want %s/%s, got %s/%s", code, reason, connect.CodeOf(err), got)
	}
}
