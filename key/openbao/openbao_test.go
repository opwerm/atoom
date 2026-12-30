package openbao_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/driver"
	"atoom.id/key/conformance"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/openbao"
	"atoom.id/key/purpose"
)

var (
	signing = purpose.Declaration{Name: "sign", Algorithm: purpose.ES256, Operations: []purpose.Operation{purpose.Sign}}
	root    = purpose.Declaration{Name: "root", Algorithm: purpose.ROOT, Operations: []purpose.Operation{purpose.Encrypt, purpose.Decrypt}}
	ec      = &keyv1alpha1.EncryptionContext{Domain: "d", Installation: "i", Scope: "s", Purpose: "p", Generation: 1}
)

// kitDeclaration is the declaration of the kit, its root purposes included, without the purposes that agree.
func kitDeclaration() []purpose.Declaration {
	return withoutAgreement(append(conformance.Declaration(), conformance.RootDeclaration()...))
}

func TestConformancePassesOverTheFake(t *testing.T) {
	f, url := newFake(t)
	decls := kitDeclaration()
	for _, d := range decls {
		f.add(t, openbao.DefaultKeyPrefix+d.Name, typeOf(d.Algorithm))
	}
	var out bytes.Buffer
	if err := conformance.Run(context.Background(), serve(t, options(t, url, decls...)), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), " 0 failed") {
		t.Fatalf("report: %s", out.String())
	}
	// The driver posts to the four operations of the engine and reads keys, and nothing else.
	for _, seen := range f.seen {
		method, path, _ := strings.Cut(seen, " ")
		switch {
		case method == http.MethodGet && strings.HasPrefix(path, "transit/keys/"):
		case method == http.MethodPost && (strings.HasPrefix(path, "transit/sign/") || strings.HasPrefix(path, "transit/encrypt/") ||
			strings.HasPrefix(path, "transit/decrypt/") || strings.HasPrefix(path, "transit/datakey/plaintext/")):
		default:
			t.Errorf("the driver asked %s", seen)
		}
	}
}

func TestCapabilitiesSayNoKeyAgreement(t *testing.T) {
	_, url := newFake(t)
	c := serve(t, options(t, url, signing))
	res, err := c.Capabilities(t.Context(), connect.NewRequest(&keyv1alpha1.CapabilitiesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(res.Msg.GetAlgorithms(), " "); res.Msg.GetStore() != "openbao" || res.Msg.GetAttests() || got != "ES384 ES256 RS256 ROOT" {
		t.Errorf("%s %v %s", res.Msg.GetStore(), res.Msg.GetAttests(), got)
	}
	_, err = c.Ecdh(t.Context(), connect.NewRequest(&keyv1alpha1.EcdhRequest{Purpose: "sign", PeerPublic: make([]byte, 97)}))
	wantRefusal(t, err, connect.CodeFailedPrecondition, "algorithm")
	_, err = c.Attest(t.Context(), connect.NewRequest(&keyv1alpha1.AttestRequest{Purpose: "sign"}))
	if connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Errorf("Attest: %v", err)
	}
	o := options(t, url, purpose.Declaration{Name: "agree", Algorithm: purpose.ECDHP384, Operations: []purpose.Operation{purpose.Agree}})
	if _, err := openbao.New(o); err == nil || !strings.Contains(err.Error(), "no key agreement") {
		t.Errorf("a declaration that agrees: %v", err)
	}
}

func TestOptionsThatAreRefused(t *testing.T) {
	good := openbao.Options{Address: "https://bao.example:8200", TokenFile: "t", Purposes: []purpose.Declaration{signing, root}}
	if _, err := openbao.New(good); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*openbao.Options){
		"no address":                 func(o *openbao.Options) { o.Address = "" },
		"http to another host":       func(o *openbao.Options) { o.Address = "http://bao.example:8200" },
		"http to a name":             func(o *openbao.Options) { o.Address = "http://localhost:8200" },
		"a path in the address":      func(o *openbao.Options) { o.Address = "https://bao.example/v1" },
		"a user in the address":      func(o *openbao.Options) { o.Address = "https://u:p@bao.example" },
		"no sign-in":                 func(o *openbao.Options) { o.TokenFile = "" },
		"two sign-ins":               func(o *openbao.Options) { o.JWTFile, o.Role = "j", "r" },
		"a role with a token":        func(o *openbao.Options) { o.Role = "r" },
		"a login without a role":     func(o *openbao.Options) { o.TokenFile, o.JWTFile = "", "j" },
		"a mount that climbs":        func(o *openbao.Options) { o.Mount = "../sys" },
		"a prefix with a slash":      func(o *openbao.Options) { o.KeyPrefix = "a/" },
		"a key with a query":         func(o *openbao.Options) { o.KeyNames = map[string]string{"sign": "k?x"} },
		"a key of no purpose":        func(o *openbao.Options) { o.KeyNames = map[string]string{"other": "k"} },
		"one key for two purposes":   func(o *openbao.Options) { o.KeyNames = map[string]string{"sign": "atoom-root"} },
		"a CA file that is not one":  func(o *openbao.Options) { o.CAFile = writeFile(t, "no certificate") },
		"a CA file that is not here": func(o *openbao.Options) { o.CAFile = "/does/not/exist" },
	} {
		o := good
		change(&o)
		_, err := openbao.New(o)
		if err == nil {
			t.Errorf("%s: taken", name)
		} else if strings.Contains(err.Error(), "/does/not") || strings.Contains(err.Error(), "bao.example") {
			t.Errorf("%s: the error repeats a path or an address: %v", name, err)
		}
	}
}

func TestSignKeepsTheVersionItFirstRead(t *testing.T) {
	f, url := newFake(t)
	f.add(t, "atoom-sign", "ecdsa-p256")
	c := serve(t, options(t, url, signing))
	digest := sha256.Sum256([]byte("x"))
	sign := func() (*keyv1alpha1.SignResponse, error) {
		res, err := c.Sign(t.Context(), connect.NewRequest(&keyv1alpha1.SignRequest{Purpose: "sign", Digest: digest[:], Algorithm: "ES256"}))
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}
	first, err := sign()
	if err != nil {
		t.Fatal(err)
	}
	pub, err := c.PublicKey(t.Context(), connect.NewRequest(&keyv1alpha1.PublicKeyRequest{Purpose: "sign"}))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(pub.Msg.GetSpkiDer())
	if want := "transit/atoom-sign:v1#" + hex.EncodeToString(sum[:]); first.GetKeyId() != want || pub.Msg.GetKeyId() != want {
		t.Errorf("key_id %q and %q, want %q", first.GetKeyId(), pub.Msg.GetKeyId(), want)
	}
	f.add(t, "atoom-sign", "ecdsa-p256") // a rotation
	again, err := sign()
	if err != nil || again.GetKeyId() != first.GetKeyId() {
		t.Errorf("after a rotation: %v %q", err, again.GetKeyId())
	}
	if last := f.bodies[len(f.bodies)-1]; last["key_version"] != float64(1) || last["prehashed"] != true || last["hash_algorithm"] != "sha2-256" || last["marshaling_algorithm"] != "asn1" {
		t.Errorf("the request: %v", last)
	}
	// The key is deleted and made again under its name: its version 1 is another key, and nothing signs under the old key_id.
	f.mu.Lock()
	delete(f.keys, "atoom-sign")
	f.mu.Unlock()
	f.add(t, "atoom-sign", "ecdsa-p256")
	_, err = sign()
	wantRefusal(t, err, connect.CodeFailedPrecondition, "store")
	f.mu.Lock()
	delete(f.keys, "atoom-sign")
	f.mu.Unlock()
	_, err = sign()
	wantRefusal(t, err, connect.CodeNotFound, "absent")
}

func TestADigestOfAnotherLengthNeverReachesTheServer(t *testing.T) {
	f, url := newFake(t)
	c := serve(t, options(t, url, signing))
	_, err := c.Sign(t.Context(), connect.NewRequest(&keyv1alpha1.SignRequest{Purpose: "sign", Digest: make([]byte, 48), Algorithm: "ES256"}))
	wantRefusal(t, err, connect.CodeInvalidArgument, "digest")
	if len(f.seen) != 0 {
		t.Errorf("asked %v", f.seen)
	}
}

func TestCheckRefusesAKeyThatIsNotFit(t *testing.T) {
	for name, c := range map[string]struct {
		typ   string
		extra map[string]any
		want  string
	}{
		"absent":                     {want: "no key for the purpose"},
		"another type":               {typ: "ecdsa-p384", want: "another type"},
		"derived":                    {typ: "ecdsa-p256", extra: map[string]any{"derived": true}, want: "derived"},
		"imported":                   {typ: "ecdsa-p256", extra: map[string]any{"imported_key": true}, want: "imported"},
		"exportable":                 {typ: "ecdsa-p256", extra: map[string]any{"exportable": true}, want: "exported"},
		"plaintext backup":           {typ: "ecdsa-p256", extra: map[string]any{"allow_plaintext_backup": true}, want: "backed up"},
		"says nothing of export":     {typ: "ecdsa-p256", extra: map[string]any{"exportable": nil}, want: "not one of the Transit API"},
		"soft deleted":               {typ: "ecdsa-p256", extra: map[string]any{"soft_deleted": true}, want: "deleted"},
		"another curve than it says": {typ: "ecdsa-p384", extra: map[string]any{"type": "ecdsa-p256"}, want: "another type"},
	} {
		f, url := newFake(t)
		if c.typ != "" {
			f.add(t, "atoom-sign", c.typ).extra = c.extra
		}
		svc, err := openbao.New(options(t, url, signing))
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.Check(t.Context()); err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), `"sign"`) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	// An RSA key of another size.
	f, url := newFake(t)
	f.add(t, "atoom-rsa", "rsa-4096").typ = "rsa-2048"
	svc, err := openbao.New(options(t, url, purpose.Declaration{Name: "rsa", Algorithm: purpose.RS256}))
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Check(t.Context()); err == nil {
		t.Error("a 4096-bit key was taken for RS256")
	}
}

func TestDecryptOfARetiredVersionIsABlobThatDoesNotOpen(t *testing.T) {
	f, url := newFake(t)
	f.add(t, "atoom-root", "aes256-gcm96")
	client := serve(t, options(t, url, root))
	f.answer = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost {
			return false
		}
		fail(w, http.StatusBadRequest, "ciphertext or signature version is disallowed by policy (too old)")
		return true
	}
	_, err := client.Decrypt(t.Context(), connect.NewRequest(&keyv1alpha1.DecryptRequest{Purpose: "root", Context: ec, Blob: []byte("vault:v1:AAAA")}))
	wantRefusal(t, err, connect.CodeInvalidArgument, "blob")
}

func TestStatusesAreTheRefusalsOfThePort(t *testing.T) {
	for _, c := range []struct {
		status int
		text   string
		code   connect.Code
		reason string
	}{
		{http.StatusForbidden, "permission denied", connect.CodePermissionDenied, "denied"},
		{http.StatusServiceUnavailable, "Vault is sealed", connect.CodeUnavailable, "store"},
		{http.StatusTooManyRequests, "rate limit", connect.CodeUnavailable, "store"},
		{http.StatusTemporaryRedirect, "", connect.CodeUnavailable, "store"},
		{http.StatusInternalServerError, "internal", connect.CodeUnavailable, "store"},
		{http.StatusBadGateway, "", connect.CodeUnavailable, "store"},
		{http.StatusBadRequest, "something else at transit/keys/secret-name", connect.CodeInternal, "store"},
		{http.StatusBadRequest, "ciphertext or signature version is disallowed by policy (too old)", connect.CodeFailedPrecondition, "store"},
	} {
		f, url := newFake(t)
		f.add(t, "atoom-root", "aes256-gcm96")
		client := serve(t, options(t, url, root))
		f.answer = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodPost {
				return false
			}
			w.Header().Set("Location", "http://127.0.0.1:1/elsewhere")
			fail(w, c.status, c.text)
			return true
		}
		_, err := client.Encrypt(t.Context(), connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: "root", Context: ec, Plaintext: []byte("x")}))
		wantRefusal(t, err, c.code, c.reason)
		if err != nil && c.text != "" && strings.Contains(err.Error(), c.text) {
			t.Errorf("the refusal repeats the server: %v", err)
		}
	}
}

func TestAnAnswerThatIgnoredAParameterIsNeverUsed(t *testing.T) {
	f, url := newFake(t)
	f.add(t, "atoom-root", "aes256-gcm96")
	client := serve(t, options(t, url, root))
	f.answer = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost {
			return false
		}
		reply(w, map[string]any{"ciphertext": "vault:v1:AAAA", "plaintext": make([]byte, 32)},
			"Endpoint ignored these unrecognized parameters: [associated_data]")
		return true
	}
	_, err := client.GenerateDataKey(t.Context(), connect.NewRequest(&keyv1alpha1.GenerateDataKeyRequest{Purpose: "root", Context: ec, Spec: "AES-256"}))
	wantRefusal(t, err, connect.CodeFailedPrecondition, "store")
}

func TestAnswersAreBoundedAndHeldToTheirForm(t *testing.T) {
	f, url := newFake(t)
	f.add(t, "atoom-root", "aes256-gcm96")
	client := serve(t, options(t, url, root))
	for name, body := range map[string]string{
		"too large":        `{"data":{"ciphertext":"` + strings.Repeat("A", 1<<20) + `"}}`,
		"not JSON":         "<html>",
		"no data":          `{}`,
		"not a ciphertext": `{"data":{"ciphertext":"plain"}}`,
	} {
		f.answer = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodPost {
				return false
			}
			_, _ = w.Write([]byte(body))
			return true
		}
		_, err := client.Encrypt(t.Context(), connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: "root", Context: ec, Plaintext: []byte("x")}))
		if connect.CodeOf(err) != connect.CodeInternal {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAServerThatDoesNotAnswerIsUnavailable(t *testing.T) {
	stop := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stop }))
	defer slow.Close()
	defer close(stop)
	for name, url := range map[string]string{"slow": slow.URL, "not there": "http://127.0.0.1:1"} {
		o := options(t, url, signing)
		o.Timeout = 50 * time.Millisecond
		_, err := serve(t, o).PublicKey(t.Context(), connect.NewRequest(&keyv1alpha1.PublicKeyRequest{Purpose: "sign"}))
		if connect.CodeOf(err) != connect.CodeUnavailable {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestTheTokenFileIsReadAtEachRequest(t *testing.T) {
	f, url := newFake(t)
	f.add(t, "atoom-root", "aes256-gcm96")
	o := options(t, url, root)
	client := serve(t, o)
	encrypt := func() error {
		_, err := client.Encrypt(t.Context(), connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: "root", Context: ec, Plaintext: []byte("x")}))
		return err
	}
	if err := encrypt(); err != nil {
		t.Fatal(err)
	}
	f.token = "renewed"
	wantRefusal(t, encrypt(), connect.CodePermissionDenied, "denied")
	if err := os.WriteFile(o.TokenFile, []byte("renewed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := encrypt(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(o.TokenFile, []byte("two\nlines\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, encrypt(), connect.CodeUnavailable, "store")
}

func TestALoginIsKeptUntilItIsNearItsEndOrRefused(t *testing.T) {
	f, url := newFake(t)
	f.lease = 3600
	f.add(t, "atoom-root", "aes256-gcm96")
	o := options(t, url, root)
	o.TokenFile, o.JWTFile, o.Role = "", writeFile(t, "a.jwt.value"), "atoom"
	client := serve(t, o)
	encrypt := func() error {
		_, err := client.Encrypt(t.Context(), connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: "root", Context: ec, Plaintext: []byte("x")}))
		return err
	}
	for range 3 {
		if err := encrypt(); err != nil {
			t.Fatal(err)
		}
	}
	if f.logins != 1 || f.seen[0] != "POST auth/kubernetes/login" {
		t.Errorf("%d logins, %v", f.logins, f.seen)
	}
	f.token = "revoked"
	wantRefusal(t, encrypt(), connect.CodePermissionDenied, "denied")
	if err := encrypt(); err != nil || f.logins != 2 {
		t.Errorf("after a revoked token: %v, %d logins", err, f.logins)
	}
	// A login that is refused.
	o.Role = "other"
	_, err := serve(t, o).Encrypt(t.Context(), connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: "root", Context: ec, Plaintext: []byte("x")}))
	wantRefusal(t, err, connect.CodePermissionDenied, "denied")
}

func TestNoLineAndNoErrorHoldsASecretOrAPath(t *testing.T) {
	f, url := newFake(t)
	f.add(t, "atoom-root", "aes256-gcm96")
	var lines bytes.Buffer
	o := options(t, url, root)
	o.Logger = slog.New(slog.NewTextHandler(&lines, nil))
	client := serve(t, o)
	f.answer = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost {
			return false
		}
		fail(w, http.StatusBadRequest, "a text with transit/encrypt/atoom-root in it")
		return true
	}
	_, err := client.Encrypt(t.Context(), connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: "root", Context: ec, Plaintext: []byte("the-secret")}))
	for _, never := range []string{fakeToken, "the-secret", "transit/", url, o.TokenFile} {
		if strings.Contains(lines.String(), never) || strings.Contains(fmt.Sprint(err), never) {
			t.Errorf("%q is in a line or an error: %s %v", never, lines.String(), err)
		}
	}
}

// The bytes of the associated data are a part of every stored blob (record 0079): they never change.
func TestTheAssociatedDataOfAContextIsFixed(t *testing.T) {
	const want = "00000006646f6d61696e0000000164" + // domain d
		"0000000c696e7374616c6c6174696f6e0000000169" + // installation i
		"0000000573636f70650000000173" + // scope s
		"00000007707572706f73650000000170" + // purpose p
		"0000000a67656e65726174696f6e000000013" + "1" // generation 1
	if got := hex.EncodeToString(openbao.AssociatedData(ec)); got != want {
		t.Errorf("%s, want %s", got, want)
	}
}

func TestTheEntryBindsTheDriverAndChecksTheKeys(t *testing.T) {
	f, url := newFake(t)
	reg := driver.NewRegistry[keyv1alpha1connect.KeyStoreServiceClient]()
	if err := reg.Add(openbao.Entry()); err != nil {
		t.Fatal(err)
	}
	settings := driver.Settings{"address": url, "tokenFile": writeFile(t, fakeToken), "purposes": []purpose.Declaration{signing}}
	if _, _, err := reg.Open(t.Context(), openbao.EntryName, settings, driver.Require{}); err == nil {
		t.Fatal("the entry opened with no key")
	}
	f.add(t, "atoom-sign", "ecdsa-p256")
	client, stop, err := reg.Open(t.Context(), openbao.EntryName, settings, driver.Require{Purposes: []string{"sign"}})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if _, err := client.PublicKey(t.Context(), connect.NewRequest(&keyv1alpha1.PublicKeyRequest{Purpose: "sign"})); err != nil {
		t.Fatal(err)
	}
}

// The root of the pairs and the root of the data keys may be one key (record 0099); no other two purposes share one.
func TestTwoRootsMayNameOneKey(t *testing.T) {
	data := purpose.Declaration{Name: "data-root", Algorithm: purpose.ROOT, Operations: []purpose.Operation{purpose.DataKey, purpose.Decrypt}}
	o := openbao.Options{Address: "https://bao.example:8200", TokenFile: "t", Purposes: []purpose.Declaration{signing, root, data}, KeyNames: map[string]string{"data-root": "atoom-root"}}
	if _, err := openbao.New(o); err != nil {
		t.Fatalf("two roots over one key: %v", err)
	}
	o.KeyNames = map[string]string{"data-root": "atoom-sign"}
	if _, err := openbao.New(o); err == nil {
		t.Fatal("a root and a signing purpose over one key were taken")
	}
	if !openbao.BringsKeyMaterial([]purpose.Declaration{{Name: "d", Algorithm: purpose.ROOT, Operations: []purpose.Operation{purpose.DataKey}}}) {
		t.Fatal("a root with data_key brings key material")
	}
}

func TestOnlyARootThatEncryptsOrDecryptsBringsKeyMaterial(t *testing.T) {
	if openbao.BringsKeyMaterial([]purpose.Declaration{signing, {Name: "r", Algorithm: purpose.ROOT}}) {
		t.Error("signing keys bring none")
	}
	if !openbao.BringsKeyMaterial([]purpose.Declaration{signing, root}) {
		t.Error("a root brings it")
	}
}
