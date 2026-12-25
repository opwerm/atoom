package yubikey

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	cardv1alpha1 "atoom.id/key/gen/atoom/key/card/v1alpha1"
	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/purpose"
	"atoom.id/key/usbccid"
	"atoom.id/key/usbccid/usbccidtest"
)

// The world of the tests of the card service: a card that is pulled out at a chosen moment, a card that answers one command with a word
// of the test's, and the values of the tests, all made up.

const (
	factoryPUK = "12345678"
	testPIN    = "7391-pin"
	testPUK    = "8264-puk"
)

// hostKey and otherKey are management keys as a host makes them.
var (
	hostKey  = []byte("host-made management key")
	otherKey = []byte("another management key..")
)

// cutter pulls the card out at one command APDU: right before it reaches the card, or right after the card has carried it out and
// before its answer is read. It counts the APDUs from the moment it is armed. A card that comes back is a new port.
type cutter struct {
	mu     sync.Mutex
	armed  bool
	at     int // the APDU, from 0
	after  bool
	seen   []byte // the INS of the APDUs since it was armed
	pulled bool
}

func (c *cutter) arm(at int, after bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armed, c.at, c.after, c.seen, c.pulled = true, at, after, nil, false
}

func (c *cutter) disarm() (seen []byte, pulled bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armed = false
	return c.seen, c.pulled
}

// cutPort is the port of a card that a cutter pulls out.
type cutPort struct {
	usbccid.Port
	cut  *cutter
	gone bool
}

func (p *cutPort) BulkOut(ep uint8, data []byte, timeout time.Duration) (int, error) {
	if p.gone {
		return 0, usbccid.ErrGone
	}
	const xfrBlock, header = 0x6F, 10
	if len(data) >= header+2 && data[0] == xfrBlock {
		p.cut.mu.Lock()
		hit := p.cut.armed && len(p.cut.seen) == p.cut.at
		after := p.cut.after
		if p.cut.armed {
			p.cut.seen = append(p.cut.seen, data[header+1])
		}
		if hit {
			p.cut.pulled, p.gone = true, true
		}
		p.cut.mu.Unlock()
		if hit && !after {
			return 0, usbccid.ErrGone
		}
	}
	return p.Port.BulkOut(ep, data, timeout)
}

func (p *cutPort) BulkIn(ep uint8, buf []byte, timeout time.Duration) (int, error) {
	if p.gone {
		return 0, usbccid.ErrGone
	}
	return p.Port.BulkIn(ep, buf, timeout)
}

// wordCard answers one instruction with a word of the test's: instead of the card's answer (the card carries the command out, or not).
type wordCard struct {
	*pivtest.Card
	ins   byte
	sw    uint16
	carry bool
	on    bool
}

func (c *wordCard) Exchange(apdu []byte) ([]byte, time.Duration) {
	if !c.on || len(apdu) < 2 || apdu[1] != c.ins {
		return c.Card.Exchange(apdu)
	}
	var wait time.Duration
	if c.carry {
		_, wait = c.Card.Exchange(apdu)
	}
	return binary.BigEndian.AppendUint16(nil, c.sw), wait
}

// addWordCard puts a card on the bus behind a wordCard, off until the test turns it on.
func (w *world) addWordCard(o pivtest.Options, ins byte, sw uint16, carry bool) (*fakeCard, *wordCard) {
	w.t.Helper()
	fc := w.addCard(o, attestAs{})
	wc := &wordCard{Card: fc.card, ins: ins, sw: sw, carry: carry}
	fc.dev = usbccidtest.NewDevice(w.clock, wc, usbccidtest.Spec{VendorID: VendorYubico, ProductID: productYubiKey5})
	return fc, wc
}

func allowAll(context.Context, CardCall) error { return nil }

// cardOptions declares one purpose, root, in slot 9c with PIN always and touch always, and turns the card service on.
func cardOptions() Options {
	return Options{Purposes: []purpose.Declaration{decl("root", ES384, "9c", "always", "always")}, Card: &CardOptions{Allow: allowAll}}
}

func (r running) changePin(current, next string, last bool) error {
	_, err := r.card.ChangePin(context.Background(), connect.NewRequest(&cardv1alpha1.ChangePinRequest{
		CurrentPin: []byte(current), NewPin: []byte(next), AllowLastTry: last}))
	return err
}

func (r running) changePuk(current, next string, last bool) error {
	_, err := r.card.ChangePuk(context.Background(), connect.NewRequest(&cardv1alpha1.ChangePukRequest{
		CurrentPuk: []byte(current), NewPuk: []byte(next), AllowLastTry: last}))
	return err
}

func (r running) unblockPin(puk, next string, last bool) error {
	_, err := r.card.UnblockPin(context.Background(), connect.NewRequest(&cardv1alpha1.UnblockPinRequest{
		Puk: []byte(puk), NewPin: []byte(next), AllowLastTry: last}))
	return err
}

func (r running) setManagementKey(current, next []byte) error {
	_, err := r.card.SetManagementKey(context.Background(), connect.NewRequest(&cardv1alpha1.SetManagementKeyRequest{
		CurrentKey: bytes.Clone(current), NewKey: bytes.Clone(next)}))
	return err
}

func (r running) checkManagementKey(key []byte) (*cardv1alpha1.CheckManagementKeyResponse, error) {
	res, err := r.card.CheckManagementKey(context.Background(), connect.NewRequest(&cardv1alpha1.CheckManagementKeyRequest{Key: bytes.Clone(key)}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func (r running) makeKey(name string, key []byte) (*cardv1alpha1.MakeKeyResponse, error) {
	res, err := r.card.MakeKey(context.Background(), connect.NewRequest(&cardv1alpha1.MakeKeyRequest{Purpose: name, ManagementKey: bytes.Clone(key)}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func (r running) deleteKey(slot string, spki, key []byte) error {
	_, err := r.card.DeleteKey(context.Background(), connect.NewRequest(&cardv1alpha1.DeleteKeyRequest{
		Slot: slot, ExpectedSpkiDer: spki, ManagementKey: bytes.Clone(key)}))
	return err
}

func (r running) writeCertificate(m *cardv1alpha1.WriteCertificateRequest) error {
	_, err := r.card.WriteCertificate(context.Background(), connect.NewRequest(m))
	return err
}

func (r running) readCertificate(slot string) ([]byte, error) {
	res, err := r.card.ReadCertificate(context.Background(), connect.NewRequest(&cardv1alpha1.ReadCertificateRequest{Slot: slot}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetCertificate(), nil
}

func (r running) describe(t *testing.T) *cardv1alpha1.DescribeResponse {
	t.Helper()
	res, err := r.card.Describe(context.Background(), connect.NewRequest(&cardv1alpha1.DescribeRequest{}))
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	return res.Msg
}

// slotState is one slot of a description.
func slotState(t *testing.T, d *cardv1alpha1.DescribeResponse, slot string) *cardv1alpha1.SlotState {
	t.Helper()
	for _, s := range d.GetSlots() {
		if s.GetSlot() == slot {
			return s
		}
	}
	t.Fatalf("slot %s is not described", slot)
	return nil
}

// outcomeOf is the CardOutcome of a refusal, or nil.
func outcomeOf(err error) *cardv1alpha1.CardOutcome {
	var cerr *connect.Error
	if !errors.As(err, &cerr) {
		return nil
	}
	for _, d := range cerr.Details() {
		if v, derr := d.Value(); derr == nil {
			if out, ok := v.(*cardv1alpha1.CardOutcome); ok {
				return out
			}
		}
	}
	return nil
}

const (
	sentNothing = cardv1alpha1.CardChange_CARD_CHANGE_NOT_SENT
	wasAnswered = cardv1alpha1.CardChange_CARD_CHANGE_ANSWERED
	isUnknown   = cardv1alpha1.CardChange_CARD_CHANGE_UNKNOWN
)

// wantOutcome fails the test unless err is a refusal with the code, the reason and the outcome.
func wantOutcome(t *testing.T, what string, err error, code connect.Code, reason string, change cardv1alpha1.CardChange, parts ...cardv1alpha1.CardPart) *cardv1alpha1.CardOutcome {
	t.Helper()
	wantRefusal(t, what, err, code, reason)
	out := outcomeOf(err)
	if out == nil || out.GetChange() != change || !slices.Equal(out.GetParts(), parts) {
		t.Fatalf("%s: outcome %v, want %v with %v", what, out, change, parts)
	}
	return out
}

// countINS is how many commands with the instruction the card received.
func countINS(c *pivtest.Card, ins byte) int {
	n := 0
	for _, e := range c.Log() {
		if e.INS == ins {
			n++
		}
	}
	return n
}

func (r running) checkPuk(puk string, last bool) error {
	_, err := r.card.CheckPuk(context.Background(), connect.NewRequest(&cardv1alpha1.CheckPukRequest{Puk: []byte(puk), AllowLastTry: last}))
	return err
}
