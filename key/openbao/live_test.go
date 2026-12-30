package openbao_test

// The tests against a real OpenBao, a throwaway one in dev mode that conformance.sh starts: ATOOM_OPENBAO_ADDR is its address and
// ATOOM_OPENBAO_TOKEN its root token, with which a test makes its engine and its keys as a deployment would. The driver itself runs with a
// token that has the smallest policy of the README. Without the variables the tests are skipped, and fail under ATOOM_REQUIRE_OPENBAO=1.
// Never point them at a server that is in use.

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/key/conformance"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/openbao"
	"atoom.id/key/purpose"
)

type live struct {
	addr, root string
	mount      string
}

func liveServer(t *testing.T) *live {
	t.Helper()
	addr, token := os.Getenv("ATOOM_OPENBAO_ADDR"), os.Getenv("ATOOM_OPENBAO_TOKEN")
	if addr == "" || token == "" {
		if os.Getenv("ATOOM_REQUIRE_OPENBAO") != "" {
			t.Fatal("ATOOM_REQUIRE_OPENBAO is set, and ATOOM_OPENBAO_ADDR or ATOOM_OPENBAO_TOKEN is not")
		}
		t.Skip("no throwaway OpenBao: key/openbao/conformance.sh starts one")
	}
	if !strings.HasPrefix(addr, "http://127.0.0.1:") {
		t.Fatal("ATOOM_OPENBAO_ADDR is not on 127.0.0.1: these tests run against a throwaway server of their own only")
	}
	return &live{addr: addr, root: token}
}

// admin is one request with the root token; it fails the test unless OpenBao takes it.
func (l *live) admin(t *testing.T, method, path string, body any) map[string]any {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, l.addr+"/v1/"+path, r)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Vault-Token", l.root)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 300 {
		t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, raw)
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

// engine mounts a Transit engine of the test's own and makes the keys of the declaration in it, as a deployment would.
func (l *live) engine(t *testing.T, decls []purpose.Declaration) {
	t.Helper()
	l.mount = fmt.Sprintf("t%d", time.Now().UnixNano())
	l.admin(t, http.MethodPost, "sys/mounts/"+l.mount, map[string]any{"type": "transit"})
	for _, d := range decls {
		l.admin(t, http.MethodPost, l.mount+"/keys/atoom-"+d.Name, map[string]any{"type": typeOf(d.Algorithm)})
	}
}

// policy writes the smallest policy of the declaration, the one of the README, and returns its name.
func (l *live) policy(t *testing.T, decls []purpose.Declaration) string {
	t.Helper()
	var text strings.Builder
	rule := func(path, capability string) {
		fmt.Fprintf(&text, "path \"%s/%s\" { capabilities = [\"%s\"] }\n", l.mount, path, capability)
	}
	for _, d := range decls {
		key := "atoom-" + d.Name
		rule("keys/"+key, "read")
		if d.Allows(purpose.Sign) {
			rule("sign/"+key, "update")
		}
		if d.Allows(purpose.Encrypt) {
			rule("encrypt/"+key, "update")
			rule("datakey/plaintext/"+key, "update")
		}
		if d.Allows(purpose.DataKey) {
			rule("datakey/plaintext/"+key, "update")
		}
		if d.Allows(purpose.Decrypt) {
			rule("decrypt/"+key, "update")
		}
	}
	l.admin(t, http.MethodPut, "sys/policies/acl/p-"+l.mount, map[string]any{"policy": text.String()})
	return "p-" + l.mount
}

// limited is the options of a driver that holds a token with the smallest policy.
func (l *live) limited(t *testing.T, decls []purpose.Declaration) openbao.Options {
	t.Helper()
	res := l.admin(t, http.MethodPost, "auth/token/create", map[string]any{"policies": []string{l.policy(t, decls)}, "no_default_policy": true, "ttl": "1h"})
	token := res["auth"].(map[string]any)["client_token"].(string)
	return openbao.Options{Address: l.addr, Mount: l.mount, TokenFile: writeFile(t, token), Purposes: decls}
}

func TestLiveConformanceWithTheSmallestPolicy(t *testing.T) {
	l := liveServer(t)
	decls := kitDeclaration()
	l.engine(t, decls)
	var out bytes.Buffer
	if err := conformance.Run(context.Background(), serve(t, l.limited(t, decls)), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	t.Log(out.String())
}

func TestLiveAKeyThatIsNotFitIsRefused(t *testing.T) {
	l := liveServer(t)
	l.engine(t, nil)
	decl := []purpose.Declaration{signing}
	o := l.limited(t, decl)
	for name, c := range map[string]struct {
		body map[string]any
		want string
	}{
		"absent":           {want: "no key for the purpose"},
		"exportable":       {body: map[string]any{"type": "ecdsa-p256", "exportable": true}, want: "exported"},
		"plaintext backup": {body: map[string]any{"type": "ecdsa-p256", "allow_plaintext_backup": true}, want: "backed up"},
		"another type":     {body: map[string]any{"type": "ed25519"}, want: "another type"},
		"derived":          {body: map[string]any{"type": "aes256-gcm96", "derived": true}, want: "another type, is derived"},
	} {
		key := "atoom-sign"
		l.engine(t, nil)
		o := l.limited(t, decl)
		if c.body != nil {
			l.admin(t, http.MethodPost, l.mount+"/keys/"+key, c.body)
		}
		svc, err := openbao.New(o)
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.Check(t.Context()); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	// A mount that is not there: the policy allows the path, so OpenBao says that no engine is at it.
	o.Mount = l.mount + "x"
	svc, err := openbao.New(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Check(t.Context()); err == nil {
		t.Error("a mount that is not there")
	}
}

// The smallest policy has no "create", so a key that was deleted is never made again by an encrypt.
func TestLiveTheDriverNeverMakesAKey(t *testing.T) {
	l := liveServer(t)
	decls := []purpose.Declaration{root}
	l.engine(t, decls)
	c := serve(t, l.limited(t, decls))
	encrypt := func() error {
		_, err := c.Encrypt(t.Context(), connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: "root", Context: ec, Plaintext: []byte("x")}))
		return err
	}
	if err := encrypt(); err != nil {
		t.Fatal(err)
	}
	l.admin(t, http.MethodPost, l.mount+"/keys/atoom-root/config", map[string]any{"deletion_allowed": true})
	l.admin(t, http.MethodDelete, l.mount+"/keys/atoom-root", nil)
	if err := encrypt(); err == nil {
		t.Fatal("an encrypt under a deleted key was served")
	} else {
		t.Log(err)
	}
	l.admin(t, http.MethodPost, l.mount+"/keys/other", nil) // a list of no key is a 404
	keys := l.admin(t, http.MethodGet, l.mount+"/keys?list=true", nil)
	if got := fmt.Sprint(keys["data"]); got != "map[keys:[other]]" {
		t.Errorf("the keys of the engine: %s", got)
	}
}

func TestLiveRotation(t *testing.T) {
	l := liveServer(t)
	decls := []purpose.Declaration{signing, root}
	l.engine(t, decls)
	o := l.limited(t, decls)
	c := serve(t, o)
	digest := sha256.Sum256([]byte("x"))
	keyID := func(who string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", who, err)
		}
		return who
	}
	sign := func() string {
		res, err := c.Sign(t.Context(), connect.NewRequest(&keyv1alpha1.SignRequest{Purpose: "sign", Digest: digest[:], Algorithm: "ES256"}))
		keyID("sign", err)
		return res.Msg.GetKeyId()
	}
	blob, err := c.Encrypt(t.Context(), connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: "root", Context: ec, Plaintext: []byte("before")}))
	keyID("encrypt", err)
	if blob.Msg.GetStoreRequestId() == "" {
		t.Error("no request id")
	}
	before := sign()
	l.admin(t, http.MethodPost, l.mount+"/keys/atoom-sign/rotate", nil)
	l.admin(t, http.MethodPost, l.mount+"/keys/atoom-root/rotate", nil)
	if got := sign(); got != before || !strings.Contains(got, ":v1#") {
		t.Errorf("a running driver moved: %s, %s", before, got)
	}
	// A driver that starts now signs with the new version, and a root's new blobs are under it while the old ones keep opening.
	c = serve(t, o)
	if got := sign(); got == before || !strings.Contains(got, ":v2#") {
		t.Errorf("after a restart: %s", got)
	}
	after, err := c.Encrypt(t.Context(), connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: "root", Context: ec, Plaintext: []byte("after")}))
	keyID("encrypt", err)
	if !bytes.HasPrefix(after.Msg.GetBlob(), []byte("vault:v2:")) || after.Msg.GetKeyId() != blob.Msg.GetKeyId() {
		t.Errorf("%s %s", after.Msg.GetBlob(), after.Msg.GetKeyId())
	}
	for _, b := range [][]byte{blob.Msg.GetBlob(), after.Msg.GetBlob()} {
		if _, err := c.Decrypt(t.Context(), connect.NewRequest(&keyv1alpha1.DecryptRequest{Purpose: "root", Context: ec, Blob: b})); err != nil {
			t.Error(err)
		}
	}
	// The deployment retires the old version: its blobs no longer open, which is the answer for a blob.
	l.admin(t, http.MethodPost, l.mount+"/keys/atoom-root/config", map[string]any{"min_decryption_version": 2})
	_, err = c.Decrypt(t.Context(), connect.NewRequest(&keyv1alpha1.DecryptRequest{Purpose: "root", Context: ec, Blob: blob.Msg.GetBlob()}))
	wantRefusal(t, err, connect.CodeInvalidArgument, "blob")
}

func TestLiveLoginWithAJWT(t *testing.T) {
	l := liveServer(t)
	decls := []purpose.Declaration{signing}
	l.engine(t, decls)
	issuer, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&issuer.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	auth := "jwt-" + l.mount
	l.admin(t, http.MethodPost, "sys/auth/"+auth, map[string]any{"type": "jwt"})
	l.admin(t, http.MethodPost, "auth/"+auth+"/config", map[string]any{
		"jwt_validation_pubkeys": []string{string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))},
	})
	l.admin(t, http.MethodPost, "auth/"+auth+"/role/atoom", map[string]any{
		"role_type": "jwt", "user_claim": "sub", "bound_audiences": []string{"atoom"},
		"token_policies": []string{l.policy(t, decls)}, "token_no_default_policy": true,
	})
	part := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	signed := part(map[string]any{"alg": "RS256", "typ": "JWT"}) + "." +
		part(map[string]any{"sub": "a-workload", "aud": "atoom", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()})
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, issuer, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	o := openbao.Options{
		Address: l.addr, Mount: l.mount, Purposes: decls, AuthMount: auth, Role: "atoom",
		JWTFile: writeFile(t, signed+"."+base64.RawURLEncoding.EncodeToString(sig)),
	}
	digest := sha256.Sum256([]byte("x"))
	if _, err := serve(t, o).Sign(t.Context(), connect.NewRequest(&keyv1alpha1.SignRequest{Purpose: "sign", Digest: digest[:], Algorithm: "ES256"})); err != nil {
		t.Fatal(err)
	}
	o.JWTFile = writeFile(t, signed+".AAAA")
	_, err = serve(t, o).Sign(t.Context(), connect.NewRequest(&keyv1alpha1.SignRequest{Purpose: "sign", Digest: digest[:], Algorithm: "ES256"}))
	wantRefusal(t, err, connect.CodePermissionDenied, "denied")
}

// conformance.sh seals the server as its last step and runs this test against it.
func TestLiveSealedIsUnavailable(t *testing.T) {
	if os.Getenv("ATOOM_OPENBAO_SEALED") == "" {
		t.Skip("the server is not sealed")
	}
	l := liveServer(t)
	o := openbao.Options{Address: l.addr, TokenFile: writeFile(t, l.root), Purposes: []purpose.Declaration{signing}}
	_, err := serve(t, o).PublicKey(t.Context(), connect.NewRequest(&keyv1alpha1.PublicKeyRequest{Purpose: "sign"}))
	wantRefusal(t, err, connect.CodeUnavailable, "store")
	svc, err := openbao.New(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Check(t.Context()); err == nil || !strings.Contains(err.Error(), "sealed") {
		t.Errorf("Check: %v", err)
	}
}
