package pair

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"errors"
	"testing"
)

// counting is the pair of p, and how often its P-384 half was asked.
func (p parts) counting(t *testing.T) (*Private, *int) {
	t.Helper()
	n := new(int)
	return p.private(t, func(ctx context.Context, peer *ecdh.PublicKey) ([]byte, error) {
		*n++
		return Software(p.card)(ctx, peer)
	}), n
}

func TestAProvenKeyOpensFromItsMaker(t *testing.T) {
	a, asked := newParts(t).counting(t)
	b, opened := newParts(t).counting(t)
	for name, c := range map[string]struct {
		to            *Private
		seals, opens  int
		asked, opener *int
	}{
		"another pair":     {b, 1, 2, asked, opened},
		"the maker itself": {a, 1, 2, asked, asked},
	} {
		*asked, *opened = 0, 0
		enc, sealed, err := a.SealTo(t.Context(), c.to.Public(), binding, dataKey)
		if err != nil {
			t.Fatal(err)
		}
		if *c.asked != c.seals || len(enc) != EncapsulatedSize || len(sealed) != len(dataKey)+Overhead {
			t.Fatalf("%s: %d agreements to seal, lengths %d and %d", name, *c.asked, len(enc), len(sealed))
		}
		*asked, *opened = 0, 0
		got, err := c.to.OpenFrom(t.Context(), a.Public(), binding, enc, sealed)
		if err != nil || !bytes.Equal(got, dataKey) || *c.opener != c.opens {
			t.Fatalf("%s: %x, %v, %d agreements to open", name, got, err, *c.opener)
		}
		enc2, sealed2, err := a.SealTo(t.Context(), c.to.Public(), binding, dataKey)
		if err != nil || bytes.Equal(enc, enc2) || bytes.Equal(sealed, sealed2) {
			t.Fatalf("%s: two sealings give the same octets, %v", name, err)
		}
	}
}

func TestAProvenKeyOfAnotherMakerDoesNotOpen(t *testing.T) {
	makerParts, otherParts := newParts(t), newParts(t)
	maker, other := makerParts.private(t, nil), otherParts.private(t, nil)
	own := newParts(t).private(t, nil)
	enc, sealed, err := maker.SealTo(t.Context(), own.Public(), binding, dataKey)
	if err != nil {
		t.Fatal(err)
	}
	mixed := func(pq, point *Private) *Public {
		p, err := NewPublic(pq.Public().MLKEM1024(), point.Public().P384())
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	for name, m := range map[string]*Public{
		"another maker":                 other.Public(),
		"the recipient as the maker":    own.Public(),
		"the maker's P-384 half alone":  mixed(other, maker),
		"the maker's ML-KEM half alone": mixed(maker, other),
	} {
		if got, err := own.OpenFrom(t.Context(), m, binding, enc, sealed); !errors.Is(err, ErrOpen) || got != nil {
			t.Errorf("%s: %x, %v", name, got, err)
		}
	}
	if got, err := other.OpenFrom(t.Context(), maker.Public(), binding, enc, sealed); !errors.Is(err, ErrOpen) || got != nil {
		t.Errorf("another recipient: %x, %v", got, err)
	}
	// Who has the public halves of the maker and not its P-384 key names it in vain.
	named, err := NewPrivate(makerParts.seed, makerParts.card.PublicKey(), Software(otherParts.card))
	if err != nil {
		t.Fatal(err)
	}
	enc, sealed, err = named.SealTo(t.Context(), own.Public(), binding, dataKey)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := own.OpenFrom(t.Context(), maker.Public(), binding, enc, sealed); !errors.Is(err, ErrOpen) || got != nil {
		t.Errorf("a maker in name only: %x, %v", got, err)
	}
}

// A key of the one form is never taken for one of the other, also between the same pairs.
func TestTheTwoFormsDoNotOpenAsEachOther(t *testing.T) {
	k := newParts(t).private(t, nil)
	enc, sealed, err := k.Public().Seal(binding, dataKey)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := k.OpenFrom(t.Context(), k.Public(), binding, enc, sealed); !errors.Is(err, ErrOpen) || got != nil {
		t.Errorf("a key of no maker opened as proven: %x, %v", got, err)
	}
	enc, sealed, err = k.SealTo(t.Context(), k.Public(), binding, dataKey)
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string][]byte{"the binding": binding, "the fields of the proven form": provenInfo(k.public, k.public, binding)[len(FormProven)+1:]} {
		if got, err := k.Open(t.Context(), b, enc, sealed); !errors.Is(err, ErrOpen) || got != nil {
			t.Errorf("%s: a proven key opened as one of no maker: %x, %v", name, got, err)
		}
	}
}

func TestADamagedProvenKeyIsRefused(t *testing.T) {
	maker := newParts(t).private(t, nil)
	k, calls := newParts(t).counting(t)
	enc, sealed, err := maker.SealTo(t.Context(), k.Public(), binding, dataKey)
	if err != nil {
		t.Fatal(err)
	}
	flip := func(b []byte, at int) []byte { c := bytes.Clone(b); c[at] ^= 1; return c }
	for _, c := range []struct {
		name                 string
		maker                *Public
		binding, enc, sealed []byte
		calls                int
		want                 error
	}{
		{"another binding", maker.Public(), []byte("something else"), enc, sealed, 2, ErrOpen},
		{"no binding", maker.Public(), nil, enc, sealed, 0, ErrSize},
		{"no maker", nil, binding, enc, sealed, 0, ErrPublic},
		{"a maker that holds no key", &Public{}, binding, enc, sealed, 0, ErrPublic},
		{"a bit of the ML-KEM ciphertext", maker.Public(), binding, flip(enc, 5), sealed, 2, ErrOpen},
		{"a bit of the point", maker.Public(), binding, flip(enc, 1568+20), sealed, 0, ErrOpen},
		{"a bit of the sealed key", maker.Public(), binding, enc, flip(sealed, 0), 2, ErrOpen},
		{"a bit of the tag", maker.Public(), binding, enc, flip(sealed, len(sealed)-1), 2, ErrOpen},
		{"a short encapsulated key", maker.Public(), binding, enc[:len(enc)-1], sealed, 0, ErrOpen},
		{"a tag alone", maker.Public(), binding, enc, sealed[:Overhead], 0, ErrOpen},
		{"too long", maker.Public(), binding, enc, make([]byte, MaxKeySize+Overhead+1), 0, ErrOpen},
	} {
		*calls = 0
		if got, err := k.OpenFrom(t.Context(), c.maker, c.binding, c.enc, c.sealed); !errors.Is(err, c.want) || got != nil {
			t.Errorf("%s: %x, %v", c.name, got, err)
		}
		if *calls != c.calls {
			t.Errorf("%s: %d agreements, not %d", c.name, *calls, c.calls)
		}
	}
	for name, f := range map[string]func() error{
		"no key": func() error { _, _, err := maker.SealTo(t.Context(), k.Public(), binding, nil); return err },
		"a long key": func() error {
			_, _, err := maker.SealTo(t.Context(), k.Public(), binding, make([]byte, MaxKeySize+1))
			return err
		},
		"no binding": func() error { _, _, err := maker.SealTo(t.Context(), k.Public(), nil, dataKey); return err },
	} {
		if err := f(); !errors.Is(err, ErrSize) {
			t.Errorf("%s: %v", name, err)
		}
	}
	*calls = 0
	for name, to := range map[string]*Public{"no recipient": nil, "a recipient that holds no key": {}} {
		if _, _, err := k.SealTo(t.Context(), to, binding, dataKey); !errors.Is(err, ErrPublic) || *calls != 0 {
			t.Errorf("%s: %v, %d agreements", name, err, *calls)
		}
		if _, _, err := to.Seal(binding, dataKey); !errors.Is(err, ErrPublic) {
			t.Errorf("%s, the first form: %v", name, err)
		}
	}
}

// Each agreement can fail by itself, says so, and leaves no secret behind.
func TestTheAgreementsOfAProvenKey(t *testing.T) {
	maker, p := newParts(t).private(t, nil), newParts(t)
	enc, sealed, err := maker.SealTo(t.Context(), p.private(t, nil).Public(), binding, dataKey)
	if err != nil {
		t.Fatal(err)
	}
	untouched := errors.New("nobody touched the card")
	for fails := range 3 { // 0: none
		for _, short := range []bool{false, true} {
			var secrets [][]byte
			k := p.private(t, func(_ context.Context, peer *ecdh.PublicKey) ([]byte, error) {
				s, err := p.card.ECDH(peer)
				if err != nil {
					t.Fatal(err)
				}
				if len(secrets)+1 == fails {
					if !short {
						secrets = append(secrets, s)
						return s, untouched
					}
					s = s[:47]
				}
				secrets = append(secrets, s)
				return s, nil
			})
			open := func() error { _, err := k.OpenFrom(t.Context(), maker.Public(), binding, enc, sealed); return err }
			seal := func() error { _, _, err := k.SealTo(t.Context(), maker.Public(), binding, dataKey); return err }
			for name, f := range map[string]func() error{"open": open, "seal": seal} {
				secrets = nil
				err := f()
				failed := fails > 0 && (name == "open" || fails == 1)
				if failed != errors.Is(err, ErrAgree) || (failed && !short) != errors.Is(err, untouched) || errors.Is(err, ErrOpen) || (!failed && err != nil) {
					t.Errorf("%s, agreement %d fails, short %v: %v", name, fails, short, err)
				}
				for i, s := range secrets {
					if !bytes.Equal(s, make([]byte, len(s))) {
						t.Errorf("%s, agreement %d fails, short %v: secret %d is still in memory", name, fails, short, i+1)
					}
				}
			}
		}
	}
}

// Both agreements get the context of the call, and every length that is allowed goes through.
func TestTheContextAndTheLengthsOfAProvenKey(t *testing.T) {
	type mark struct{}
	ctx, p, asked := context.WithValue(t.Context(), mark{}, 1), newParts(t), 0
	k := p.private(t, func(ctx context.Context, peer *ecdh.PublicKey) ([]byte, error) {
		if asked++; ctx.Value(mark{}) != 1 {
			t.Error("an agreement got another context")
		}
		return p.card.ECDH(peer)
	})
	for _, n := range []int{1, 32, MaxKeySize} {
		key := bytes.Repeat([]byte{0x5a}, n)
		enc, sealed, err := k.SealTo(ctx, k.Public(), binding, key)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := k.OpenFrom(ctx, k.Public(), binding, enc, sealed); err != nil || !bytes.Equal(got, key) {
			t.Errorf("%d octets: %d, %v", n, len(got), err)
		}
	}
	if asked != 9 {
		t.Errorf("%d agreements, not 9", asked)
	}
}

// What docs/proven.md tells a maker to do at its start: with the wrong card SealTo gives no error, and a key for itself does not open.
func TestAMakerSeesItsWrongCardWithAKeyForItself(t *testing.T) {
	p, own := newParts(t), newParts(t).private(t, nil)
	k, err := NewPrivate(p.seed, p.card.PublicKey(), Software(newParts(t).card))
	if err != nil {
		t.Fatal(err)
	}
	for name, to := range map[string]*Private{"for another pair": own, "for itself": k} {
		enc, sealed, err := k.SealTo(t.Context(), to.Public(), binding, dataKey)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := to.OpenFrom(t.Context(), k.Public(), binding, enc, sealed); !errors.Is(err, ErrOpen) || got != nil {
			t.Errorf("%s: %x, %v", name, got, err)
		}
	}
}
