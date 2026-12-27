package unseal

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/x509"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/pair"
	"atoom.id/key/purpose"
	"atoom.id/key/yubikey"
)

const cardPurpose = "recovery"

// cardPlace says where the P-384 half is.
type cardPlace struct {
	serial uint32
	slot   byte
}

// cardHalf is the P-384 half on a card.
type cardHalf struct {
	place  cardPlace
	public *ecdh.PublicKey
	agree  pair.Agree
	close  func()
}

// cardOptions declares the one key that this program uses. The card must prove that it made the key itself, with a PIN and a touch for each use; another key
// in the slot is refused. AllowFactoryDefaults stays off and Ensure is never called: this program makes no key and changes nothing on a card.
func cardOptions(place cardPlace) yubikey.Options {
	return yubikey.Options{Serial: place.serial, Purposes: []purpose.Declaration{{
		Name: cardPurpose, Algorithm: purpose.ECDHP384, Operations: []purpose.Operation{purpose.Agree},
		Slot: fmt.Sprintf("%02x", place.slot), PINPolicy: "always", TouchPolicy: "always",
	}}}
}

// openCard finds the card. No PIN is asked for before a file needs the key.
func openCard(ctx context.Context, place cardPlace, u UI) (*cardHalf, error) {
	s, err := yubikey.New(cardOptions(place))
	if err != nil {
		return nil, fmt.Errorf("%w: the card: %w", ErrKeys, err)
	}
	h, err := halfOf(ctx, s, place, u)
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	return h, nil
}

func halfOf(ctx context.Context, s *yubikey.Service, place cardPlace, u UI) (*cardHalf, error) {
	r, err := s.PublicKey(ctx, connect.NewRequest(&keyv1alpha1.PublicKeyRequest{Purpose: cardPurpose}))
	if err != nil {
		return nil, fmt.Errorf("%w: slot %02x of the card: %w", ErrKeys, place.slot, err)
	}
	spki, err := x509.ParsePKIXPublicKey(r.Msg.GetSpkiDer())
	if err != nil {
		return nil, fmt.Errorf("%w: slot %02x of the card: %w", ErrKeys, place.slot, err)
	}
	key, ok := spki.(*ecdsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("%w: slot %02x of the card holds no P-384 key", ErrKeys, place.slot)
	}
	public, err := key.ECDH()
	if err != nil {
		return nil, fmt.Errorf("%w: slot %02x of the card: %w", ErrKeys, place.slot, err)
	}
	agree := func(ctx context.Context, peer *ecdh.PublicKey) ([]byte, error) {
		if err := unlock(ctx, s.Unlocker(), u); err != nil {
			return nil, err
		}
		u.Say("Touch the card.")
		r, err := s.Ecdh(ctx, connect.NewRequest(&keyv1alpha1.EcdhRequest{Purpose: cardPurpose, PeerPublic: peer.Bytes()}))
		if err != nil {
			return nil, fmt.Errorf("the card: %w", err)
		}
		return r.Msg.GetSharedSecret(), nil
	}
	return &cardHalf{place: place, public: public, agree: agree, close: func() { _ = s.Close() }}, nil
}

// unlock asks for the PIN when the driver holds none. A PIN is sent once: a wrong one is never tried again by itself.
func unlock(ctx context.Context, k yubikey.Unlocker, u UI) error {
	st, err := k.Status(ctx)
	if err != nil {
		return fmt.Errorf("the card: %w", err)
	}
	if !st.Locked {
		return nil
	}
	question := "PIN of the card"
	if st.TriesKnown {
		question = fmt.Sprintf("PIN of the card (%d tries left)", st.TriesLeft)
	}
	pin, err := u.Secret(question)
	if err != nil {
		return err
	}
	b := []byte(pin)
	defer clear(b)
	err = k.Unlock(ctx, b, yubikey.PINHoldSession)
	if errors.Is(err, yubikey.ErrCardWrongSecret) {
		return errors.New("the card refused the PIN, and one try is spent")
	}
	if err != nil {
		return fmt.Errorf("the card: %w", err)
	}
	return nil
}
