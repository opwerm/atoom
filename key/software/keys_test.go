package software_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/key/conformance"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/purpose"
	"atoom.id/key/software"
)

// newKeys makes a key for every purpose, as a host does once, in a step of its own.
func newKeys(t *testing.T, decls []purpose.Declaration) map[string]software.Key {
	t.Helper()
	keys := map[string]software.Key{}
	for _, d := range decls {
		k, err := software.NewKey(d.Algorithm)
		if err != nil {
			t.Fatal(err)
		}
		keys[d.Name] = k
	}
	return keys
}

func serveKeys(t *testing.T, keys map[string]software.Key, decls []purpose.Declaration) keyv1alpha1connect.KeyStoreServiceClient {
	t.Helper()
	svc, err := software.New(software.Options{Keys: keys, Purposes: decls})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle(svc.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return keyv1alpha1connect.NewKeyStoreServiceClient(srv.Client(), srv.URL)
}

// The kit of the port passes with its root cases over keys that the host gives, after the host has cleared its octets; only the case that needs a store that
// attests is skipped. Nothing is written to the working directory.
func TestConformanceOverKeysOfTheHost(t *testing.T) {
	t.Chdir(t.TempDir())
	decls := append(conformance.Declaration(), conformance.RootDeclaration()...)
	keys := newKeys(t, decls)
	c := serveKeys(t, keys, decls)
	for _, k := range keys {
		clear(k.Octets)
	}
	var out bytes.Buffer
	if err := conformance.Run(context.Background(), c, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "22 cases, 21 ok, 0 failed, 1 skipped") {
		t.Fatalf("report: %s", out.String())
	}
	if left, err := os.ReadDir("."); err != nil || len(left) != 0 {
		t.Fatalf("files %v, %v", left, err)
	}
}

// The port returns the key_id that the host keeps in its settings, and says nothing about the age of a key that it did not make.
func TestAKeyOfTheHostIsFoundAndNeverMade(t *testing.T) {
	decls := labPurposes()
	keys := newKeys(t, decls)
	c := serveKeys(t, keys, decls)
	e := ensure(t, c, "sign", purpose.ES256)
	if e.GetCreated() || e.GetCreatedAt() != nil {
		t.Errorf("created %v at %v", e.GetCreated(), e.GetCreatedAt())
	}
	pub, err := c.PublicKey(context.Background(), connect.NewRequest(&keyv1alpha1.PublicKeyRequest{Purpose: "sign"}))
	if err != nil || pub.Msg.GetKeyId() != keys["sign"].KeyID {
		t.Errorf("key_id %q, want %q (%v)", pub.Msg.GetKeyId(), keys["sign"].KeyID, err)
	}
	blob, err := c.Encrypt(context.Background(), connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: "root", Context: labContext(), Plaintext: []byte("x")}))
	if err != nil || blob.Msg.GetKeyId() != keys["root"].KeyID {
		t.Errorf("key_id of the root %q, want %q (%v)", blob.Msg.GetKeyId(), keys["root"].KeyID, err)
	}
}

// Everything that is not exactly the declared keys that the host expects stops the start, with a problem that shows no octet.
func TestAKeyThatTheHostDoesNotExpectStopsTheStart(t *testing.T) {
	decls := labPurposes()
	good := newKeys(t, decls)
	two, err := software.NextRootVersion(good["root"])
	if err != nil {
		t.Fatal(err)
	}
	other := newKeys(t, decls)
	with := func(name string, change func(*software.Key)) map[string]software.Key {
		keys := maps.Clone(good)
		k := keys[name]
		change(&k)
		keys[name] = k
		return keys
	}
	missing := maps.Clone(good)
	delete(missing, "sign")
	extra := maps.Clone(good)
	extra["secret-name"] = other["sign"]
	for _, c := range []struct {
		name string
		keys map[string]software.Key
		want string
	}{
		{"no key at all", map[string]software.Key{}, `key of purpose "sign": not given`},
		{"a missing key", missing, `key of purpose "sign": not given; a missing key is never made`},
		{"a key of no purpose", extra, "a key was given for a purpose that is not declared"},
		{"another key", with("sign", func(k *software.Key) { k.Octets = other["sign"].Octets }), "another key than the host expects"},
		{"no expectation", with("sign", func(k *software.Key) { k.KeyID = "" }), "does not say which key it expects"},
		{"no expectation of a root", with("root", func(k *software.Key) { k.KeyID = "" }), "does not say which key it expects"},
		{"another root", with("root", func(k *software.Key) { k.Octets = other["root"].Octets }), "another key than the host expects"},
		{"an older root put back", with("root", func(k *software.Key) { k.RootVersion = 2 }), "the newest version is 1, and the host expects 2"},
		{"a newer root than the settings say", with("root", func(k *software.Key) { k.Octets = two.Octets }), "the newest version is 2, and the host expects 1"},
		{"a version of a key that has none", with("sign", func(k *software.Key) { k.RootVersion = 1 }), "the newest version is 0"},
		{"a root for a signing purpose", with("sign", func(k *software.Key) { *k = good["root"] }), "not a PKCS#8 private key"},
		{"a signing key for a root", with("root", func(k *software.Key) { *k = good["sign"] }), "not a root key set file"},
		{"a key that is cut", with("sign", func(k *software.Key) { k.Octets = k.Octets[:20] }), "not a PKCS#8 private key"},
		{"a root that is cut", with("root", func(k *software.Key) { k.Octets = k.Octets[:len(k.Octets)-1] }), "not a whole number of versions"},
		{"no octets", with("sign", func(k *software.Key) { k.Octets = nil }), "not a PKCS#8 private key"},
	} {
		t.Run(c.name, func(t *testing.T) {
			opts := software.Options{Keys: c.keys, Purposes: decls, Logger: slog.New(slog.DiscardHandler)}
			_, err := software.New(opts)
			var p *software.Problems
			if !errors.As(err, &p) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("New: %v, want %q", err, c.want)
			}
			if err2 := software.CheckOptions(opts); err2 == nil || err2.Error() != err.Error() {
				t.Errorf("CheckOptions says %v, New %v", err2, err)
			}
			if strings.Contains(err.Error(), "secret-name") {
				t.Errorf("an undeclared name is repeated: %v", err)
			}
		})
	}
}

// Keys and a directory exclude each other, and a host whose keys did not open gets no driver from an empty choice.
func TestThereIsOneSourceOfKeys(t *testing.T) {
	decls := labPurposes()
	keys := newKeys(t, decls)
	for name, opts := range map[string]software.Options{
		"both":              {Keys: keys, StateDir: filepath.Join(t.TempDir(), "state")},
		"keys and lab root": {Keys: keys, LabRoot: true},
		"neither":           {},
	} {
		opts.Purposes = decls
		if _, err := software.New(opts); err == nil {
			t.Errorf("%s: New took it", name)
		}
		if err := software.CheckOptions(opts); err == nil {
			t.Errorf("%s: CheckOptions took it", name)
		}
	}
}

// The next version of a root of the host: old blobs open, and the older set is left as it was. The octets are those of the file of a state
// directory, so a root can also begin there.
func TestTheNextVersionOfARootOfTheHost(t *testing.T) {
	decls := labPurposes()
	keys := newKeys(t, decls)
	ctx := context.Background()
	old, err := serveKeys(t, keys, decls).Encrypt(ctx, connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: "root", Context: labContext(), Plaintext: []byte("old")}))
	if err != nil {
		t.Fatal(err)
	}
	before := bytes.Clone(keys["root"].Octets)
	next, err := software.NextRootVersion(keys["root"])
	if err != nil || next.RootVersion != 2 || next.KeyID != keys["root"].KeyID || !bytes.Equal(before, keys["root"].Octets) {
		t.Fatalf("%v version %d, %v", next, next.RootVersion, err)
	}
	keys["root"] = next
	dec, err := serveKeys(t, keys, decls).Decrypt(ctx, connect.NewRequest(&keyv1alpha1.DecryptRequest{Purpose: "root", Context: labContext(), Blob: old.Msg.GetBlob()}))
	if err != nil || string(dec.Msg.GetPlaintext()) != "old" {
		t.Fatalf("a blob of version 1 after version 2: %v", err)
	}
	for name, k := range map[string]software.Key{"a signing key": keys["sign"], "an older set": {Octets: before, KeyID: next.KeyID, RootVersion: 2}, "nothing": {}} {
		if _, err := software.NextRootVersion(k); err == nil {
			t.Errorf("%s got a next version", name)
		}
	}

	state := labState(t, decls)
	file, err := os.ReadFile(filepath.Join(state, "root.root")) //nolint:gosec // the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	made, err := serveLab(t, state, decls).Encrypt(ctx, connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: "root", Context: labContext(), Plaintext: []byte("file")}))
	if err != nil {
		t.Fatal(err)
	}
	keys["root"] = software.Key{Octets: file, KeyID: made.Msg.GetKeyId(), RootVersion: 1}
	dec, err = serveKeys(t, keys, decls).Decrypt(ctx, connect.NewRequest(&keyv1alpha1.DecryptRequest{Purpose: "root", Context: labContext(), Blob: made.Msg.GetBlob()}))
	if err != nil || string(dec.Msg.GetPlaintext()) != "file" {
		t.Fatalf("a blob of the file's root: %v", err)
	}
}

func TestNoKeyOfAnUnknownAlgorithm(t *testing.T) {
	for _, a := range []string{"", "RS512", "ROOT "} {
		if k, err := software.NewKey(a); err == nil || k.Octets != nil {
			t.Errorf("%q: %v, %v", a, k, err)
		}
	}
}

// However a key or the options that hold it are printed or logged, the octets do not show.
func TestAPrintedKeyShowsNoOctet(t *testing.T) {
	keys := newKeys(t, labPurposes())
	opts := software.Options{Keys: keys}
	var out bytes.Buffer
	text, js := slog.New(slog.NewTextHandler(&out, nil)), slog.New(slog.NewJSONHandler(&out, nil))
	for _, v := range []any{keys["root"], keys, &opts, opts.Keys} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%x", "%q", "%d"} {
			fmt.Fprintf(&out, verb+"\n", v)
		}
		text.Info("x", "v", v)
		js.Info("x", "v", v)
	}
	j, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	out.Write(j)
	if !strings.Contains(out.String(), keys["root"].KeyID) {
		t.Error("the key_id is not shown")
	}
	for name, k := range keys {
		some := k.Octets[len(k.Octets)-24:]
		hexed, decimal := hex.EncodeToString(some), strings.Trim(fmt.Sprintf("%d", some), "[]")
		for _, form := range []string{string(some), hexed, strings.ToUpper(hexed), decimal, base64.StdEncoding.EncodeToString(k.Octets)} {
			if strings.Contains(out.String(), form) {
				t.Errorf("the octets of %s show", name)
			}
		}
	}
}
