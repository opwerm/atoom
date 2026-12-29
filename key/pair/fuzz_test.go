package pair

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"errors"
	"testing"
)

// FuzzOpen gives Open what a hostile store could hold. Whatever comes: no panic, one kind of error, and no agreement before the lengths are right. What
// opens is one of the vectors, unchanged: nobody finds another sealed key of a pair by changing octets.
func FuzzOpen(f *testing.F) {
	v, card := readVectors(f)
	asked := false
	agree := Software(card)
	k, err := NewPrivate(v.Seed, card.PublicKey(), func(ctx context.Context, peer *ecdh.PublicKey) ([]byte, error) {
		asked = true
		return agree(ctx, peer)
	})
	if err != nil {
		f.Fatal(err)
	}
	for _, c := range append(v.Opens, v.Refused...) {
		f.Add([]byte(c.Binding), []byte(c.Encapsulated), []byte(c.Sealed))
	}
	good := v.Opens[0]
	f.Add([]byte{}, []byte(good.Encapsulated), []byte(good.Sealed))
	f.Add([]byte(good.Binding), []byte{}, []byte{})
	f.Add([]byte(good.Binding), []byte(good.Encapsulated[:EncapsulatedSize-1]), []byte(good.Sealed))
	f.Add([]byte(good.Binding), []byte(good.Encapsulated), []byte(good.Sealed[:Overhead]))

	f.Fuzz(func(t *testing.T, binding, encapsulated, sealed []byte) {
		asked = false
		key, err := k.Open(context.Background(), binding, encapsulated, sealed)
		possible := len(binding) > 0 && len(encapsulated) == EncapsulatedSize && len(sealed) > Overhead && len(sealed) <= MaxKeySize+Overhead
		if asked && !possible {
			t.Fatal("an agreement was asked for before the lengths were right")
		}
		if err != nil {
			want := ErrOpen
			if len(binding) == 0 {
				want = ErrSize
			}
			if !errors.Is(err, want) || key != nil {
				t.Fatalf("%x, %v", key, err)
			}
			return
		}
		for _, c := range v.Opens {
			if bytes.Equal(binding, c.Binding) && bytes.Equal(encapsulated, c.Encapsulated) && bytes.Equal(sealed, c.Sealed) && bytes.Equal(key, c.Key) {
				return
			}
		}
		t.Fatalf("something opened that nobody sealed: %x %x %x", binding, encapsulated, sealed)
	})
}

// FuzzOpenFrom is FuzzOpen for the proven form, where the maker is the one of the first vector.
func FuzzOpenFrom(f *testing.F) {
	pairs, opens, refused := readProvenVectors(f)
	good := opens[0]
	card, asked := pairs[good.Recipient].card(f), false
	agree := Software(card)
	k, err := NewPrivate(pairs[good.Recipient].Seed, card.PublicKey(), func(ctx context.Context, peer *ecdh.PublicKey) ([]byte, error) {
		asked = true
		return agree(ctx, peer)
	})
	if err != nil {
		f.Fatal(err)
	}
	maker, err := ParsePublic(pairs[good.Maker].Public)
	if err != nil {
		f.Fatal(err)
	}
	for _, c := range append(opens, refused...) {
		f.Add([]byte(c.Binding), []byte(c.Encapsulated), []byte(c.Sealed))
	}
	f.Add([]byte{}, []byte(good.Encapsulated), []byte(good.Sealed))
	f.Add([]byte(good.Binding), []byte{}, []byte{})
	f.Add([]byte(good.Binding), []byte(good.Encapsulated[:EncapsulatedSize-1]), []byte(good.Sealed))
	f.Add([]byte(good.Binding), []byte(good.Encapsulated), []byte(good.Sealed[:Overhead]))

	f.Fuzz(func(t *testing.T, binding, encapsulated, sealed []byte) {
		asked = false
		key, err := k.OpenFrom(context.Background(), maker, binding, encapsulated, sealed)
		possible := len(binding) > 0 && len(encapsulated) == EncapsulatedSize && len(sealed) > Overhead && len(sealed) <= MaxKeySize+Overhead
		if asked && !possible {
			t.Fatal("an agreement was asked for before the lengths were right")
		}
		if err != nil {
			want := ErrOpen
			if len(binding) == 0 {
				want = ErrSize
			}
			if !errors.Is(err, want) || key != nil {
				t.Fatalf("%x, %v", key, err)
			}
			return
		}
		if !bytes.Equal(binding, good.Binding) || !bytes.Equal(encapsulated, good.Encapsulated) || !bytes.Equal(sealed, good.Sealed) || !bytes.Equal(key, good.Key) {
			t.Fatalf("something opened that the maker did not seal: %x %x %x", binding, encapsulated, sealed)
		}
	})
}
