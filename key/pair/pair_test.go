package pair

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/mlkem"
	"crypto/rand"
	"errors"
	"testing"
)

type parts struct {
	seed []byte
	card *ecdh.PrivateKey
}

func newParts(t *testing.T) parts {
	t.Helper()
	pq, err := mlkem.GenerateKey1024()
	if err != nil {
		t.Fatal(err)
	}
	card, err := ecdh.P384().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return parts{pq.Bytes(), card}
}

func (p parts) private(t *testing.T, agree Agree) *Private {
	t.Helper()
	if agree == nil {
		agree = Software(p.card)
	}
	k, err := NewPrivate(p.seed, p.card.PublicKey(), agree)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

var (
	binding = []byte("what the key is for")
	dataKey = bytes.Repeat([]byte{7}, 32)
)

func TestASealedKeyOpensWithBothHalvesAndOneAgreement(t *testing.T) {
	p, calls := newParts(t), 0
	k := p.private(t, func(ctx context.Context, peer *ecdh.PublicKey) ([]byte, error) {
		calls++
		return Software(p.card)(ctx, peer)
	})
	to, err := NewPublic(k.Public().MLKEM1024(), k.Public().P384()) // a writer has the public halves only
	if err != nil {
		t.Fatal(err)
	}
	enc, sealed, err := to.Seal(binding, dataKey)
	if err != nil {
		t.Fatal(err)
	}
	if len(enc) != EncapsulatedSize || len(sealed) != len(dataKey)+Overhead || len(to.Bytes()) != PublicSize {
		t.Fatalf("lengths %d, %d, %d", len(enc), len(sealed), len(to.Bytes()))
	}
	got, err := k.Open(t.Context(), binding, enc, sealed)
	if err != nil || !bytes.Equal(got, dataKey) {
		t.Fatalf("got %x, %v", got, err)
	}
	if calls != 1 {
		t.Fatalf("%d agreements for one key", calls)
	}
	enc2, sealed2, err := to.Seal(binding, dataKey)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(enc, enc2) || bytes.Equal(sealed, sealed2) {
		t.Fatal("two sealings give the same octets")
	}
}

func TestBothHalvesAreNeeded(t *testing.T) {
	mine, other := newParts(t), newParts(t)
	enc, sealed, err := mine.private(t, nil).Public().Seal(binding, dataKey)
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]parts{
		"another ML-KEM half": {other.seed, mine.card},
		"another P-384 half":  {mine.seed, other.card},
		"another pair":        other,
	} {
		if got, err := p.private(t, nil).Open(t.Context(), binding, enc, sealed); !errors.Is(err, ErrOpen) || got != nil {
			t.Errorf("%s: %x, %v", name, got, err)
		}
	}
	// A card whose public key is the right one and that answers with another key.
	k, err := NewPrivate(mine.seed, mine.card.PublicKey(), Software(other.card))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Open(t.Context(), binding, enc, sealed); !errors.Is(err, ErrOpen) {
		t.Errorf("a wrong answer: %v", err)
	}
}

// What is damaged so that no key can come out never reaches the card, which a person may have to touch.
func TestADamagedKeyIsRefused(t *testing.T) {
	p, calls := newParts(t), 0
	k := p.private(t, func(ctx context.Context, peer *ecdh.PublicKey) ([]byte, error) {
		calls++
		return Software(p.card)(ctx, peer)
	})
	enc, sealed, err := k.Public().Seal(binding, dataKey)
	if err != nil {
		t.Fatal(err)
	}
	flip := func(b []byte, at int) []byte { c := bytes.Clone(b); c[at] ^= 1; return c }
	for _, c := range []struct {
		name                 string
		binding, enc, sealed []byte
		calls                int
		want                 error
	}{
		{"another binding", []byte("something else"), enc, sealed, 1, ErrOpen},
		{"no binding", nil, enc, sealed, 0, ErrSize},
		{"a bit of the ML-KEM ciphertext", binding, flip(enc, 5), sealed, 1, ErrOpen},
		{"a bit of the point", binding, flip(enc, 1568+20), sealed, 0, ErrOpen},
		{"a compressed point", binding, flip(enc, 1568), sealed, 0, ErrOpen},
		{"a bit of the sealed key", binding, enc, flip(sealed, 0), 1, ErrOpen},
		{"a bit of the tag", binding, enc, flip(sealed, len(sealed)-1), 1, ErrOpen},
		{"a short encapsulated key", binding, enc[:len(enc)-1], sealed, 0, ErrOpen},
		{"a tag alone", binding, enc, sealed[:Overhead], 0, ErrOpen},
		{"too long", binding, enc, make([]byte, MaxKeySize+Overhead+1), 0, ErrOpen},
	} {
		calls = 0
		if got, err := k.Open(t.Context(), c.binding, c.enc, c.sealed); !errors.Is(err, c.want) || got != nil {
			t.Errorf("%s: %x, %v", c.name, got, err)
		}
		if calls != c.calls {
			t.Errorf("%s: %d agreements, not %d", c.name, calls, c.calls)
		}
	}
}

// A card that is not touched is not a key that does not open.
func TestTheErrorOfTheAgreementComesThrough(t *testing.T) {
	p, untouched := newParts(t), errors.New("nobody touched the card")
	enc, sealed, err := p.private(t, nil).Public().Seal(binding, dataKey)
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.private(t, func(context.Context, *ecdh.PublicKey) ([]byte, error) { return nil, untouched }).Open(t.Context(), binding, enc, sealed)
	if !errors.Is(err, untouched) || !errors.Is(err, ErrAgree) || errors.Is(err, ErrOpen) {
		t.Errorf("refused: %v", err)
	}
	_, err = p.private(t, func(context.Context, *ecdh.PublicKey) ([]byte, error) { return make([]byte, 47), nil }).Open(t.Context(), binding, enc, sealed)
	if !errors.Is(err, ErrAgree) {
		t.Errorf("a short secret: %v", err)
	}
	type key struct{}
	ctx := context.WithValue(t.Context(), key{}, "the caller's")
	_, err = p.private(t, func(ctx context.Context, peer *ecdh.PublicKey) ([]byte, error) {
		if ctx.Value(key{}) != "the caller's" {
			t.Error("the agreement has another context than Open")
		}
		return Software(p.card)(ctx, peer)
	}).Open(ctx, binding, enc, sealed)
	if err != nil {
		t.Error(err)
	}
}

func TestTheSharedSecretIsWiped(t *testing.T) {
	p := newParts(t)
	var secret []byte
	k := p.private(t, func(_ context.Context, peer *ecdh.PublicKey) ([]byte, error) {
		var err error
		secret, err = p.card.ECDH(peer)
		return secret, err
	})
	enc, sealed, err := k.Public().Seal(binding, dataKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Open(t.Context(), binding, enc, sealed); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(secret, make([]byte, 48)) {
		t.Fatal("the shared secret is still in memory")
	}
}

func TestWrongHalvesAndSizesAreRefused(t *testing.T) {
	p := newParts(t)
	k := p.private(t, nil)
	p256, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]func() error{
		"a short seed":  func() error { _, err := NewPrivate(p.seed[:63], p.card.PublicKey(), Software(p.card)); return err },
		"no P-384 key":  func() error { _, err := NewPrivate(p.seed, nil, Software(p.card)); return err },
		"another curve": func() error { _, err := NewPrivate(p.seed, p256.PublicKey(), Software(p256)); return err },
		"no agreement":  func() error { _, err := NewPrivate(p.seed, p.card.PublicKey(), nil); return err },
	} {
		if err := f(); !errors.Is(err, ErrPrivate) {
			t.Errorf("%s: %v", name, err)
		}
	}
	pq, point := k.Public().MLKEM1024(), k.Public().P384()
	bad := bytes.Clone(point)
	bad[50] ^= 1
	for name, f := range map[string]func() error{
		"the halves changed places":         func() error { _, err := NewPublic(point, pq); return err },
		"a point off the curve":             func() error { _, err := NewPublic(pq, bad); return err },
		"an ML-KEM key that is not reduced": func() error { _, err := NewPublic(bytes.Repeat([]byte{0xff}, MLKEM1024Size), point); return err },
		"one half":                          func() error { _, err := ParsePublic(pq); return err },
	} {
		if err := f(); !errors.Is(err, ErrPublic) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, f := range map[string]func() error{
		"no key":     func() error { _, _, err := k.Public().Seal(binding, nil); return err },
		"a long key": func() error { _, _, err := k.Public().Seal(binding, make([]byte, MaxKeySize+1)); return err },
		"no binding": func() error { _, _, err := k.Public().Seal(nil, dataKey); return err },
	} {
		if err := f(); !errors.Is(err, ErrSize) {
			t.Errorf("%s: %v", name, err)
		}
	}
	enc, sealed, err := k.Public().Seal(binding, make([]byte, MaxKeySize))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := k.Open(t.Context(), binding, enc, sealed); err != nil || len(got) != MaxKeySize {
		t.Errorf("the longest key: %d octets, %v", len(got), err)
	}
}

func TestTheLabelAndTheCopiesOfAPublicPair(t *testing.T) {
	a, b := newParts(t).private(t, nil).Public(), newParts(t).private(t, nil).Public()
	again, err := ParsePublic(a.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if !a.Equal(again) || a.Equal(b) || a.Equal(nil) || a.Label() != again.Label() || a.Label() == b.Label() || len(a.Label()) != 52 {
		t.Fatal("equal pairs and labels do not go together")
	}
	label := a.Label()
	clear(a.Bytes())
	clear(a.MLKEM1024())
	clear(a.P384())
	if a.Label() != label {
		t.Fatal("a caller can change the pair")
	}
}
