package lockedfile

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"filippo.io/age"

	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/purpose"
	"atoom.id/key/software"
)

const phrase = "correct horse battery staple"

func pass() []byte { return []byte(phrase) }

func newFile(t *testing.T, algorithm string) (string, software.Key) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "key.age")
	p := pass()
	k, err := Create(path, algorithm, p, Options{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	wiped(t, p)
	return path, k
}

func wiped(t *testing.T, p []byte) {
	t.Helper()
	if !bytes.Equal(p, make([]byte, len(p))) {
		t.Error("the passphrase was not zeroed")
	}
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // a file of the test
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func write(t *testing.T, raw []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "key.age")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// opens calls Open, checks that the passphrase is zero afterwards and that the error is want.
func opens(t *testing.T, name, path, algorithm, keyID, passphrase string, o Options, want error) software.Key {
	t.Helper()
	p := []byte(passphrase)
	k, err := Open(path, algorithm, keyID, p, o)
	if !errors.Is(err, want) {
		t.Errorf("%s: %v, want %v", name, err, want)
	}
	if err != nil {
		if k.Octets != nil || strings.Contains(err.Error(), path) || (passphrase != "" && strings.Contains(err.Error(), passphrase)) {
			t.Errorf("%s: the refusal gives a key or names the path or the passphrase", name)
		}
	}
	wiped(t, p)
	return k
}

func TestMakeSignAndOpenES384(t *testing.T) {
	path, k := newFile(t, purpose.ES384)
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", fi.Mode(), err)
	}
	again := opens(t, "open", path, purpose.ES384, k.KeyID, phrase, Options{}, nil)
	if again.KeyID != k.KeyID || !bytes.Equal(again.Octets, k.Octets) {
		t.Fatal("another key")
	}
	svc, err := software.New(software.Options{
		Keys:     map[string]software.Key{"sign": again},
		Purposes: []purpose.Declaration{{Name: "sign", Algorithm: purpose.ES384, Operations: []purpose.Operation{purpose.Sign}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	digest := sha512.Sum384([]byte("message"))
	res, err := svc.Sign(context.Background(), connect.NewRequest(&keyv1alpha1.SignRequest{Purpose: "sign", Algorithm: purpose.ES384, Digest: digest[:]}))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(k.Octets)
	if err != nil {
		t.Fatal(err)
	}
	if !ecdsa.VerifyASN1(&parsed.(*ecdsa.PrivateKey).PublicKey, digest[:], res.Msg.GetSignatureDer()) || res.Msg.GetKeyId() != k.KeyID {
		t.Fatal("the signature does not verify")
	}
}

func TestTheOtherAlgorithms(t *testing.T) {
	for _, a := range []string{purpose.ES256, purpose.RS256, purpose.ECDHP384} {
		path, k := newFile(t, a)
		opens(t, a, path, a, k.KeyID, phrase, Options{}, nil)
	}
}

func TestOtherKey(t *testing.T) {
	path, k := newFile(t, purpose.ES384)
	_, other := newFile(t, purpose.ES384)
	opens(t, "another key_id", path, purpose.ES384, other.KeyID, phrase, Options{}, ErrOtherKey)
	opens(t, "no key_id", path, purpose.ES384, "", phrase, Options{}, ErrOtherKey)
	opens(t, "another algorithm", path, purpose.ES256, k.KeyID, phrase, Options{}, ErrOtherKey)
	// The file holds no algorithm, and ES384 and ECDH-P384 are one kind of key.
	opens(t, "the same kind of key", path, purpose.ECDHP384, k.KeyID, phrase, Options{}, nil)
}

func TestARootAndAnUnknownAlgorithmAreRefused(t *testing.T) {
	dir := t.TempDir()
	for _, a := range []string{purpose.ROOT, "ES512", ""} {
		p := pass()
		if _, err := Create(filepath.Join(dir, "k"), a, p, Options{}); !errors.Is(err, errAlgorithm) {
			t.Errorf("Create %q: %v", a, err)
		}
		wiped(t, p)
		opens(t, "Open "+a, filepath.Join(dir, "k"), a, "id", phrase, Options{}, errAlgorithm)
	}
}

// flip changes one base64 character of raw at i to another one.
func flip(raw []byte, i int) []byte {
	out := bytes.Clone(raw)
	if out[i] == 'A' {
		out[i] = 'B'
	} else {
		out[i] = 'A'
	}
	return out
}

func TestWhatWasChanged(t *testing.T) {
	path, k := newFile(t, purpose.ES384)
	raw := read(t, path)
	// The header: "age-encryption.org/v1\n-> scrypt SALT 18\nBODY\n--- MAC\n", then the payload.
	stanza := bytes.Index(raw, []byte("-> scrypt "))
	salt := stanza + len("-> scrypt ")
	body := salt + bytes.IndexByte(raw[salt:], '\n') + 1
	mac := bytes.Index(raw, []byte("\n--- ")) + len("\n--- ")
	second := append([]byte{}, raw[:stanza]...)
	second = append(second, raw[stanza:mac-len("--- ")]...)
	second = append(second, raw[stanza:]...)

	for _, c := range []struct {
		name string
		raw  []byte
		want error
	}{
		{"salt", flip(raw, salt), ErrPassphrase},
		{"stanza body", flip(raw, body), ErrPassphrase},
		{"cost within bounds", bytes.Replace(raw, []byte(" 18\n"), []byte(" 19\n"), 1), ErrPassphrase},
		{"header MAC", flip(raw, mac), ErrDamaged},
		{"payload", append(bytes.Clone(raw[:len(raw)-1]), raw[len(raw)-1]^1), ErrDamaged},
		{"cut payload", raw[:len(raw)-20], ErrDamaged},
		{"cut header", raw[:body], ErrDamaged},
		{"longer", append(bytes.Clone(raw), 'x'), ErrDamaged},
		{"empty", nil, ErrDamaged},
		{"no age header", []byte("not a key"), ErrDamaged},
		{"another stanza type", bytes.Replace(raw, []byte("-> scrypt"), []byte("-> scrypu"), 1), ErrDamaged},
		{"a second stanza", second, ErrDamaged},
		{"salt of another length", bytes.Replace(raw, raw[salt:salt+4], nil, 1), ErrDamaged},
		{"cost that is no number", bytes.Replace(raw, []byte(" 18\n"), []byte(" 1x\n"), 1), ErrDamaged},
		{"over 4 KiB", append(bytes.Clone(raw), make([]byte, maxFile)...), ErrDamaged},
	} {
		opens(t, c.name, write(t, c.raw), purpose.ES384, k.KeyID, phrase, Options{}, c.want)
	}
	opens(t, "wrong passphrase", path, purpose.ES384, k.KeyID, phrase+"x", Options{}, ErrPassphrase)
	opens(t, "empty passphrase", path, purpose.ES384, k.KeyID, "", Options{}, ErrPassphrase)
	opens(t, "no file", path+".none", purpose.ES384, k.KeyID, phrase, Options{}, fs.ErrNotExist)
	if _, err := Open(filepath.Dir(path), purpose.ES384, k.KeyID, pass(), Options{}); err == nil || strings.Contains(err.Error(), filepath.Dir(path)) {
		t.Errorf("a directory: %v", err)
	}
}

// ageFile is a file as the age library, and so the age command, writes it.
func ageFile(t *testing.T, content []byte, logN int) []byte {
	t.Helper()
	r, err := age.NewScryptRecipient(phrase)
	if err != nil {
		t.Fatal(err)
	}
	if logN != 0 {
		r.SetWorkFactor(logN)
	}
	var out bytes.Buffer
	w, err := age.Encrypt(&out, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// The defaults of the age library are what the plain age command uses, in both directions.
func TestTheDefaultsOfAge(t *testing.T) {
	path, k := newFile(t, purpose.ES384)
	id, err := age.NewScryptIdentity(phrase)
	if err != nil {
		t.Fatal(err)
	}
	r, err := age.Decrypt(bytes.NewReader(read(t, path)), id)
	if err != nil {
		t.Fatal(err)
	}
	der, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(der, k.Octets) {
		t.Fatal("age reads another content", err)
	}
	opens(t, "a file of age", write(t, ageFile(t, k.Octets, 0)), purpose.ES384, k.KeyID, phrase, Options{}, nil)
}

func TestWhatIsNotOneKey(t *testing.T) {
	_, k := newFile(t, purpose.ES384)
	for name, content := range map[string][]byte{
		"text":                []byte("hello"),
		"nothing":             {},
		"two keys":            append(bytes.Clone(k.Octets), k.Octets...),
		"a key and one octet": append(bytes.Clone(k.Octets), 0),
		"the key as base64":   []byte(base64.StdEncoding.EncodeToString(k.Octets)),
	} {
		opens(t, name, write(t, ageFile(t, content, 0)), purpose.ES384, k.KeyID, phrase, Options{}, ErrDamaged)
	}
}

// allocated is what f allocates: scrypt at the lowest cost takes 256 MiB.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestCosts(t *testing.T) {
	_, k := newFile(t, purpose.ES384)
	low := write(t, ageFile(t, k.Octets, 17))
	path := filepath.Join(t.TempDir(), "k20")
	k20, err := Create(path, purpose.ES384, pass(), Options{LogN: 20, MaxLogN: 20})
	if err != nil {
		t.Fatal(err)
	}
	high := write(t, bytes.Replace(read(t, path), []byte(" 20\n"), []byte(" 23\n"), 1))
	if n := allocated(func() {
		opens(t, "cost 17", low, purpose.ES384, k.KeyID, phrase, Options{}, ErrCost)
		opens(t, "cost 20 by default", path, purpose.ES384, k20.KeyID, phrase, Options{}, ErrCost)
		opens(t, "cost 23", high, purpose.ES384, k20.KeyID, phrase, Options{MaxLogN: 22}, ErrCost)
	}); n > 16<<20 {
		t.Errorf("a refused cost allocated %d octets: scrypt ran", n)
	}
	opens(t, "cost 20 with MaxLogN 20", path, purpose.ES384, k20.KeyID, phrase, Options{MaxLogN: 20}, nil)
	for _, o := range []Options{{LogN: 17}, {LogN: 20}, {LogN: -1}, {MaxLogN: 17}, {MaxLogN: 23}, {LogN: 21, MaxLogN: 20}} {
		p := pass()
		if _, err := Create(filepath.Join(t.TempDir(), "k"), purpose.ES384, p, o); !errors.Is(err, ErrCost) {
			t.Errorf("Create %+v: %v", o, err)
		}
		wiped(t, p)
		opens(t, "Open with options out of bounds", path, purpose.ES384, k20.KeyID, phrase, o, ErrCost)
	}
}

func TestShortPassphrase(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []string{"", "fourteen chars", strings.Repeat("é", 14), strings.Repeat("\xff", 20)} {
		p := []byte(c)
		if _, err := Create(filepath.Join(dir, "k"), purpose.ES384, p, Options{}); !errors.Is(err, ErrShort) {
			t.Errorf("%q: %v", c, err)
		}
		wiped(t, p)
	}
	if _, err := Create(filepath.Join(dir, "k"), purpose.ES384, []byte(strings.Repeat("é", 15)), Options{}); err != nil {
		t.Errorf("15 characters: %v", err)
	}
}

func onlyFile(t *testing.T, dir, name string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != name {
		t.Errorf("the directory holds %v, %v", entries, err)
	}
}

func TestAFileIsNeverReplaced(t *testing.T) {
	path, _ := newFile(t, purpose.ES384)
	before := read(t, path)
	p := pass()
	if _, err := Create(path, purpose.ES384, p, Options{}); !errors.Is(err, ErrExists) {
		t.Fatal(err)
	}
	wiped(t, p)
	// The name taken after the first look: the hard link refuses.
	keep := place
	defer func() { place = keep }()
	late := filepath.Join(t.TempDir(), "late")
	place = func(path string, data []byte) error {
		if err := os.WriteFile(path, []byte("theirs"), 0o600); err != nil { //nolint:gosec // a file of the test
			t.Fatal(err)
		}
		return keep(path, data)
	}
	if _, err := Create(late, purpose.ES384, pass(), Options{}); !errors.Is(err, ErrExists) {
		t.Fatal(err)
	}
	if string(read(t, late)) != "theirs" || !bytes.Equal(read(t, path), before) {
		t.Error("a file was changed")
	}
	onlyFile(t, filepath.Dir(late), "late")
	onlyFile(t, filepath.Dir(path), "key.age")
}

func TestTwoAtOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key.age")
	var wg sync.WaitGroup
	var keys [2]software.Key
	var errs [2]error
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			keys[i], errs[i] = Create(path, purpose.ES384, pass(), Options{})
		}()
	}
	wg.Wait()
	won := 0
	if errs[0] != nil {
		won = 1
	}
	if errs[won] != nil || !errors.Is(errs[1-won], ErrExists) {
		t.Fatal(errs)
	}
	opens(t, "the winner", path, purpose.ES384, keys[won].KeyID, phrase, Options{}, nil)
	onlyFile(t, filepath.Dir(path), "key.age")
}

// What goes to the disk holds no octet of the private key in the open, and a failure or a panic there leaves nothing and zeroes the
// passphrase.
func TestWhatReachesTheDisk(t *testing.T) {
	keep := place
	defer func() { place = keep }()
	var written []byte
	place = func(path string, data []byte) error {
		written = bytes.Clone(data)
		return keep(path, data)
	}
	path, k := newFile(t, purpose.ES384)
	parsed, err := x509.ParsePKCS8PrivateKey(k.Octets)
	if err != nil {
		t.Fatal(err)
	}
	scalar, err := parsed.(*ecdsa.PrivateKey).Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(written, read(t, path)) || bytes.Contains(written, scalar) || bytes.Contains(written, k.Octets) {
		t.Error("the private key is on the disk in the open")
	}
	onlyFile(t, filepath.Dir(path), "key.age")

	missing := filepath.Join(t.TempDir(), "no", "key.age")
	p := pass()
	if _, err := Create(missing, purpose.ES384, p, Options{}); !errors.Is(err, fs.ErrNotExist) || strings.Contains(err.Error(), filepath.Dir(missing)) {
		t.Errorf("no directory: %v", err)
	}
	wiped(t, p)

	place = func(string, []byte) error { panic("boom") }
	p = pass()
	func() {
		defer func() { _ = recover() }()
		_, _ = Create(filepath.Join(t.TempDir(), "k"), purpose.ES384, p, Options{})
		t.Error("no panic")
	}()
	wiped(t, p)
}
