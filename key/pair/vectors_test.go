package pair

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/mlkem"
	"crypto/sha3"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"
)

// octets is hexadecimal in the vector file.
type octets []byte

func (o *octets) UnmarshalText(text []byte) (err error) {
	*o, err = hex.DecodeString(string(text))
	return err
}

type vector struct {
	Name         string `json:"name"`
	Binding      octets `json:"binding"`
	Key          octets `json:"key"`
	Encapsulated octets `json:"encapsulated"`
	Sealed       octets `json:"sealed"`
}

type vectors struct {
	Form      string   `json:"form"`
	Seed      octets   `json:"mlkem1024_seed"`
	Scalar    octets   `json:"p384_private"`
	MLKEM1024 octets   `json:"mlkem1024"`
	P384      octets   `json:"p384"`
	Label     string   `json:"label"`
	Opens     []vector `json:"opens"`
	Refused   []vector `json:"refused"`
}

// The test vectors of the form (record 0079, section 2). THEY ARE NEVER EDITED: a change that fails them is a change of the form, which
// gets a new name and a new directory beside this one. This also holds a new Go to the draft: crypto/hpke follows the draft, and
// what it wrote before must still open.
func readVectors(t *testing.T) (vectors, *ecdh.PrivateKey) {
	t.Helper()
	raw, err := os.ReadFile("testdata/v1/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v vectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if v.Form != Form || len(v.Opens) != 2 || len(v.Refused) != 5 {
		t.Fatalf("form %q, %d that open, %d refused", v.Form, len(v.Opens), len(v.Refused))
	}
	card, err := ecdh.P384().NewPrivateKey(v.Scalar)
	if err != nil {
		t.Fatal(err)
	}
	return v, card
}

func TestTheVectors(t *testing.T) {
	v, card := readVectors(t)
	k, err := NewPrivate(v.Seed, card.PublicKey(), Software(card))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(k.Public().MLKEM1024(), v.MLKEM1024) || !bytes.Equal(k.Public().P384(), v.P384) || k.Public().Label() != v.Label {
		t.Fatal("the public halves or the label differ")
	}
	for _, c := range v.Opens {
		if got, err := k.Open(context.Background(), c.Binding, c.Encapsulated, c.Sealed); err != nil || !bytes.Equal(got, c.Key) {
			t.Errorf("%s: %x, %v", c.Name, got, err)
		}
	}
	for _, c := range v.Refused {
		if got, err := k.Open(context.Background(), c.Binding, c.Encapsulated, c.Sealed); !errors.Is(err, ErrOpen) || got != nil {
			t.Errorf("%s: %x, %v", c.Name, got, err)
		}
	}
}

// byThePage opens a sealed key as docs/README.md describes the form, with no HPKE library: the page is enough to write a reader again.
func byThePage(seed []byte, own *ecdh.PrivateKey, binding, encapsulated, sealed []byte) ([]byte, error) {
	pq, err := mlkem.NewDecapsulationKey1024(seed)
	if err != nil {
		return nil, err
	}
	ciphertext, point := encapsulated[:1568], encapsulated[1568:]
	first, err := pq.Decapsulate(ciphertext)
	if err != nil {
		return nil, err
	}
	peer, err := ecdh.P384().NewPublicKey(point)
	if err != nil {
		return nil, err
	}
	second, err := own.ECDH(peer)
	if err != nil {
		return nil, err
	}
	shared := sha3.Sum256(slices.Concat(first, second, point, own.PublicKey().Bytes(), []byte("MLKEM1024-P384")))

	suite := []byte{'H', 'P', 'K', 'E', 0x00, 0x51, 0x00, 0x02, 0x00, 0x02}
	extract := func(salt []byte, label string, in []byte) []byte {
		out, _ := hkdf.Extract(sha512.New384, slices.Concat([]byte("HPKE-v1"), suite, []byte(label), in), salt)
		return out
	}
	info := slices.Concat([]byte("atoom-key-pair-v1"), []byte{0}, binding)
	schedule := slices.Concat([]byte{0}, extract(nil, "psk_id_hash", nil), extract(nil, "info_hash", info))
	secret := extract(shared[:], "secret", nil)
	expand := func(label string, n int) []byte {
		in := slices.Concat(binary.BigEndian.AppendUint16(nil, uint16(n)), []byte("HPKE-v1"), suite, []byte(label), schedule) //nolint:gosec // 32 or 12
		out, _ := hkdf.Expand(sha512.New384, secret, string(in), n)
		return out
	}
	block, err := aes.NewCipher(expand("key", 32))
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, expand("base_nonce", 12), sealed, nil)
}

func TestThePageIsEnoughToReadTheForm(t *testing.T) {
	v, card := readVectors(t)
	for _, c := range v.Opens {
		if got, err := byThePage(v.Seed, card, c.Binding, c.Encapsulated, c.Sealed); err != nil || !bytes.Equal(got, c.Key) {
			t.Errorf("%s: %x, %v", c.Name, got, err)
		}
	}
	for _, c := range v.Refused {
		if got, err := byThePage(v.Seed, card, c.Binding, c.Encapsulated, c.Sealed); err == nil {
			t.Errorf("%s opened: %x", c.Name, got)
		}
	}
}
