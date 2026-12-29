package wrap

import (
	"bytes"
	"crypto/aes"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha512"
	"encoding/binary"
	"testing"

	josecipher "github.com/go-jose/go-jose/v4/cipher"
)

func key384(t *testing.T) *ecdh.PrivateKey {
	t.Helper()
	k, err := ecdh.P384().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func agree(t *testing.T, k *ecdh.PrivateKey, p *ecdh.PublicKey) []byte {
	t.Helper()
	z, err := k.ECDH(p)
	if err != nil {
		t.Fatal(err)
	}
	return z
}

func provenContext() Context {
	return Context{Domain: "atoom-wrap-v2", Installation: "i", Scope: "s", Purpose: "p", Generation: 7, Recipient: "r"}
}

func openProven(t *testing.T, c Context, p Parties, recipient *ecdh.PrivateKey, eph, wrapped []byte) ([]byte, error) {
	t.Helper()
	e, err := ParsePublic(eph)
	if err != nil {
		t.Fatal(err)
	}
	return OpenProven(c, p, eph, agree(t, recipient, e), agree(t, recipient, p.MakerPublic), wrapped)
}

func TestAProvenWrapOpens(t *testing.T) {
	r, m := key384(t), key384(t)
	for _, tc := range []struct {
		name  string
		maker *ecdh.PrivateKey
	}{{"another maker", m}, {"the recipient is the maker", r}} {
		t.Run(tc.name, func(t *testing.T) {
			p := Parties{Maker: "m", MakerPublic: tc.maker.PublicKey(), RecipientPublic: r.PublicKey()}
			want := bytes.Repeat([]byte{9}, DataKeyLen)
			eph, wrapped, err := MakeProven(provenContext(), p, agree(t, tc.maker, r.PublicKey()), want)
			if err != nil {
				t.Fatal(err)
			}
			got, err := openProven(t, provenContext(), p, r, eph, wrapped)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("%x, %v", got, err)
			}
		})
	}
}

// TestAPublicKeyIsNotEnough is what the form is for: who holds the public keys alone makes no wrap that opens, whatever they put in the
// place of the static secret.
func TestAPublicKeyIsNotEnough(t *testing.T) {
	r, other := key384(t), key384(t)
	p := Parties{Maker: "r", MakerPublic: r.PublicKey(), RecipientPublic: r.PublicKey()}
	guesses := map[string][]byte{
		"zeros":                       make([]byte, secretLen),
		"their own key's agreement":   agree(t, other, r.PublicKey()),
		"the x of the public key":     r.PublicKey().Bytes()[1 : 1+secretLen],
		"the agreement with themself": agree(t, other, other.PublicKey()),
	}
	for name, zs := range guesses {
		eph, wrapped, err := MakeProven(provenContext(), p, zs, make([]byte, DataKeyLen))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := openProven(t, provenContext(), p, r, eph, wrapped); err == nil {
			t.Errorf("%s: the wrap opens", name)
		}
	}
	// A wrap of the first form does not open as a proven one.
	c := provenContext()
	eph, wrapped, err := Wrap(c, r.PublicKey(), make([]byte, DataKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openProven(t, c, p, r, eph, wrapped); err == nil {
		t.Error("a wrap without a maker opens")
	}
}

func TestAProvenWrapIsBoundToAllItsParts(t *testing.T) {
	r, m, other := key384(t), key384(t), key384(t)
	p := Parties{Maker: "m", MakerPublic: m.PublicKey(), RecipientPublic: r.PublicKey()}
	eph, wrapped, err := MakeProven(provenContext(), p, agree(t, m, r.PublicKey()), make([]byte, DataKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	contexts := map[string]func(*Context){
		"domain":       func(c *Context) { c.Domain = "atoom-wrap-v1" },
		"installation": func(c *Context) { c.Installation = "j" },
		"scope":        func(c *Context) { c.Scope = "t" },
		"purpose":      func(c *Context) { c.Purpose = "q" },
		"generation":   func(c *Context) { c.Generation = 8 },
		"recipient":    func(c *Context) { c.Recipient = "q" },
	}
	for name, change := range contexts {
		c := provenContext()
		change(&c)
		if _, err := openProven(t, c, p, r, eph, wrapped); err == nil {
			t.Errorf("%s: a copy under another opens", name)
		}
	}
	for name, q := range map[string]Parties{
		"maker label": {Maker: "n", MakerPublic: p.MakerPublic, RecipientPublic: p.RecipientPublic},
		"maker key":   {Maker: "m", MakerPublic: other.PublicKey(), RecipientPublic: p.RecipientPublic},
	} {
		if _, err := openProven(t, provenContext(), q, r, eph, wrapped); err == nil {
			t.Errorf("%s: another opens", name)
		}
	}
	for i := range wrapped {
		bad := bytes.Clone(wrapped)
		bad[i] ^= 1
		if _, err := openProven(t, provenContext(), p, r, eph, bad); err == nil {
			t.Fatalf("byte %d changed: it opens", i)
		}
	}
}

func TestTheParties(t *testing.T) {
	r := key384(t)
	k256, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	zs := make([]byte, secretLen)
	for name, p := range map[string]Parties{
		"no label":     {MakerPublic: r.PublicKey(), RecipientPublic: r.PublicKey()},
		"no maker":     {Maker: "m", RecipientPublic: r.PublicKey()},
		"no recipient": {Maker: "m", MakerPublic: r.PublicKey()},
		"P-256":        {Maker: "m", MakerPublic: k256.PublicKey(), RecipientPublic: r.PublicKey()},
	} {
		if _, _, err := MakeProven(provenContext(), p, zs, make([]byte, DataKeyLen)); err == nil {
			t.Errorf("%s: a wrap was made", name)
		}
	}
	ok := Parties{Maker: "m", MakerPublic: r.PublicKey(), RecipientPublic: r.PublicKey()}
	if _, _, err := MakeProven(provenContext(), ok, zs[:47], make([]byte, DataKeyLen)); err == nil {
		t.Error("a short secret was taken")
	}
	if _, _, err := MakeProven(provenContext(), ok, zs, make([]byte, 16)); err == nil {
		t.Error("a short data key was taken")
	}
}

// TestTheBytesOfAProvenWrap derives the key-encryption key a second time from the text of the format, without the code of the package.
func TestTheBytesOfAProvenWrap(t *testing.T) {
	r, m := key384(t), key384(t)
	p := Parties{Maker: "m", MakerPublic: m.PublicKey(), RecipientPublic: r.PublicKey()}
	want := bytes.Repeat([]byte{3}, DataKeyLen)
	zs := agree(t, m, r.PublicKey())
	eph, wrapped, err := MakeProven(provenContext(), p, zs, want)
	if err != nil {
		t.Fatal(err)
	}
	e, err := ParsePublic(eph)
	if err != nil {
		t.Fatal(err)
	}
	part := func(b, v []byte) []byte { return append(binary.BigEndian.AppendUint16(b, uint16(len(v))), v...) } //nolint:gosec // every part of the test is short
	info := []byte("atoom-wrap-v2")
	for _, v := range []string{"i", "s", "p"} {
		info = part(info, []byte(v))
	}
	info = binary.BigEndian.AppendUint32(info, 7)
	for _, v := range [][]byte{[]byte("r"), []byte("m"), eph, r.PublicKey().Bytes(), m.PublicKey().Bytes()} {
		info = part(info, v)
	}
	kek, err := hkdf.Key(sha512.New384, append(agree(t, r, e), zs...), nil, string(info), 32)
	if err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(kek)
	if err != nil {
		t.Fatal(err)
	}
	got, err := josecipher.KeyUnwrap(block, wrapped)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%x, %v", got, err)
	}
}
