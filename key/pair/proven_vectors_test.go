package pair

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/mlkem"
	"crypto/sha3"
	"crypto/sha512"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"
)

type provenVector struct {
	vector
	Maker     string `json:"maker"`
	Recipient string `json:"recipient"`
}

type provenPair struct {
	Seed   octets `json:"mlkem1024_seed"`
	Scalar octets `json:"p384_private"`
	Public octets `json:"public"`
	Label  string `json:"label"`
}

func (p provenPair) card(t testing.TB) *ecdh.PrivateKey {
	t.Helper()
	card, err := ecdh.P384().NewPrivateKey(p.Scalar)
	if err != nil {
		t.Fatal(err)
	}
	return card
}

// The test vectors of the proven form. THEY ARE NEVER EDITED (readVectors).
func readProvenVectors(t testing.TB) (pairs map[string]provenPair, opens, refused []provenVector) {
	t.Helper()
	raw, err := os.ReadFile("testdata/proven-v1/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Form    string                `json:"form"`
		Pairs   map[string]provenPair `json:"pairs"`
		Opens   []provenVector        `json:"opens"`
		Refused []provenVector        `json:"refused"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if v.Form != FormProven || len(v.Pairs) != 3 || len(v.Opens) != 4 || len(v.Refused) != 9 {
		t.Fatalf("form %q, %d pairs, %d that open, %d refused", v.Form, len(v.Pairs), len(v.Opens), len(v.Refused))
	}
	return v.Pairs, v.Opens, v.Refused
}

func TestTheProvenVectors(t *testing.T) {
	pairs, opens, refused := readProvenVectors(t)
	private := map[string]*Private{}
	for name, p := range pairs {
		card := p.card(t)
		k, err := NewPrivate(p.Seed, card.PublicKey(), Software(card))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(k.Public().Bytes(), p.Public) || k.Public().Label() != p.Label {
			t.Fatalf("the public halves or the label of %s differ", name)
		}
		private[name] = k
	}
	// A reader that drops the zeros at the start of an agreement passes every other vector.
	c, a := pairs["c"].card(t), pairs["a"].card(t)
	if x, err := c.ECDH(a.PublicKey()); err != nil || x[0] != 0 {
		t.Fatalf("the agreement of a and c begins with no zero octet, %v", err)
	}
	for _, c := range opens {
		if got, err := private[c.Recipient].OpenFrom(t.Context(), private[c.Maker].Public(), c.Binding, c.Encapsulated, c.Sealed); err != nil || !bytes.Equal(got, c.Key) {
			t.Errorf("%s: %x, %v", c.Name, got, err)
		}
	}
	for _, c := range refused {
		if got, err := private[c.Recipient].OpenFrom(t.Context(), private[c.Maker].Public(), c.Binding, c.Encapsulated, c.Sealed); !errors.Is(err, ErrOpen) || got != nil {
			t.Errorf("%s: %x, %v", c.Name, got, err)
		}
	}
}

// provenByThePage opens a proven key as docs/proven.md describes the form, with no HPKE library.
func provenByThePage(own provenPair, card *ecdh.PrivateKey, maker, binding, encapsulated, sealed []byte) ([]byte, error) {
	pq, err := mlkem.NewDecapsulationKey1024(own.Seed)
	if err != nil {
		return nil, err
	}
	agree := func(point []byte) []byte {
		peer, e := ecdh.P384().NewPublicKey(point)
		if e != nil {
			err = e
			return nil
		}
		x, e := card.ECDH(peer)
		if e != nil {
			err = e
		}
		return x
	}
	kem, e := pq.Decapsulate(encapsulated[:1568])
	if e != nil {
		return nil, e
	}
	fresh := agree(encapsulated[1568:])
	second := agree(maker[1568:])
	if err != nil {
		return nil, err
	}
	shared := sha3.Sum256(slices.Concat(kem, fresh, encapsulated[1568:], own.Public[1568:], []byte("MLKEM1024-P384")))

	suite := []byte{'H', 'P', 'K', 'E', 0x00, 0x51, 0x00, 0x02, 0xff, 0xff}
	extract := func(salt []byte, label string, in []byte) []byte {
		out, _ := hkdf.Extract(sha512.New384, slices.Concat([]byte("HPKE-v1"), suite, []byte(label), in), salt)
		return out
	}
	expand := func(secret []byte, label string, in []byte) []byte {
		out, _ := hkdf.Expand(sha512.New384, secret, string(slices.Concat([]byte{0, 48}, []byte("HPKE-v1"), suite, []byte(label), in)), 48)
		return out
	}
	name := []byte("atoom-key-pair-proven-v1\x00")
	info := name
	for _, f := range [][]byte{maker, own.Public, binding} {
		info = slices.Concat(info, binary.BigEndian.AppendUint32(nil, uint32(len(f))), f) //nolint:gosec // short
	}
	schedule := slices.Concat([]byte{0}, extract(nil, "psk_id_hash", nil), extract(nil, "info_hash", info))
	exporter := expand(extract(shared[:], "secret", nil), "exp", schedule)
	first := expand(exporter, "sec", []byte("maker"))
	key, err := hkdf.Key(sha512.New384, slices.Concat(first, second), nil, string(slices.Concat(name, encapsulated)), 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, make([]byte, 12), sealed, nil)
}

func TestTheProvenPageIsEnoughToReadTheForm(t *testing.T) {
	pairs, opens, refused := readProvenVectors(t)
	for _, c := range opens {
		own := pairs[c.Recipient]
		if got, err := provenByThePage(own, own.card(t), pairs[c.Maker].Public, c.Binding, c.Encapsulated, c.Sealed); err != nil || !bytes.Equal(got, c.Key) {
			t.Errorf("%s: %x, %v", c.Name, got, err)
		}
	}
	for _, c := range refused {
		own := pairs[c.Recipient]
		if got, err := provenByThePage(own, own.card(t), pairs[c.Maker].Public, c.Binding, c.Encapsulated, c.Sealed); err == nil {
			t.Errorf("%s opened: %x", c.Name, got)
		}
	}
}
