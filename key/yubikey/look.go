package yubikey

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"

	"atoom.id/key/pivattest"
	"atoom.id/key/usbccid/ccid"
	"atoom.id/key/yubikey/internal/piv"
)

// Looking at a card. A CardHandle is not the driver of the key port: it has no purposes and no PIN, and no method of it changes the card
// or spends a try. What it sends: SELECT of PIV, GET SERIAL, GET VERSION, GET METADATA of the PIN, the PUK and the key slots (from firmware
// 5.3), GET DATA of the attestation certificate, ATTEST and GET RESPONSE.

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
	AnswerNo                    // the card says that the slot holds no key (6A88; another word, 6A82 too, is unclear)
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

// Clear says that the list has a serial and that every slot of it is clear: the card said of each whether it holds a key. Equality alone is
// not enough to say that a card holds what it held: two lists with unclear slots compare equal although nothing was seen. A caller that
// compares two lists asks Clear of them first. Even then, a key of which the card gave no public key is told apart by its kind alone, and
// the policies of the keys, their origin, their certificates and the attestation certificate (f9) are not compared.
func (l CardList) Clear() bool {
	for _, s := range l.Slots {
		if s.Key == AnswerUnclear {
			return false
		}
	}
	return l.Serial != 0
}

// Tries is the counter of the PIN or the PUK. Total and Left are 0 unless Known is set.
type Tries struct {
	Total, Left int
	Known       bool
}

// CardLook is a card as one call of Look found it. It is what the card says: nothing of it is verified. For evidence of a key, check what
// ReadAttestation gives against F9Certificate and the vendor's certificates (key/pivattest), and compare the slot, the serial and the public
// key of the evidence with the look. Even then it does not prove that the card in the port holds the key: only a fresh signature does.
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
	// read. A card that gives the serial 0 is refused.
	Serial uint32
	// PortPath is the physical USB port of the card, as sysfs names it (for example "1-2.4"). With a port, no other device is opened.
	// Empty: Serial is required, and the handle looks for it among the cards that nobody holds: each of them is claimed, powered on, and
	// gets SELECT of PIV and GET SERIAL, and nothing else, until the card is found. A card in the named port with another serial gets
	// the same two commands. A handle that lost its session searches again, and the cards it passes get them again.
	PortPath string
}

// The errors of a CardHandle, besides ErrNoCard (no card with that serial, or none in that port) and ErrCardGone (the card cannot be
// reached: it was pulled out, the transport failed, or the handle is closed).
var (
	// ErrCardNotNamed is options with no serial and no port path.
	ErrCardNotNamed = errors.New("yubikey: name the card by its serial, its port path or both")
	// ErrNoPIV is a card in the named port that answered SELECT of the PIV application with 6A82, 6999, 6D00 or 6B00: it has none, or it
	// is switched off.
	ErrNoPIV = errors.New("yubikey: the card has no PIV application")
	// ErrInterfaceBusy is a search that did not find the card while another holder had a CCID interface: a driver, another handle,
	// pcscd or scdaemon.
	ErrInterfaceBusy = errInterfaceBusy
	// ErrNotKeySlot is a Slot that is no key slot. Nothing was sent.
	ErrNotKeySlot = errors.New("yubikey: not a key slot")
	// ErrNoAttestation is a key slot of which the card made no attestation. The error says the status word that the card answered, when
	// it answered one; why the card made none is not known. It does not show that the key was imported.
	ErrNoAttestation = errors.New("yubikey: the card made no attestation of the slot")
	// ErrUnreadableAnswer is an answer of the card that cannot be read.
	ErrUnreadableAnswer = errors.New("yubikey: the card's answer cannot be read")
	// ErrNoSerial is a card that gives the serial 0: a handle could not tell it from another.
	ErrNoSerial = errors.New("yubikey: the card gives no serial")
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
// attestation certificate, with old firmware, or with keys of any kind. The card needs the GET SERIAL command (firmware 5.0.3).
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

// find opens the session of the handle. The caller holds the token, or the handle is not shared yet.
func (h *CardHandle) find(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sess, err := find(ctx, h.d.bus, h.serial, h.port, DefaultExchangeTimeout,
		ccid.Options{Clock: h.d.clock, TransferTimeout: h.d.transfer})
	if err != nil {
		if ended := ctx.Err(); ended != nil {
			return ended
		}
		var se *piv.StatusError
		if h.port != "" && errors.As(err, &se) && se.Command == "SELECT" && noPIV(se) {
			return fmt.Errorf("%w: %w", ErrNoPIV, se)
		}
		return err
	}
	if sess.serial == 0 {
		sess.close()
		return ErrNoSerial // a handle that took it would take any card at its next search
	}
	h.sess, h.serial = sess, sess.serial
	return nil
}

// noPIV says that the card answered SELECT as a card that has no PIV application to select.
func noPIV(err error) bool {
	for _, sw := range []uint16{piv.SWNotFound, 0x6999, piv.SWUnknownINS, 0x6B00} {
		if piv.Refused(err, sw) {
			return true
		}
	}
	return false
}

// Close releases the card. It is safe to call twice.
func (h *CardHandle) Close() error {
	if h.token == nil {
		return nil // the zero handle holds no card
	}
	h.token <- struct{}{}
	defer func() { <-h.token }()
	h.closed = true
	h.sess.close()
	h.sess = nil
	return nil
}

// enter takes the card for one call, with the caller's context, and finds the card again when it was lost. release gives it back.
func (h *CardHandle) enter(ctx context.Context) (release func(), err error) {
	if h.token == nil {
		return nil, fmt.Errorf("%w: %w", ErrCardGone, errHandleClosed)
	}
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
	h.sess.guard.ctx = ctx // before each APDU of this call; a stop ends the session (failed)
	return release, nil
}

// cardSays says that an error is what the card answered to a question, and not a failure to reach the card: a status word, or an answer
// that cannot be read.
func cardSays(err error) bool { return piv.SW(err) != 0 || errors.Is(err, piv.ErrMalformed) }

// failed is a failure to reach the card, or a card that does not answer as it did. The session is ended, whatever the error: the next call
// finds the card again, powers it on and selects PIV.
func (h *CardHandle) failed(err error) error {
	h.sess.close()
	h.sess = nil
	var gone *callerGone
	if errors.As(err, &gone) {
		return gone.err
	}
	return fmt.Errorf("%w: %w", ErrCardGone, err)
}

// Look reads the card: its firmware, its attestation certificate, the counters of the PIN and the PUK, and what it says of each of the 24
// key slots. Every call reads the card anew. A question that the card refuses, or answers in a way that cannot be read, is "unclear" or
// "not known" in the result. A card that cannot be reached, or a caller that goes, fails the call, and there is no partial result.
//
// After the last slot the card is asked for its serial once more, and the call fails when the answer is not the serial of the session.
//
// The counters and the slots are read with GET METADATA, which a card knows from firmware 5.3. Before that it is not sent: every slot is
// unclear and no count of tries is known.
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
	for i, ref := range piv.KeySlots() {
		look.List.Slots[i].Slot = Slot(ref)
	}
	if atLeast(look.Firmware, metadataFirmware) {
		if err := h.readMetadata(look); err != nil {
			return nil, err
		}
	}
	// The same card, with PIV still selected: otherwise what was read is not to be believed.
	switch got, err := card.Serial(DefaultExchangeTimeout); {
	case err != nil:
		return nil, h.failed(err)
	case got != look.List.Serial:
		return nil, h.failed(errors.New("the card gave another serial after the look"))
	}
	return look, nil
}

// metadataFirmware is the first firmware that knows GET METADATA. An older card is not asked: whatever word it answers says nothing of a
// slot.
var metadataFirmware = pivattest.Version{Major: 5, Minor: 3, Patch: 0}

// readMetadata fills in what GET METADATA says of the PIN, the PUK and the key slots. The caller holds the card.
func (h *CardHandle) readMetadata(look *CardLook) error {
	card := h.sess.card
	for _, c := range []struct {
		ref  byte
		into *Tries
	}{{piv.RefPIN, &look.PINTries}, {piv.RefPUK, &look.PUKTries}} {
		f, err := card.Facts(c.ref, DefaultExchangeTimeout)
		switch {
		case err != nil && !cardSays(err):
			return h.failed(err)
		case err == nil && f.Left != nil && *f.Total > 0 && *f.Left <= *f.Total:
			*c.into = Tries{Total: *f.Total, Left: *f.Left, Known: true}
		}
	}
	for i, ref := range piv.KeySlots() {
		seen := &look.List.Slots[i]
		f, err := card.Facts(ref, DefaultExchangeTimeout)
		switch {
		case errors.Is(err, piv.ErrNoKey):
			if f.NoKeyWord == piv.SWNoReference { // measured; 6A82 is not
				seen.Key = AnswerNo
			}
		case err != nil && !cardSays(err):
			return h.failed(err)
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
	return nil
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
	case piv.Declined(err):
		return nil, fmt.Errorf("%w: %w", ErrNoAttestation, err)
	case errors.Is(err, piv.ErrMalformed), piv.BrokenOff(err):
		return nil, fmt.Errorf("%w: %w", ErrUnreadableAnswer, err)
	case err != nil:
		if piv.SW(err) != 0 {
			return nil, fmt.Errorf("yubikey: the card did not make the attestation: %w", err) // a passing fault of the card
		}
		return nil, h.failed(err)
	case len(der) == 0:
		return nil, fmt.Errorf("%w: the card answered 9000 with nothing", ErrNoAttestation)
	}
	return der, nil
}
