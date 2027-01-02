package yubikey

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"

	"atoom.id/key/pivattest"
	"atoom.id/key/usbccid"
	"atoom.id/key/usbccid/ccid"
	"atoom.id/key/yubikey/internal/piv"
)

// Looking at a card. A CardHandle is not the driver of the key port: it has no purposes and no PIN, and no method of it changes the card
// or spends a try. What it sends: SELECT of PIV, GET SERIAL, GET VERSION, GET METADATA of the PIN, the PUK and the key slots, GET DATA of
// the attestation certificate, ATTEST and GET RESPONSE.

// Slot is the key reference of a slot that holds a key pair of a user: 0x9A, 0x9C, 0x9D, 0x9E, or 0x82 to 0x95. The attestation slot f9
// is none.
type Slot byte

// String is the slot as two hexadecimal digits, as a declaration of purposes names it.
func (s Slot) String() string { return fmt.Sprintf("%02x", byte(s)) }

// Answer is what the card says when it is asked whether a slot holds a key.
type Answer uint8

// The answers. The zero value is AnswerUnclear: a slot that was not read is never "empty".
const (
	AnswerUnclear Answer = iota // the card did not say: it refused the question, or its answer could not be read
	AnswerNo                    // the card says that the slot holds no key (6A88 or 6A82)
	AnswerYes                   // the card describes a key
)

// String is "yes", "no" or "unclear".
func (a Answer) String() string {
	switch a {
	case AnswerYes:
		return "yes"
	case AnswerNo:
		return "no"
	}
	return "unclear"
}

// SlotSeen is what the card says of one key slot.
type SlotSeen struct {
	Slot Slot
	Key  Answer
	// Kind is the algorithm of the key as the card numbers it (GET METADATA, tag 01): 0x11 P-256, 0x14 P-384, 0x07 RSA-2048, 0x05
	// RSA-3072, 0x16 RSA-4096, 0x06 RSA-1024, 0xE0 Ed25519, 0xE1 X25519. 0 unless Key is AnswerYes.
	Kind byte
	// Public is SHA-256 of the public key as the card sent it (what is inside tag 04 of GET METADATA), when PublicGiven is set.
	Public      [32]byte
	PublicGiven bool
}

// CardList is the keys of a card as one look found them: the serial and all 24 key slots. Two lists are compared with ==.
type CardList struct {
	Serial uint32
	Slots  [24]SlotSeen // 9a, 9c, 9d, 9e, then 82 to 95
}

// Tries is the counter of the PIN or the PUK. Total and Left are 0 unless Known is set.
type Tries struct {
	Total, Left int
	Known       bool
}

// CardLook is a card as one call of Look found it. It is what the card says: nothing of it is verified. For proof of a key, check what
// ReadAttestation gives against F9Certificate and the vendor's certificates (key/pivattest).
type CardLook struct {
	List     CardList
	Firmware pivattest.Version // reported and not refused: Look has no firmware floor
	// F9Certificate is the card's attestation certificate (slot f9), as the card holds it. When it is nil, F9Absent says that the card
	// has none; nil without F9Absent is unclear: the card did not say, or what it holds could not be read.
	F9Certificate      []byte
	F9Absent           bool
	PINTries, PUKTries Tries
	// PublicKeys holds the public keys that can be shown, each as a DER SubjectPublicKeyInfo: P-256, P-384, RSA, Ed25519 and X25519. A
	// slot with AnswerYes and no entry holds a key that cannot be shown.
	PublicKeys map[Slot][]byte
}

// CardHandleOptions name the one card of a CardHandle: its serial, its USB port, or both.
type CardHandleOptions struct {
	// Serial is the serial of the card. Zero: the card in PortPath, whatever its serial; the handle then keeps to the serial that it
	// read.
	Serial uint32
	// PortPath is the physical USB port of the card, as sysfs names it (for example "1-2.4"). With a port, no other device is opened.
	// Empty: Serial is required, and the handle looks for it among the cards that nobody holds: each of them is claimed, powered on, and
	// gets SELECT of PIV and GET SERIAL, and nothing else, until the card is found.
	PortPath string
}

// The errors of a CardHandle, besides ErrNoCard (no card with that serial, or none in that port) and ErrCardGone (the card cannot be
// reached: it was pulled out, the transport failed, or the handle is closed).
var (
	// ErrCardNotNamed is options with no serial and no port path.
	ErrCardNotNamed = errors.New("yubikey: name the card by its serial, its port path or both")
	// ErrNoPIV is a card in the named port that refused to select the PIV application: it has none, or it is switched off.
	ErrNoPIV = errors.New("yubikey: the card has no PIV application")
	// ErrInterfaceBusy is a search that did not find the card while another holder had a CCID interface: a driver, another handle,
	// pcscd or scdaemon.
	ErrInterfaceBusy = errInterfaceBusy
	// ErrNotKeySlot is a Slot that is no key slot. Nothing was sent.
	ErrNotKeySlot = errors.New("yubikey: not a key slot")
	// ErrNoAttestation is a key slot of which the card made no attestation: it holds no key, an imported one, or the card cannot attest.
	ErrNoAttestation = errors.New("yubikey: the card made no attestation of the slot")
)

var errHandleClosed = errors.New("the handle is closed")

// CardHandle looks at one card. It holds the card's CCID interface from OpenCard to Close. It is safe for use by several goroutines; one
// call at a time reaches the card. A handle whose card was lost looks for the same serial again at its next call.
type CardHandle struct {
	d      deps
	serial uint32
	port   string
	token  chan struct{} // one: who holds it may touch sess and closed
	sess   *session
	closed bool
}

// OpenCard finds one card and claims its CCID interface. It needs no PIN, and it serves a card that New would refuse: one with no
// attestation certificate, with old firmware, or with keys of any kind. The card needs the GET SERIAL command (firmware 5).
func OpenCard(ctx context.Context, o CardHandleOptions) (*CardHandle, error) {
	return openCard(ctx, o, deps{})
}

func openCard(ctx context.Context, o CardHandleOptions, d deps) (*CardHandle, error) {
	if o.Serial == 0 && o.PortPath == "" {
		return nil, ErrCardNotNamed
	}
	if d.bus == nil {
		d.bus = hostBus{}
	}
	h := &CardHandle{d: d, serial: o.Serial, port: o.PortPath, token: make(chan struct{}, 1)}
	if err := h.find(ctx); err != nil {
		return nil, err
	}
	return h, nil
}

// contextBus is a bus that opens no candidate once the caller's context has ended.
type contextBus struct {
	bus
	ctx context.Context
}

func (b contextBus) open(c usbccid.Candidate) (usbccid.Port, error) {
	if err := b.ctx.Err(); err != nil {
		return nil, err
	}
	return b.bus.open(c)
}

// find opens the session of the handle. The caller holds the token, or the handle is not shared yet.
func (h *CardHandle) find(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sess, err := find(contextBus{h.d.bus, ctx}, h.serial, h.port, DefaultExchangeTimeout,
		ccid.Options{Clock: h.d.clock, TransferTimeout: h.d.transfer})
	if err != nil {
		if ended := ctx.Err(); ended != nil {
			return ended
		}
		var se *piv.StatusError
		if h.port != "" && errors.As(err, &se) && se.Command == "SELECT" {
			return fmt.Errorf("%w: %w", ErrNoPIV, se)
		}
		return err
	}
	h.sess, h.serial = sess, sess.serial
	return nil
}

// Close releases the card. It is safe to call twice.
func (h *CardHandle) Close() error {
	h.token <- struct{}{}
	defer func() { <-h.token }()
	h.closed = true
	h.sess.close()
	h.sess = nil
	return nil
}

// enter takes the card for one call, with the caller's context, and finds the card again when it was lost. release gives it back.
func (h *CardHandle) enter(ctx context.Context) (release func(), err error) {
	select {
	case h.token <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	release = func() { <-h.token }
	switch {
	case h.closed:
		err = fmt.Errorf("%w: %w", ErrCardGone, errHandleClosed)
	case ctx.Err() != nil:
		err = ctx.Err()
	case h.sess == nil:
		if err = h.find(ctx); err != nil && ctx.Err() == nil {
			err = fmt.Errorf("%w: %w", ErrCardGone, err)
		}
	}
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// cardSays says that an error is what the card answered to a question, and not a failure to reach the card: a status word, or an answer
// that cannot be read.
func cardSays(err error) bool { return piv.SW(err) != 0 || errors.Is(err, piv.ErrMalformed) }

// failed is a failure to reach the card. A lost session is ended: the next call finds the card again.
func (h *CardHandle) failed(err error) error {
	if lost(err) {
		h.sess.close()
		h.sess = nil
	}
	return fmt.Errorf("%w: %w", ErrCardGone, err)
}

// Look reads the card: its firmware, its attestation certificate, the counters of the PIN and the PUK, and what it says of each of the 24
// key slots. Every call reads the card anew. A question that the card refuses, or answers in a way that cannot be read, is "unclear" or
// "not known" in the result. A card that cannot be reached, or a caller that goes, fails the call, and there is no partial result.
//
// The counters and the slots are read with GET METADATA, which a card knows from firmware 5.3: before that every slot is unclear.
func (h *CardHandle) Look(ctx context.Context) (*CardLook, error) {
	release, err := h.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	card, fw := h.sess.card, h.sess.firmware
	look := &CardLook{
		List:       CardList{Serial: h.sess.serial},
		Firmware:   pivattest.Version{Major: int(fw[0]), Minor: int(fw[1]), Patch: int(fw[2])},
		PublicKeys: map[Slot][]byte{},
	}
	f9, err := card.Certificate(piv.ObjectAttestation, DefaultExchangeTimeout)
	switch {
	case err == nil:
		look.F9Certificate = f9
	case piv.Refused(err, piv.SWNotFound):
		look.F9Absent = true
	case !cardSays(err):
		return nil, h.failed(err)
	}
	for _, c := range []struct {
		ref  byte
		into *Tries
	}{{piv.RefPIN, &look.PINTries}, {piv.RefPUK, &look.PUKTries}} {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		f, err := card.Facts(c.ref, DefaultExchangeTimeout)
		switch {
		case err != nil && !cardSays(err):
			return nil, h.failed(err)
		case err == nil && f.Left != nil:
			*c.into = Tries{Total: *f.Total, Left: *f.Left, Known: true}
		}
	}
	for i, ref := range piv.KeySlots() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		seen := &look.List.Slots[i]
		seen.Slot = Slot(ref)
		f, err := card.Facts(ref, DefaultExchangeTimeout)
		switch {
		case errors.Is(err, piv.ErrNoKey):
			seen.Key = AnswerNo
		case err != nil && !cardSays(err):
			return nil, h.failed(err)
		case err == nil && f.Algorithm != nil:
			seen.Key, seen.Kind = AnswerYes, *f.Algorithm
			if f.Public == nil {
				continue
			}
			seen.Public, seen.PublicGiven = sha256.Sum256(f.Public), true
			if key, ok := piv.PublicKey(seen.Kind, f.Public); ok {
				if spki, err := x509.MarshalPKIXPublicKey(key); err == nil {
					look.PublicKeys[seen.Slot] = spki
				}
			}
		}
	}
	return look, nil
}

// ReadAttestation returns the attestation certificate that the card makes for the key of a slot, DER, signed by the key of the
// certificate that Look gives as F9Certificate. It is not checked here: key/pivattest does that.
func (h *CardHandle) ReadAttestation(ctx context.Context, s Slot) ([]byte, error) {
	if _, err := piv.CertificateObject(byte(s)); err != nil {
		return nil, ErrNotKeySlot
	}
	release, err := h.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	der, err := h.sess.card.Attest(byte(s), DefaultExchangeTimeout)
	switch {
	case piv.SW(err) != 0:
		return nil, fmt.Errorf("%w: %w", ErrNoAttestation, err)
	case errors.Is(err, piv.ErrMalformed):
		return nil, err
	case err != nil:
		return nil, h.failed(err)
	case len(der) == 0:
		return nil, ErrNoAttestation
	}
	return der, nil
}
