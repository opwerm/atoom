// Package yubikeytest is FOR TESTS ONLY. No program may import it outside its tests. The check of this repository that keeps test
// support out of programs covers this repository and no other: a repository that uses the package has to hold the rule itself.
//
// It is for the tests of programs that use the package yubikey: a real yubikey.Service over a simulated card
// (key/pivattest/pivtest) in a simulated reader (key/usbccid/usbccidtest), with stops that a test chooses and a way to read the card
// afterwards. The code of the driver that runs is the real one; only the USB devices, the clock and the vendor of the attestation are
// simulated. It cannot reach a real card.
//
// Options.Service nil is the defaults of this package. Options that are given are used AS THEY ARE: a nil Card there leaves the card
// service off, as it does in the program. The simulation sets only:
//   - Serial, when it is zero: the card's. (A Card.Serial of zero is the Serial of the options.)
//   - Logger, when it is nil: the output of the test.
//   - what Options has no field for: the USB devices, the reader's and the driver's clocks, and the vendor of the attestation.
//
// The card is in the port that Options.PortPath names, when it names one.
//
//	sim := yubikeytest.New(t, yubikeytest.Options{})
//	setup, _ := sim.Service().CardSetup()
//	sim.PullAfter(yubikeytest.Point{Command: yubikeytest.ChangeReference})
//	err := setup.ChangePuk(ctx, current, next, false) // errors.Is(err, yubikey.ErrCardOutcomeUnknown)
//	sim.Insert()
//	sim.PUKIs(next) // true: the card carried the change out before it was pulled
//
// A test whose start must fail (no card with the serial, a firmware below the floor) uses Start in the place of New. Vendor gives the
// certificates of the simulated maker, for a test of a program's own verifier of attestations.
//
// The card is a model and not a YubiKey: what the model assumes is listed in the doc of pivtest. A test that passes here has not
// shown what a real card does.
//
// The person at the card touches it each time a command waits for a touch, until NoTouch.
package yubikeytest

import (
	"bytes"
	"context"
	"crypto/x509"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"testing"
	"time"

	"atoom.id/key/pivattest/attesttest"
	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/purpose"
	"atoom.id/key/usbccid"
	"atoom.id/key/usbccid/usbccidtest"
	"atoom.id/key/yubikey"
	"atoom.id/key/yubikey/internal/seam"
	"atoom.id/key/yubikey/internal/simtest"
)

// Command is the instruction byte of a command to the card.
type Command byte

// The commands of the card that a test stops at. A command in parts (a long certificate) is one command for each part.
const (
	AnyCommand        Command = 0
	Verify            Command = 0x20 // also the reading of the PIN's counter
	ChangeReference   Command = 0x24 // a change of the PIN or the PUK, and the check of a PUK
	ResetRetryCounter Command = 0x2C // the unblocking of the PIN
	GenerateKey       Command = 0x47
	Authenticate      Command = 0x87 // the management key, and a use of a key
	PutData           Command = 0xDB // a certificate object
	DeleteKey         Command = 0xF6
	GetMetadata       Command = 0xF7
	SetManagementKey  Command = 0xFF
)

// Point is the N-th command of a kind, counted from the moment the stop is set. N 0 is 1, the next one.
type Point struct {
	Command Command // AnyCommand: every command counts
	N       int
}

// matcher says true once, at the command of the point.
func (p Point) matcher() func(ins byte) bool {
	left := max(p.N, 1)
	return func(ins byte) bool {
		if p.Command != AnyCommand && Command(ins) != p.Command {
			return false
		}
		left--
		return left == 0
	}
}

// Options shape the simulation. The zero value is a card in factory state and the defaults of the driver (DefaultOptions).
type Options struct {
	// Service is what the driver is started with. nil: DefaultOptions. Given options are used as they are, but for what the doc of the
	// package lists.
	Service *yubikey.Options
	// Card is the card as it is at the start: its values, counters and management key. Its Attest is not used: the card's attestation
	// is signed by a vendor that only this simulation trusts.
	Card pivtest.Options
	// F9 shapes the card's attestation certificate (slot f9). nil: Basic Constraints of a CA with a path length of 0, as a real card's
	// states. Given options are used as they are: a zero attesttest.F9Options states no path length.
	F9 *attesttest.F9Options
}

// DefaultOptions are what the driver is started with when Options.Service is nil: one purpose, "root" (ES384 in slot 9c, PIN always,
// touch always), and the card service ON with a rule that allows every call. A program that does not turn the card service on passes
// its own options.
func DefaultOptions() yubikey.Options {
	return yubikey.Options{
		Purposes: []purpose.Declaration{{Name: "root", Algorithm: yubikey.ES384, Operations: []purpose.Operation{purpose.Sign},
			Slot: "9c", PINPolicy: "always", TouchPolicy: "always"}},
		Card: &yubikey.CardOptions{Allow: func(context.Context, yubikey.CardCall) error { return nil }},
	}
}

// Sim is one simulated card in its reader, and the driver over it. It is for one test.
type Sim struct {
	t       testing.TB
	options yubikey.Options
	card    *pivtest.Card
	dev     *usbccidtest.Device
	cand    usbccid.Candidate
	deps    seam.Deps
	clock   *usbccidtest.Clock
	cut     simtest.Cutter
	pki     *attesttest.PKI // the simulated maker

	mu      sync.Mutex // guards what follows
	noTouch bool
	answer  *answer
	sent    map[Command]int

	service *yubikey.Service
}

// answer is one command answered with a status word of the test's.
type answer struct {
	match func(ins byte) bool
	sw    uint16
	carry bool
}

const (
	vendorYubico = 0x1050
	product      = 0x0407
)

// Vendor is the certificates of the simulated maker of a card. THIS MAKER IS TRUSTED BY THE SIMULATION ALONE: it is made anew for each
// Sim, and a program never pins it. There is no private key in it.
type Vendor struct {
	Root          *x509.Certificate
	Intermediates []*x509.Certificate // what is between the root and a card's attestation certificate
}

// Vendor returns the maker that signs the attestations of this card, to pin in a test of a program's own verifier: the Root as the one
// anchor, the Intermediates as the bundle, then the Attestation and AttestationSigner of yubikey.CardNewKey. Each call returns copies.
func (s *Sim) Vendor() Vendor {
	s.t.Helper()
	parse := func(c *x509.Certificate) *x509.Certificate {
		own, err := x509.ParseCertificate(bytes.Clone(c.Raw))
		if err != nil {
			s.t.Fatalf("yubikeytest: the test vendor: %v", err)
		}
		return own
	}
	return Vendor{Root: parse(s.pki.Root), Intermediates: []*x509.Certificate{parse(s.pki.Inter), parse(s.pki.PIV)}}
}

// New makes a card and starts the driver over it. The driver is closed at the end of the test, and the test then fails if the card got
// a command that the driver is never to send (pivtest.RequireNoForbidden). A start that fails fails the test (Start gives the error
// back). It skips the test on a system that the driver does not run on (it is for Linux).
func New(t testing.TB, o Options) *Sim {
	t.Helper()
	s, err := Start(t, o)
	if err != nil {
		t.Fatalf("yubikeytest: the driver does not start: %v", err)
	}
	return s
}

// Start is New for a test of a start that fails: the error is the one that yubikey.New gives for the same options and card
// (yubikey.ErrNoCard, yubikey.ErrFirmwareFloor, a *yubikey.Problems, ...), and the Sim is then nil.
func Start(t testing.TB, o Options) (*Sim, error) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the driver is for Linux: the PIN is held in locked memory there")
	}
	f9 := attesttest.F9Options{MaxPathLenZero: true}
	if o.F9 != nil {
		f9 = *o.F9
	}
	pki, err := attesttest.NewPKI(attesttest.PKIOptions{F9: f9})
	if err != nil {
		t.Fatalf("yubikeytest: the test vendor: %v", err)
	}
	verifier, err := simtest.Verifier(pki)
	if err != nil {
		t.Fatalf("yubikeytest: the test vendor: %v", err)
	}
	service := DefaultOptions()
	if o.Service != nil {
		service = *o.Service
	}
	cardOptions := o.Card
	if cardOptions.Serial == 0 {
		cardOptions.Serial = service.Serial // still zero: pivtest.DefaultSerial
	}
	cardOptions.Attest = func(st pivtest.Statement) []byte {
		der, err := simtest.Attestation(pki, st, simtest.Claim{})
		if err != nil {
			panic(err)
		}
		return der
	}
	s := &Sim{t: t, pki: pki, options: service, card: pivtest.New(cardOptions), sent: map[Command]int{}}
	s.card.PutObject(pivtest.ObjectAttestation, pivtest.CertificateObject(pki.F9.Raw))

	clock := usbccidtest.NewDefaultClock()
	s.clock = clock
	s.dev = usbccidtest.NewDevice(clock, person{s}, usbccidtest.Spec{VendorID: vendorYubico, ProductID: product})
	s.cand = usbccid.Candidate{VendorID: vendorYubico, ProductID: product, Bus: 1, Address: 2, NodePath: "/dev/bus/usb/001/002",
		PortPath: "1-1", Interface: 2, BulkOut: 0x02, BulkIn: 0x82, InterruptIn: 0x83}
	if service.PortPath != "" {
		s.cand.PortPath = service.PortPath
	}
	s.deps = seam.Deps{Bus: bus{s}, Verifier: verifier, Clock: clock, Transfer: 20 * time.Second, Now: clock.Now}

	if s.options.Serial == 0 {
		s.options.Serial = cardOptions.Serial
		if s.options.Serial == 0 {
			s.options.Serial = pivtest.DefaultSerial
		}
	}
	if s.options.Logger == nil {
		s.options.Logger = slog.New(slog.NewTextHandler(t.Output(), nil))
	}
	t.Cleanup(func() {
		if s.service != nil {
			_ = s.service.Close()
		}
		pivtest.RequireNoForbidden(t, s.card)
	})
	if err := s.start(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Sim) start() error {
	svc, err := seam.Start(s.options, s.deps)
	if err != nil {
		return err
	}
	s.service = svc.(*yubikey.Service)
	return nil
}

// Service is the driver.
func (s *Sim) Service() *yubikey.Service { return s.service }

// Advance moves the simulated clock of the driver and the reader by d, and runs what the driver's idle timer runs, at once and with no
// wait: a PIN held for the session whose idle time (Options.PINIdle, else yubikey.DefaultPINIdle) has passed is wiped, as on a real
// machine. The driver's own timer counts the machine's time, which Advance does not move.
func (s *Sim) Advance(d time.Duration) {
	s.clock.Advance(d)
	seam.Idle(s.service)
}

// Restart closes the driver and starts a new one over the same card, as a program that starts again. The card must be in.
func (s *Sim) Restart() *yubikey.Service {
	s.t.Helper()
	if err := s.service.Close(); err != nil {
		s.t.Fatalf("yubikeytest: close: %v", err)
	}
	s.service = nil
	if err := s.start(); err != nil {
		s.t.Fatalf("yubikeytest: the driver does not start: %v", err)
	}
	return s.service
}

// PullBefore pulls the card out right before the command of p reaches it: the card does not get it.
func (s *Sim) PullBefore(p Point) { s.cut.Arm(p.matcher(), false) }

// PullAfter pulls the card out after it has carried the command of p out and before its answer is read: what became of the command is
// unknown to the driver.
func (s *Sim) PullAfter(p Point) { s.cut.Arm(p.matcher(), true) }

// Pulled says that the card was pulled out and not put back.
func (s *Sim) Pulled() bool { return s.cut.Pulled() }

// Insert puts the card back. The driver finds it at its next call, locked. A stop that did not come is taken away.
func (s *Sim) Insert() {
	s.cut.Disarm()
	s.cut.Insert()
}

// Answer has the command of p answered with the status word sw in the place of the card's own answer. carriedOut says that the card
// carries the command out first. One Answer waits at a time.
func (s *Sim) Answer(p Point, sw uint16, carriedOut bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answer = &answer{match: p.matcher(), sw: sw, carry: carriedOut}
}

// NoTouch has nobody touch the card from now on: a command that waits for a touch is refused after about 15 seconds of the simulated
// clock, which costs the test no time.
func (s *Sim) NoTouch() { s.setTouch(false) }

// Touch has the person at the card touch it again each time a command waits.
func (s *Sim) Touch() { s.setTouch(true) }

func (s *Sim) setTouch(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noTouch = !on
}

// Secret is what the card holds of the PIN or the PUK, without the value.
type Secret struct {
	TriesLeft int  // 0: blocked
	Tries     int  // all
	Factory   bool // the value is the factory one, as Describe says (measured on firmware 5.8.0)
}

// State is the card as it is now.
type State struct {
	PIN, PUK             Secret
	ManagementKeyFactory bool
}

// State reads the card without a command to it: no try is spent.
func (s *Sim) State() State {
	var st State
	st.PIN.TriesLeft, st.PIN.Tries = s.card.PINTries()
	st.PUK.TriesLeft, st.PUK.Tries = s.card.PUKTries()
	st.PIN.Factory = s.card.PINIs([]byte(pivtest.DefaultPIN))
	st.PUK.Factory = s.card.PUKIs([]byte(pivtest.DefaultPUK))
	st.ManagementKeyFactory = s.card.ManagementKeyIs(pivtest.DefaultManagementKey)
	return st
}

// PINIs says whether v is the PIN of the card. No try is spent.
func (s *Sim) PINIs(v []byte) bool { return s.card.PINIs(v) }

// PUKIs says whether v is the PUK of the card. No try is spent.
func (s *Sim) PUKIs(v []byte) bool { return s.card.PUKIs(v) }

// ManagementKeyIs says whether key is the management key of the card.
func (s *Sim) ManagementKeyIs(key []byte) bool { return s.card.ManagementKeyIs(key) }

// Received is how many commands of the kind c reached the card since the start.
func (s *Sim) Received(c Command) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c != AnyCommand {
		return s.sent[c]
	}
	n := 0
	for _, k := range s.sent {
		n += k
	}
	return n
}

// Format prints a fixed text for every verb: a Sim leads to the values of its card.
func (s *Sim) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("yubikeytest.Sim{}")) }

// person is the card with the person at it, and the answers that the test put in its place.
type person struct{ s *Sim }

func (p person) PowerOn() []byte { return p.s.card.PowerOn() }

func (p person) PowerOff() { p.s.card.PowerOff() }

func (p person) Exchange(apdu []byte) ([]byte, time.Duration) {
	s := p.s
	var ins byte
	if len(apdu) >= 2 {
		ins = apdu[1]
	}
	s.mu.Lock()
	s.sent[Command(ins)]++
	noTouch, a := s.noTouch, s.answer
	if a != nil && a.match(ins) {
		s.answer = nil
	} else {
		a = nil
	}
	s.mu.Unlock()
	s.card.ForgetTouches()
	if !noTouch {
		s.card.Touch(0)
	}
	if a != nil {
		return simtest.Answer(s.card, apdu, a.sw, a.carry)
	}
	return s.card.Exchange(apdu)
}

// bus is the bus with the one card, which is not on it while it is pulled out.
type bus struct{ s *Sim }

func (b bus) Candidates(portPath string) ([]usbccid.Candidate, error) {
	if b.s.cut.Pulled() || (portPath != "" && portPath != b.s.cand.PortPath) {
		return nil, nil
	}
	return []usbccid.Candidate{b.s.cand}, nil
}

func (b bus) Open(c usbccid.Candidate) (usbccid.Port, error) {
	if b.s.cut.Pulled() || c != b.s.cand {
		return nil, usbccid.ErrGone
	}
	port, err := b.s.dev.Open()
	if err != nil {
		return nil, err
	}
	return b.s.cut.Port(port), nil
}
