package yubikey

import (
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	cardv1alpha1 "atoom.id/key/gen/atoom/key/card/v1alpha1"
	"atoom.id/key/yubikey/internal/piv"
)

// notReported is the word for what the card does not say.
const notReported = "not_reported"

// The names of the algorithms, as GET METADATA numbers them (the vendor's page, and the list of its library for the last two).
var algorithmWords = map[byte]string{
	0x03: "3DES", piv.AlgAES128: "AES-128", piv.AlgAES192: "AES-192", piv.AlgAES256: "AES-256",
	0x06: "RSA-1024", 0x07: "RSA-2048", 0x05: "RSA-3072", 0x16: "RSA-4096",
	piv.AlgECCP256: "P-256", piv.AlgECCP384: "P-384", 0xE0: "Ed25519", 0xE1: "X25519",
}

func word(v *byte, words map[byte]string) string {
	if v == nil {
		return notReported
	}
	if w, ok := words[*v]; ok {
		return w
	}
	return fmt.Sprintf("unknown_%02x", *v)
}

func pinWord(v *byte) string {
	return word(v, map[byte]string{0: "default", piv.PINNever: "never", piv.PINOnce: "once", piv.PINAlways: "always"})
}

func touchWord(v *byte) string {
	return word(v, map[byte]string{0: "default", piv.TouchNever: "never", piv.TouchAlways: "always", piv.TouchCached: "cached"})
}

func originWord(v *byte) string {
	return word(v, map[byte]string{piv.OriginGenerated: "generated", piv.OriginImported: "imported"})
}

func answer(v *bool) cardv1alpha1.Answer {
	switch {
	case v == nil:
		return cardv1alpha1.Answer_ANSWER_NOT_REPORTED
	case *v:
		return cardv1alpha1.Answer_ANSWER_YES
	}
	return cardv1alpha1.Answer_ANSWER_NO
}

// spkiOf is the public key of a slot on P-256 or P-384 as SubjectPublicKeyInfo; nil for another key, or one the card does not give.
func spkiOf(f piv.Facts) []byte {
	if f.Algorithm == nil || (*f.Algorithm != piv.AlgECCP256 && *f.Algorithm != piv.AlgECCP384) {
		return nil
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(curveOf(*f.Algorithm), f.Point)
	if err != nil {
		return nil
	}
	spki, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil
	}
	return spki
}

// Describe reads the state of the card: GET METADATA of the PIN, the PUK, the management key and the 24 key slots, and an empty VERIFY
// when the card does not state the tries of the PIN. None of them carries a secret or spends a try. The serial and the firmware are what
// the card said when the session began.
func (c cardService) Describe(ctx context.Context, _ *connect.Request[cardv1alpha1.DescribeRequest]) (*connect.Response[cardv1alpha1.DescribeResponse], error) {
	const verb = "Describe"
	if cerr := c.allow(ctx, CardCall{Verb: verb}); cerr != nil {
		return nil, cerr
	}
	sess, release, cerr := c.take(ctx, verb)
	if cerr != nil {
		return nil, cerr
	}
	defer release()
	res := &cardv1alpha1.DescribeResponse{Serial: sess.serial,
		Firmware: fmt.Sprintf("%d.%d.%d", sess.firmware[0], sess.firmware[1], sess.firmware[2])}
	// facts is GET METADATA, where a status word that refuses it is "not reported" and no failure of the call.
	facts := func(ref byte) (piv.Facts, error) {
		f, err := sess.card.Facts(ref, c.s.budget)
		if err != nil && piv.SW(err) != 0 {
			return piv.Facts{}, nil
		}
		return f, err
	}
	for _, ref := range []byte{piv.RefPIN, piv.RefPUK} {
		f, err := facts(ref)
		if err != nil {
			return nil, c.failed(ctx, verb, err, notSent())
		}
		st := &cardv1alpha1.SecretState{Factory: answer(f.Default), TriesLeft: count(f.Left), TriesTotal: count(f.Total)}
		if ref == piv.RefPUK {
			res.Puk = st
			continue
		}
		if st.TriesLeft == nil {
			n, err := c.tries(sess, ref)
			if err != nil {
				return nil, c.failed(ctx, verb, err, notSent())
			}
			if n >= 0 {
				st.TriesLeft = count(&n)
			}
		}
		res.Pin = st
	}
	f, err := facts(piv.RefManagementKey)
	if err != nil {
		return nil, c.failed(ctx, verb, err, notSent())
	}
	res.ManagementKey = &cardv1alpha1.ManagementKeyState{Factory: answer(f.Default), Algorithm: word(f.Algorithm, algorithmWords)}
	var touch *bool
	if f.Touch != nil && *f.Touch <= piv.TouchCached {
		// 0 is the default, which the vendor's page gives as "never" for the management key. A value that no page names is not reported.
		t := *f.Touch == piv.TouchAlways || *f.Touch == piv.TouchCached
		touch = &t
	}
	res.ManagementKey.Touch = answer(touch)
	for _, slot := range piv.KeySlots() {
		st := &cardv1alpha1.SlotState{Slot: fmt.Sprintf("%02x", slot)}
		for _, e := range c.s.plan {
			if e.slot == slot {
				st.Purpose = e.purpose
				_, st.Served = c.s.keys[e.purpose]
			}
		}
		res.Slots = append(res.Slots, st)
		f, err := sess.card.Facts(slot, c.s.budget)
		switch {
		case errors.Is(err, piv.ErrNoKey):
			st.Key = cardv1alpha1.Answer_ANSWER_NO
			continue
		case err != nil && piv.SW(err) != 0:
			st.Key = cardv1alpha1.Answer_ANSWER_NOT_REPORTED
			continue
		case err != nil:
			return nil, c.failed(ctx, verb, err, notSent())
		}
		st.Key = cardv1alpha1.Answer_ANSWER_YES
		st.Algorithm, st.Origin = word(f.Algorithm, algorithmWords), originWord(f.Origin)
		st.PinPolicy, st.TouchPolicy = pinWord(f.PIN), touchWord(f.Touch)
		st.SpkiDer = spkiOf(f)
	}
	return connect.NewResponse(res), nil
}

func count(n *int) *int32 {
	if n == nil {
		return nil
	}
	v := int32(min(*n, 255)) //nolint:gosec // a counter is one octet
	return &v
}
