// Package simtest is TEST-ONLY support that the tests of the package yubikey and the package yubikey/yubikeytest share: a card that is
// pulled out at a chosen command, a command answered with a chosen status word, and the attestation of a test vendor. It does not
// import the package yubikey, so that the tests inside that package can use it.
package simtest

import (
	"crypto/sha256"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"sync"
	"time"

	"atoom.id/key/pivattest"
	"atoom.id/key/pivattest/attesttest"
	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/usbccid"
	"atoom.id/key/usbccid/usbccidtest"
)

// Cutter pulls the card out at one command APDU: right before it reaches the card, or right after the card has carried it out and
// before its answer is read. The zero Cutter pulls nothing.
type Cutter struct {
	mu     sync.Mutex
	match  func(ins byte) bool
	armed  bool
	after  bool
	seen   []byte // the INS of the APDUs since it was armed
	pulled bool
}

// Arm has match asked about the instruction of every command APDU from now on; the command that it says true to is where the card is
// pulled out, after the card carried it out when after is set.
func (c *Cutter) Arm(match func(ins byte) bool, after bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armed, c.match, c.after, c.seen, c.pulled = true, match, after, nil, false
}

// Disarm stops the cutter and says what it saw since it was armed and whether it pulled the card.
func (c *Cutter) Disarm() (seen []byte, pulled bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armed = false
	return c.seen, c.pulled
}

// Pulled says that the card was pulled out and not put back.
func (c *Cutter) Pulled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pulled
}

// Insert puts the card back. The ports that were open when it was pulled stay gone.
func (c *Cutter) Insert() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pulled = false
}

// Port is p, pulled out as the cutter says. A card that comes back is a new port.
func (c *Cutter) Port(p usbccid.Port) usbccid.Port { return &cutPort{Port: p, cut: c} }

// cutPort is the port of a card that a cutter pulls out.
type cutPort struct {
	usbccid.Port
	cut  *Cutter
	gone bool
}

func (p *cutPort) BulkOut(ep uint8, data []byte, timeout time.Duration) (int, error) {
	if p.gone {
		return 0, usbccid.ErrGone
	}
	const xfrBlock, header = 0x6F, 10
	if len(data) >= header+2 && data[0] == xfrBlock {
		p.cut.mu.Lock()
		hit, after := false, p.cut.after
		if p.cut.armed {
			ins := data[header+1]
			p.cut.seen = append(p.cut.seen, ins)
			hit = p.cut.match != nil && p.cut.match(ins)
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

// Answer answers the command apdu with the status word sw in the place of the card's answer; the card carries the command out first
// when carry is set.
func Answer(card usbccidtest.Card, apdu []byte, sw uint16, carry bool) ([]byte, time.Duration) {
	var wait time.Duration
	if carry {
		_, wait = card.Exchange(apdu)
	}
	return binary.BigEndian.AppendUint16(nil, sw), wait
}

// Claim is what an attestation states in the place of the truth; a zero field states the truth.
type Claim struct {
	Serial   uint32
	PIN      byte
	Firmware [3]byte
}

// Attestation is the certificate that the test vendor pki signs for the key of a slot.
func Attestation(pki *attesttest.PKI, st pivtest.Statement, claim Claim) ([]byte, error) {
	serial, pin, fw := st.Serial, st.PIN, st.Firmware
	if claim.Serial != 0 {
		serial = claim.Serial
	}
	if claim.PIN != 0 {
		pin = claim.PIN
	}
	if claim.Firmware != [3]byte{} {
		fw = claim.Firmware
	}
	return pki.SlotDER(attesttest.SlotOptions{
		CommonName: fmt.Sprintf("YubiKey PIV Attestation %02x", st.Slot), PublicKey: st.PublicKey,
		Extensions: []pkix.Extension{attesttest.Firmware(fw[0], fw[1], fw[2]), attesttest.Serial(int64(serial)),
			attesttest.Policy(pin, st.Touch), attesttest.FormFactor(4)},
	})
}

// Verifier is a verifier that anchors on the test vendor pki, as the pinned one anchors on the real vendor's.
func Verifier(pki *attesttest.PKI) (*pivattest.Verifier, error) {
	enc := func(ders ...[]byte) []byte {
		var b []byte
		for _, d := range ders {
			b = append(b, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: d})...)
		}
		return b
	}
	sum := sha256.Sum256(pki.Root.Raw)
	return pivattest.NewVerifierFromPEM(enc(pki.Root.Raw), enc(pki.Inter.Raw, pki.PIV.Raw), hex.EncodeToString(sum[:]))
}
