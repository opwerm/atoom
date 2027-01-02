// Package yubikey is the YubiKey driver of the key port of atoom (records 0026 and 0033): the keys of the PIV application of one
// YubiKey, reached over direct USB (the CCID interface, key/usbccid) with no smart-card service, no PC/SC library and no cgo. The Go
// module is atoom.id/key/yubikey.
//
// It serves the key port unchanged, KeyStoreService and UnlockService of atoom.key.v1alpha1, for the purposes its host declares, each in
// the slot and with the PIN policy and the touch policy the host declares (key/purpose). It makes a key with exactly those policies and
// adopts a key only when its attestation, checked against the vendor's pinned certificates (key/pivattest), states exactly that slot,
// those policies, a firmware at or above the floor and the card's serial. A mismatch is a refusal, never an adjustment.
//
// One instance serves one card, chosen by its serial, which is always required; a host with two cards runs two instances. The instance
// claims the card's CCID interface for itself, and finds its card by trying each candidate that nobody holds (record 0033, rule 7).
// A card that is unplugged or reset, or whose session is lost, is a new session: the driver drops everything it held, the PIN
// included, and is locked again; the next call finds the card again by its serial.
//
// CardService of atoom.key.card.v1alpha1 sets up the card itself: its PIN, PUK and management key, its keys and their certificate
// objects (record 0066,docs/card-service.md). It is off unless the host turns it on with a rule that decides each call
// (Options.Card, CardHandler). It uses the same card, session and queue as the key port.
//
// The PIN release between boards (ReleaseHandler, key/releaser) gives the PIN that is held for the session to the driver of another
// board, and takes one from it. It is off unless the host names the keys of the other boards (Options.PeerKeys).
//
// CardHandle (OpenCard) is apart from the driver: it looks at one card, named by its serial or its port, with no purpose and no PIN, and
// no method of it changes the card.
//
// It is a library: a host mounts Handler and UnlockHandler in its process (record 0009) or on servers of its own. It knows no
// deployment shape (record 0021): the host declares the purposes and their policies, delivers the PIN and decides who may call.
package yubikey

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/codec"
	"atoom.id/common/refusal"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/keyid"
	"atoom.id/key/pinrelease"
	"atoom.id/key/pivattest"
	"atoom.id/key/purpose"
	"atoom.id/key/releaser"
	"atoom.id/key/slotplan"
	"atoom.id/key/usbccid/ccid"
	"atoom.id/key/yubikey/internal/piv"
)

// StoreName is what Capabilities says the store is: the same store as key/yubikeypiv, the PIV application of a YubiKey.
const StoreName = slotplan.CardStore

// FirmwareFloor is the oldest firmware the driver accepts, for every host: 5.7 fixes the EUCLEAK flaw and makes AES-192 the factory
// management key (record 0026). The driver refuses a card below it, by what the card says and by what its attestations say.
var FirmwareFloor = pivattest.Version{Major: 5, Minor: 7, Patch: 0}

// The defaults of the options.
const (
	DefaultExchangeTimeout = 5 * time.Second
	DefaultTouchTimeout    = 30 * time.Second
	DefaultPINIdle         = 15 * time.Minute
	DefaultQueue           = 8
)

// Options are what the driver needs.
type Options struct {
	// Purposes are the purposes the host declares: the only names the driver holds a key for, each with its algorithm (ES256, ES384 or
	// ECDH-P384), its operations, its slot (required, except for pin-release) and its PIN and touch policies (empty: once and never).
	// Required. A declaration that a card cannot follow is refused before the card is opened.
	Purposes []purpose.Declaration
	// Serial is the serial of the card. Required, also when the host allows factory defaults: the driver is bound to one card.
	Serial uint32
	// PortPath narrows the search to the device in this physical USB port (as sysfs names it, for example "1-2.4"); the serial is
	// still checked. Empty: every candidate.
	PortPath string
	// AllowFactoryDefaults is the host's switch for a card in factory state: Ensure makes an absent key on the card with the factory
	// management key, with the declared policies. The default, false, refuses an absent key as absent.
	AllowFactoryDefaults bool
	// PINIdle is how long a PIN held for the session (PIN_HOLD_SESSION) lasts after the last operation that used it; zero is
	// DefaultPINIdle.
	PINIdle time.Duration
	// Queue is how many calls may wait for the card at once, the one on the card included; the rest are refused as busy at once. Zero
	// is DefaultQueue.
	Queue int
	// ExchangeTimeout bounds each exchange with the card that does not wait for a touch; zero is DefaultExchangeTimeout. TouchTimeout
	// bounds an exchange that waits for a touch (the card gives up after about 15 seconds); zero is DefaultTouchTimeout. Each is at most
	// ccid.MaxBudget.
	ExchangeTimeout, TouchTimeout time.Duration
	// Card turns on the card service (CardHandler), the calls that set up the card itself, and gives the rule that decides them. nil,
	// the default: the service is off.
	Card *CardOptions

	// The PIN release between boards (ReleaseHandler, key/releaser). PeerKeys turns it on; New then also requires Allow, StateDir,
	// Node, Group and the purpose pin-release, and refuses a declared key with the PIN policy always and the touch policy never.

	// Group and Node name this board in the texts of the release.
	Group, Node string
	// PinReleaseDomains are the first fields of the texts (key/pinrelease): every node that releases a PIN to another uses the same
	// pair. The zero value is atoom's neutral pair.
	PinReleaseDomains pinrelease.Domains
	// PeerKeys names the pin-release keys of the other boards.
	PeerKeys releaser.PeerKeys
	// Allow is the host's last word on a release (releaser.Config.Allow).
	Allow func(ctx context.Context, r releaser.ReleaseRequest) error
	// StateDir keeps the stop that a refused released PIN leaves, so that a restart does not try another.
	StateDir string

	// Caller names the caller of a call for the journal line of a refusal; none when nil.
	Caller func(context.Context) string
	// Logger receives every line the driver writes. nil means slog.Default(), read at each line.
	Logger *slog.Logger
}

// Problems is a declaration, a card or a key that the driver refuses. Each problem is a path and a word, never a value.
type Problems struct {
	List  []string
	cause error // a sentinel that errors.Is finds; nil for most
}

func (p *Problems) Error() string { return "yubikey: refused: " + fmt.Sprint(p.List) }

// Unwrap gives the sentinel of the problem, when it has one (ErrFirmwareFloor).
func (p *Problems) Unwrap() error { return p.cause }

// ErrFirmwareFloor is a card with a firmware below FirmwareFloor. New gives it as a *Problems; a card call or an Unlock that finds
// such a card gives it with ErrCardGone.
var ErrFirmwareFloor = errors.New("yubikey: the card's firmware is below the floor")

// ErrSerial is a start without the serial of the card.
var ErrSerial = errors.New("yubikey: the serial of the card is required: the driver is bound to one card")

// deps are what a test replaces: where the cards are, the attestation check and the clocks.
type deps struct {
	bus      bus
	verifier *pivattest.Verifier
	clock    ccid.Clock       // the reader's; nil is the real clock
	transfer time.Duration    // the reader's bound on one bulk transfer; zero is its default
	now      func() time.Time // the driver's, for the idle time of a held PIN
}

// slotKey is the key of one purpose, adopted on the strength of its attestation.
type slotKey struct {
	entry
	pub         *ecdsa.PublicKey
	spki        []byte
	attestation []byte // the slot certificate the card made, DER
}

// Service implements the key port over one card.
type Service struct {
	keyv1alpha1connect.UnimplementedKeyStoreServiceHandler

	plan    []entry
	infos   []*keyv1alpha1.PurposeInfo
	serial  uint32
	port    string
	factory bool
	idle    time.Duration
	budget  time.Duration
	touchB  time.Duration
	admin   *CardOptions // nil: the card service is off
	caller  func(context.Context) string
	logger  *slog.Logger
	d       deps

	queue chan struct{} // the calls admitted: the one on the card and those waiting for it
	card  chan struct{} // one exchange with the card at a time: a token, taken with the caller's context

	// What the holder of the card token reads and writes.
	sess   *session
	signer []byte // the card's attestation certificate (slot f9), DER
	keys   map[string]*slotKey
	// unread are the purposes whose key's proof could not be read in this session: it is tried again at the next use. The value is the
	// public point that the card gave when it made the key, which the proof must then show; nil for a key that an earlier session made.
	unread map[string][]byte
	pin    secretMemory
	hold   keyv1alpha1.PinHold // how the held PIN serves a key with the PIN policy always
	used   time.Time           // the last use of a PIN held for the session
	closed bool

	release *releaser.Releaser // the PIN release; its open request is read and written by the holder of the card token

	// searchErr is why the last search for the card failed: a card call gives it as the cause of its refusal.
	searchErr error

	idleMu    sync.Mutex
	idleTimer *time.Timer
}

// New checks the declaration, finds the card, checks its firmware and adopts the key of every declared purpose that the card holds. A
// refused declaration, card or key is a *Problems; a card that is not found is an error that says why. The caller closes the service.
func New(opts Options) (*Service, error) {
	return newService(opts, deps{})
}

func newService(opts Options, d deps) (*Service, error) {
	if opts.Serial == 0 {
		return nil, ErrSerial
	}
	if opts.Card != nil && opts.Card.Allow == nil {
		return nil, ErrCardRule
	}
	set, err := purpose.New(opts.Purposes)
	if err != nil {
		return nil, err
	}
	plan, err := buildPlan(set)
	if err != nil {
		return nil, err
	}
	if err := checkRelease(opts, plan); err != nil {
		return nil, err
	}
	s := &Service{plan: plan, infos: planInfos(plan), serial: opts.Serial, port: opts.PortPath, factory: opts.AllowFactoryDefaults,
		idle: orDefault(opts.PINIdle, DefaultPINIdle), budget: orDefault(opts.ExchangeTimeout, DefaultExchangeTimeout),
		touchB: orDefault(opts.TouchTimeout, DefaultTouchTimeout), caller: opts.Caller, logger: opts.Logger, d: d,
		keys: map[string]*slotKey{}}
	if s.budget > ccid.MaxBudget || s.touchB > ccid.MaxBudget {
		return nil, &Problems{List: []string{"options: a timeout above ccid.MaxBudget"}}
	}
	q := opts.Queue
	if q <= 0 {
		q = DefaultQueue
	}
	s.queue, s.card = make(chan struct{}, q), make(chan struct{}, 1)
	if s.d.bus == nil {
		s.d.bus = hostBus{}
	}
	if s.d.now == nil {
		s.d.now = time.Now
	}
	if s.d.verifier == nil {
		v, err := pivattest.Default()
		if err != nil {
			return nil, &Problems{List: []string{"attestation: the pinned vendor certificates: " + err.Error()}}
		}
		s.d.verifier = v
	}
	strict := true
	if opts.Card != nil {
		admin := *opts.Card
		s.admin, strict = &admin, !admin.StartWithRefusedKeys
	}
	release, err := releaser.New(releaser.Config{Card: releaseCard{s}, Group: opts.Group, Node: opts.Node, Domains: opts.PinReleaseDomains,
		Peers: opts.PeerKeys, Allow: opts.Allow, StateDir: opts.StateDir, Now: s.d.now, Log: s.log, Refuse: s.refuseAt, Fail: s.fail})
	if err != nil {
		return nil, err
	}
	s.release = release
	if err := s.connect(strict); err != nil {
		return nil, err
	}
	return s, nil
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// log is the logger of the driver.
func (s *Service) log() *slog.Logger {
	if s.logger != nil {
		return s.logger
	}
	return slog.Default()
}

// connect opens a session with the card and adopts its keys. At start (strict) a refused card or key fails the start; later (a new
// session after a lost one) a key that is refused is left absent and the journal says why. The caller holds the card token, or the
// service is not shared yet.
func (s *Service) connect(strict bool) error {
	sess, err := find(context.Background(), s.d.bus, s.serial, s.port, s.budget, ccid.Options{Clock: s.d.clock, TransferTimeout: s.d.transfer})
	if err != nil {
		return err
	}
	fw := pivattest.Version{Major: int(sess.firmware[0]), Minor: int(sess.firmware[1]), Patch: int(sess.firmware[2])}
	if !atLeast(fw, FirmwareFloor) {
		sess.close()
		return &Problems{List: []string{"card.firmware: below the floor of 5.7.0"}, cause: ErrFirmwareFloor}
	}
	// A card that a process left PIN-verified is never trusted: the verification is ended before anything else.
	if _, verified, err := sess.card.PINStatus(s.budget); err == nil && verified {
		s.log().Warn("the card was found PIN-verified at the start of a session: the verification is ended")
		if err := sess.card.EndVerification(s.budget); err != nil {
			sess.close()
			return fmt.Errorf("yubikey: end the verification found at the start of a session: %w", err)
		}
	}
	signer, err := sess.card.Certificate(piv.ObjectAttestation, s.budget)
	if err != nil {
		sess.close()
		return &Problems{List: []string{"card.attestation: the card has no attestation certificate: " + err.Error()}}
	}
	keys, unread := map[string]*slotKey{}, map[string][]byte{}
	var problems []string
	for _, e := range s.plan {
		k, err := s.adopt(sess, signer, e)
		var ue *unreadError
		switch {
		case errors.Is(err, piv.ErrNoKey):
			continue
		case err != nil:
			if errors.As(err, &ue) {
				unread[e.purpose] = nil
			}
			problems = append(problems, fmt.Sprintf("slots.%s: %v", e.slotName(), err))
			continue
		}
		keys[e.purpose] = k
	}
	if len(problems) > 0 && strict {
		sess.close()
		return &Problems{List: problems}
	}
	for _, p := range problems {
		s.log().Error("a key of the card is refused in a new session: its purpose is left absent", "problem", p)
	}
	s.sess, s.signer, s.keys, s.unread = sess, signer, keys, unread
	return nil
}

func atLeast(v, floor pivattest.Version) bool {
	if v.Major != floor.Major {
		return v.Major > floor.Major
	}
	if v.Minor != floor.Minor {
		return v.Minor > floor.Minor
	}
	return v.Patch >= floor.Patch
}

// refused is a check of a key that failed: a word that names the check, never a value.
type refused string

func (r refused) Error() string { return string(r) }

// unreadError is a check of a key that could not be made, because the card did not give what it is made of: a card that failed, was mute
// or garbled the exchange. It says nothing about the key.
type unreadError struct{ err error }

func (e *unreadError) Error() string {
	return "the proof of the key could not be read: " + e.err.Error()
}

func (e *unreadError) Unwrap() error { return e.err }

// verdict says that an error of GET METADATA or of ATTEST is the card's answer about the key, and not a passing failure: an answer that is
// not of the expected shape, wrong data, nothing to attest with, or a command that the card does not know.
func verdict(err error) bool {
	for _, sw := range []uint16{piv.SWWrongData, piv.SWNotFound, piv.SWNoReference, piv.SWUnknownINS} {
		if piv.Refused(err, sw) {
			return true
		}
	}
	return errors.Is(err, piv.ErrMalformed)
}

// adopt reads the key of a slot and checks it: the metadata says a generated key of the declared algorithm and policies, the attestation
// chains to the vendor's pinned certificates through the card's attestation certificate, says a key generated by a card, and states the
// card's serial, the slot, the declared policies and a firmware at or above the floor, and the key of the attestation is the key of the
// metadata. The key served is the key of the attestation. A slot with no key is piv.ErrNoKey; a key whose metadata or attestation the card
// did not give is an *unreadError.
func (s *Service) adopt(sess *session, signer []byte, e entry) (*slotKey, error) {
	var der []byte
	return s.adoptSeeing(sess, signer, e, &der)
}

// adoptSeeing is adopt, and leaves in der the attestation certificate that the card gave, also of a key that is refused: nil when the check
// stopped before the card was asked for one, or the card gave none.
func (s *Service) adoptSeeing(sess *session, signer []byte, e entry, seen *[]byte) (*slotKey, error) {
	meta, err := sess.card.SlotMetadata(e.slot, s.budget)
	if err != nil {
		if errors.Is(err, piv.ErrNoKey) || verdict(err) {
			return nil, err
		}
		return nil, &unreadError{err}
	}
	switch {
	case !meta.Generated:
		return nil, refused("origin: the key was imported and not generated on the card")
	case meta.Algorithm != e.cardAlg:
		return nil, refused("algorithm: not the declared algorithm")
	case meta.PIN != e.pin:
		return nil, refused("pin_policy: not the declared policy")
	case meta.Touch != e.touch:
		return nil, refused("touch_policy: not the declared policy")
	}
	der, err := sess.card.Attest(e.slot, s.budget)
	switch {
	case err != nil && verdict(err):
		return nil, refused("certificate: the card made no attestation: " + err.Error())
	case err != nil:
		return nil, &unreadError{fmt.Errorf("attestation: %w", err)}
	}
	*seen = der
	ev, err := s.d.verifier.VerifyDER(der, signer)
	if err != nil {
		s.log().Warn("attestation refused", "slot", e.slotName(), "error", err.Error())
		return nil, refused(attestationRefusal(err))
	}
	if err := s.matches(ev, sess.serial, e); err != nil {
		return nil, err
	}
	pub, ok := ev.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != curveOf(e.cardAlg) {
		return nil, refused("algorithm: the attested key is not of the declared curve")
	}
	point, err := pub.Bytes()
	if err != nil || len(meta.Point) == 0 || string(point) != string(meta.Point) {
		return nil, refused("key: the attested key is not the key of the slot")
	}
	spki, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, refused("key: cannot be encoded")
	}
	return &slotKey{entry: e, pub: pub, spki: spki, attestation: der}, nil
}

// matches holds the evidence of an attestation to the card and the declaration.
func (s *Service) matches(ev pivattest.Evidence, serial uint32, e entry) error {
	switch {
	case !ev.Generated:
		return refused("origin: the attestation does not show a key generated by a card")
	case !ev.HasFirmware || !ev.HasSerial || !ev.HasSlot || !ev.HasPolicy:
		return refused("attestation: it does not state the firmware, the serial, the slot and the policies")
	case !atLeast(ev.Firmware, FirmwareFloor):
		return refused("firmware: below the floor")
	case ev.Serial != serial:
		return refused("serial: the key was not made by this card")
	case ev.Slot != e.slot:
		return refused("slot: the attestation is of another slot")
	case ev.PIN != e.attestedPIN():
		return refused("pin_policy: not the declared policy")
	case ev.Touch != e.attestedTouch():
		return refused("touch_policy: not the declared policy")
	}
	return nil
}

// attestationRefusal is the word for an error of the attestation check, by its class: the clock, a certificate, or the chain.
func attestationRefusal(err error) string {
	switch {
	case errors.Is(err, pivattest.ErrClock):
		return "clock: the clock of this machine is outside the validity of the pinned certificates"
	case errors.Is(err, pivattest.ErrNil), errors.Is(err, pivattest.ErrNoRaw), errors.Is(err, pivattest.ErrTooLarge), errors.Is(err, pivattest.ErrParse),
		errors.Is(err, pivattest.ErrFirmwareExt), errors.Is(err, pivattest.ErrSerialExt), errors.Is(err, pivattest.ErrPolicyExt), errors.Is(err, pivattest.ErrFormFactorExt):
		return "certificate: the attestation certificate is missing, too large, does not parse or has a malformed vendor extension"
	}
	return "chain: the attestation does not chain to the vendor's pinned certificates"
}

func curveOf(alg byte) elliptic.Curve {
	if alg == piv.AlgECCP256 {
		return elliptic.P256()
	}
	return elliptic.P384()
}

// Close ends the session with the card, wipes the PIN and releases the interface. The verification of the PIN is ended first. It is
// safe to call twice.
func (s *Service) Close() error {
	s.card <- struct{}{}
	defer func() { <-s.card }()
	s.closeHeld()
	return nil
}

// closeHeld is Close for the holder of the card token.
func (s *Service) closeHeld() {
	if s.closed {
		return
	}
	s.closed = true
	s.release.Drop()
	s.stopIdle()
	s.pin.release()
	if s.sess != nil {
		if s.sess.verified {
			_ = s.sess.card.EndVerification(s.budget)
		}
		s.sess.close()
		s.sess = nil
	}
}

// fail ends the driver for good: the PIN release could not save its stop, and going on would let a restart forget it unseen. The
// caller holds the card token.
func (s *Service) fail(why error) {
	s.log().Error("the driver is closed and refuses every call", "error", why.Error())
	s.closeHeld()
}

// Handler returns the Connect handler of the key-store service.
func (s *Service) Handler(opts ...connect.HandlerOption) (string, http.Handler) {
	return keyv1alpha1connect.NewKeyStoreServiceHandler(s, codec.CoreHandlerOptions(opts...)...)
}

// Present returns the purposes that have an adopted key, in the order of the declaration.
func (s *Service) Present() []string {
	s.card <- struct{}{}
	defer func() { <-s.card }()
	var out []string
	for _, e := range s.plan {
		if _, ok := s.keys[e.purpose]; ok {
			out = append(out, e.purpose)
		}
	}
	return out
}

// The reasons of the refusals. Those of the key port (docs/key-port.md, "Refusals"), and the driver's own (record 0026): the interface
// is busy, the card gave up waiting for a touch, the session form of an unlock refused.
const (
	reasonPurpose       = "purpose"
	reasonAlgorithm     = "algorithm"
	reasonDigest        = "digest"
	reasonPeer          = "peer_public"
	reasonAbsent        = "absent"
	reasonLocked        = "locked"
	reasonBusy          = "busy"     // the queue in front of the card is full
	reasonCanceled      = "canceled" // the caller went while its call waited for the card
	reasonCard          = "card"
	reasonStore         = "store"
	reasonAttestation   = "attestation"
	reasonUnread        = "attestation_unread" // the proof of a key could not be read: it is tried again at the next use
	reasonInterfaceBusy = "interface_busy"     // another process holds the card's interface
	reasonTouch         = "touch"              // the card gave up waiting for a touch
	reasonPINSession    = "pin_session"        // the session form of an unlock, refused
)

// refuse logs a refusal, with the method and the reason and no value, and returns it.
func (s *Service) refuse(ctx context.Context, method string, code connect.Code, reason, field string) *connect.Error {
	return s.refuseAt(ctx, slog.LevelWarn, method, code, reason, field)
}

// refuseAt is refuse at a level of the caller's.
func (s *Service) refuseAt(ctx context.Context, level slog.Level, method string, code connect.Code, reason, field string) *connect.Error {
	caller := ""
	if s.caller != nil {
		caller = s.caller(ctx)
	}
	s.log().Log(ctx, level, "refused", "method", method, "code", code.String(), "reason", reason, "field", field, "caller", caller)
	return refusal.New(code, reason, field)
}

// Capabilities says what the store can do: the algorithms this driver holds, the purposes the host declared with the touch each needs,
// and that it attests.
func (s *Service) Capabilities(context.Context, *connect.Request[keyv1alpha1.CapabilitiesRequest]) (*connect.Response[keyv1alpha1.CapabilitiesResponse], error) {
	return connect.NewResponse(&keyv1alpha1.CapabilitiesResponse{
		Store: StoreName, Attests: true, Algorithms: []string{ES384, ES256, ECDHP384}, Purposes: s.infos,
	}), nil
}

func (s *Service) planFor(name string) (entry, bool) {
	for _, e := range s.plan {
		if e.purpose == name {
			return e, true
		}
	}
	return entry{}, false
}

// enter admits a call to the queue and takes the card token, with the caller's context. release gives both back.
func (s *Service) enter(ctx context.Context, method string) (release func(), err *connect.Error) {
	select {
	case s.queue <- struct{}{}:
	default:
		s.log().Warn("refused: the queue in front of the card is full", "method", method)
		return nil, refusal.New(connect.CodeResourceExhausted, reasonBusy, "")
	}
	select {
	case s.card <- struct{}{}:
	case <-ctx.Done():
		<-s.queue
		return nil, s.refuse(ctx, method, connect.CodeCanceled, reasonCanceled, "")
	}
	if s.closed {
		<-s.card
		<-s.queue
		return nil, s.refuse(ctx, method, connect.CodeUnavailable, reasonCard, "")
	}
	return func() { <-s.card; <-s.queue }, nil
}

// session returns the session with the card, and finds the card again when the last one was lost. The caller holds the card token.
func (s *Service) session(ctx context.Context, method string) (*session, *connect.Error) {
	if s.sess != nil {
		return s.sess, nil
	}
	s.searchErr = nil
	if err := s.connect(false); err != nil {
		s.searchErr = err
		if errors.Is(err, errInterfaceBusy) {
			s.log().Error("the card's interface is held by another process", "method", method)
			return nil, s.refuse(ctx, method, connect.CodeUnavailable, reasonInterfaceBusy, "")
		}
		s.log().Error("the card cannot be reached", "method", method, "error", err.Error())
		return nil, s.refuse(ctx, method, connect.CodeUnavailable, reasonCard, "")
	}
	s.log().Info("a new session with the card: the driver is locked")
	return s.sess, nil
}

// drop ends a session that was lost: the reader is closed, the PIN wiped, and the driver is locked. The next call finds the card again.
// The caller holds the card token.
func (s *Service) drop(method string, err error) {
	s.log().Error("the session with the card is lost: the PIN is wiped and the driver is locked", "method", method, "error", err.Error())
	s.stopIdle()
	s.pin.wipe()
	s.release.Drop() // the one-time key of an open request goes with the card
	s.sess.close()
	s.sess = nil
}

// cardFailed maps an error of the card to its refusal. A lost session is dropped.
func (s *Service) cardFailed(ctx context.Context, method string, err error) *connect.Error {
	if lost(err) {
		s.drop(method, err)
		return s.refuse(ctx, method, connect.CodeUnavailable, reasonCard, "")
	}
	s.log().Error("the card failed", "method", method, "error", err.Error())
	return s.refuse(ctx, method, connect.CodeInternal, reasonStore, "")
}

// Ensure returns the public key of a purpose. A key that the card holds was adopted when the session began, so it is returned as it is.
// An absent key is made on the card when the host allows factory defaults, with the factory management key and the declared policies,
// and adopted on its attestation before it is returned; otherwise it is refused as absent.
func (s *Service) Ensure(ctx context.Context, req *connect.Request[keyv1alpha1.EnsureRequest]) (*connect.Response[keyv1alpha1.EnsureResponse], error) {
	name, algorithm := req.Msg.GetPurpose(), req.Msg.GetAlgorithm()
	e, ok := s.planFor(name)
	if !ok {
		return nil, s.refuse(ctx, "Ensure", connect.CodeInvalidArgument, reasonPurpose, "purpose")
	}
	switch algorithm {
	case ES384, ES256, ECDHP384, purpose.RS256:
	default:
		return nil, s.refuse(ctx, "Ensure", connect.CodeInvalidArgument, reasonAlgorithm, "algorithm")
	}
	if algorithm != e.algorithm {
		return nil, s.refuse(ctx, "Ensure", connect.CodeFailedPrecondition, reasonAlgorithm, "algorithm")
	}
	release, cerr := s.enter(ctx, "Ensure")
	if cerr != nil {
		return nil, cerr
	}
	defer release()
	sess, cerr := s.session(ctx, "Ensure")
	if cerr != nil {
		return nil, cerr
	}
	held, cerr := s.keyOf(ctx, "Ensure", sess, name)
	if cerr != nil {
		return nil, cerr
	}
	if held != nil {
		return connect.NewResponse(&keyv1alpha1.EnsureResponse{SpkiDer: held.spki}), nil
	}
	if !s.factory {
		return nil, s.refuse(ctx, "Ensure", connect.CodeNotFound, reasonAbsent, "purpose")
	}
	k, err := s.generate(sess, e)
	if err != nil {
		if lost(err) {
			return nil, s.cardFailed(ctx, "Ensure", err)
		}
		var ue *unreadError
		if errors.As(err, &ue) {
			s.log().Error("a key was made and its proof could not be read: it is not served yet", "purpose", name, "error", err.Error())
			return nil, s.refuse(ctx, "Ensure", connect.CodeUnavailable, reasonUnread, "purpose")
		}
		s.log().Error("the key was not made", "purpose", name, "error", err.Error())
		return nil, s.refuse(ctx, "Ensure", connect.CodeFailedPrecondition, reasonCard, "purpose")
	}
	s.keys[name] = k
	s.log().Info("key made on the card", "purpose", name, "slot", e.slotName(), "algorithm", e.algorithm)
	return connect.NewResponse(&keyv1alpha1.EnsureResponse{SpkiDer: k.spki, Created: true}), nil
}

// factoryManagementKey is the factory management key of a card from firmware 5.7: AES-192, 01 02 03 04 05 06 07 08 three times.
var factoryManagementKey = []byte{1, 2, 3, 4, 5, 6, 7, 8, 1, 2, 3, 4, 5, 6, 7, 8, 1, 2, 3, 4, 5, 6, 7, 8}

// generate makes the key of a slot with the factory management key and adopts it. A slot that holds a key is never written: a key that
// the session did not adopt is not the driver's to replace. The caller holds the card token.
func (s *Service) generate(sess *session, e entry) (*slotKey, error) {
	if _, err := sess.card.SlotMetadata(e.slot, s.budget); err == nil {
		return nil, errors.New("the slot holds a key that was not adopted")
	} else if !errors.Is(err, piv.ErrNoKey) {
		return nil, err
	}
	mk, err := sess.card.ManagementKey(s.budget)
	if err != nil {
		return nil, err
	}
	if !mk.Default || mk.Algorithm != piv.AlgAES192 || mk.Touch {
		return nil, errors.New("the management key is not the factory one")
	}
	if err := sess.card.Authenticate(piv.AlgAES192, factoryManagementKey, s.budget); err != nil {
		return nil, err
	}
	return s.makeKey(sess, e, s.budget)
}

// keyOf is the key that a purpose is served with: nil, with no error, when there is none. A key whose proof could not be read is checked
// again here and served when the proof is read and is right. The caller holds the card token.
func (s *Service) keyOf(ctx context.Context, method string, sess *session, name string) (*slotKey, *connect.Error) {
	if k, ok := s.keys[name]; ok {
		return k, nil
	}
	point, ok := s.unread[name]
	if !ok {
		return nil, nil
	}
	e, _ := s.planFor(name)
	k, err := s.adopt(sess, s.signer, e)
	if err == nil && point != nil {
		err = sameKey(k, point)
	}
	var ue *unreadError
	switch {
	case err == nil:
		delete(s.unread, name)
		s.keys[name] = k
		s.log().Info("the proof of a key is read: the key is served", "purpose", name, "slot", e.slotName())
		return k, nil
	case lost(err):
		s.drop(method, err)
		return nil, s.refuse(ctx, method, connect.CodeUnavailable, reasonCard, "")
	case errors.As(err, &ue):
		s.log().Warn("the proof of a key could not be read: it is not served", "purpose", name, "error", err.Error())
		return nil, s.refuse(ctx, method, connect.CodeUnavailable, reasonUnread, "purpose")
	}
	delete(s.unread, name)
	s.log().Error("a key of the card is refused: its purpose is left absent", "purpose", name, "slot", e.slotName(), "error", err.Error())
	return nil, nil
}

// sameKey holds an adopted key to the public point that the card returned when it made it.
func sameKey(k *slotKey, point []byte) error {
	mine, err := k.pub.Bytes()
	if err != nil || string(mine) != string(point) {
		return errors.New("the key the card returned is not the key it attests")
	}
	return nil
}

// notAdoptedError is a key that the card made and that the driver does not take: its attestation failed, or could not be read
// (unreadError). The slot holds the key.
type notAdoptedError struct{ err error }

func (e *notAdoptedError) Error() string { return "the attestation of the new key: " + e.err.Error() }
func (e *notAdoptedError) Unwrap() error { return e.err }

// makeKey generates the key of a slot with the declared policies, and adopts it. The caller has read that the slot is empty and has
// authenticated the management key.
func (s *Service) makeKey(sess *session, e entry, budget time.Duration) (*slotKey, error) {
	delete(s.unread, e.purpose)
	point, err := sess.card.Generate(e.slot, e.cardAlg, e.pin, e.touch, budget)
	if err != nil {
		return nil, err
	}
	k, err := s.adopt(sess, s.signer, e)
	if err != nil {
		var ue *unreadError
		if errors.As(err, &ue) {
			s.unread[e.purpose] = point
		}
		return nil, &notAdoptedError{err}
	}
	if err := sameKey(k, point); err != nil {
		return nil, &notAdoptedError{err}
	}
	return k, nil
}

// PublicKey returns the public key of a purpose and its key_id.
func (s *Service) PublicKey(ctx context.Context, req *connect.Request[keyv1alpha1.PublicKeyRequest]) (*connect.Response[keyv1alpha1.PublicKeyResponse], error) {
	name := req.Msg.GetPurpose()
	if _, ok := s.planFor(name); !ok {
		return nil, s.refuse(ctx, "PublicKey", connect.CodeInvalidArgument, reasonPurpose, "purpose")
	}
	release, cerr := s.enter(ctx, "PublicKey")
	if cerr != nil {
		return nil, cerr
	}
	defer release()
	sess, cerr := s.session(ctx, "PublicKey")
	if cerr != nil {
		return nil, cerr
	}
	k, cerr := s.keyOf(ctx, "PublicKey", sess, name)
	if cerr != nil {
		return nil, cerr
	}
	if k == nil {
		return nil, s.refuse(ctx, "PublicKey", connect.CodeNotFound, reasonAbsent, "purpose")
	}
	return connect.NewResponse(&keyv1alpha1.PublicKeyResponse{SpkiDer: k.spki, KeyId: keyid.Card(k.slotName(), k.spki)}), nil
}

// Sign signs a digest with the key of a purpose, on the card. The PIN and the touch are what the key's policies ask for.
func (s *Service) Sign(ctx context.Context, req *connect.Request[keyv1alpha1.SignRequest]) (*connect.Response[keyv1alpha1.SignResponse], error) {
	name := req.Msg.GetPurpose()
	e, ok := s.planFor(name)
	if !ok {
		return nil, s.refuse(ctx, "Sign", connect.CodeInvalidArgument, reasonPurpose, "purpose")
	}
	if e.algorithm == ECDHP384 {
		return nil, s.refuse(ctx, "Sign", connect.CodeInvalidArgument, reasonAlgorithm, "algorithm")
	}
	if !e.sign {
		return nil, s.refuse(ctx, "Sign", connect.CodeInvalidArgument, reasonPurpose, "purpose")
	}
	if req.Msg.GetAlgorithm() != e.algorithm {
		return nil, s.refuse(ctx, "Sign", connect.CodeInvalidArgument, reasonAlgorithm, "algorithm")
	}
	digest := req.Msg.GetDigest()
	if len(digest) != e.digestLen() {
		return nil, s.refuse(ctx, "Sign", connect.CodeInvalidArgument, reasonDigest, "digest")
	}
	var sig []byte
	k, cerr := s.use(ctx, "Sign", name, func(sess *session, k *slotKey, budget time.Duration) error {
		var err error
		sig, err = sess.card.Sign(k.slot, k.cardAlg, digest, budget)
		return err
	})
	if cerr != nil {
		return nil, cerr
	}
	// A card that signs wrongly is caught here, before the signature leaves the driver.
	if !ecdsa.VerifyASN1(k.pub, digest, sig) {
		s.log().Error("the card's signature does not verify with its public key", "purpose", name)
		return nil, refusal.New(connect.CodeInternal, reasonStore, "")
	}
	return connect.NewResponse(&keyv1alpha1.SignResponse{SignatureDer: sig, KeyId: keyid.Card(k.slotName(), k.spki)}), nil
}

// Ecdh derives the shared secret of the key-agreement key of a purpose with a peer.
func (s *Service) Ecdh(ctx context.Context, req *connect.Request[keyv1alpha1.EcdhRequest]) (*connect.Response[keyv1alpha1.EcdhResponse], error) {
	name := req.Msg.GetPurpose()
	e, ok := s.planFor(name)
	if !ok {
		return nil, s.refuse(ctx, "Ecdh", connect.CodeInvalidArgument, reasonPurpose, "purpose")
	}
	if e.algorithm != ECDHP384 {
		return nil, s.refuse(ctx, "Ecdh", connect.CodeFailedPrecondition, reasonAlgorithm, "purpose")
	}
	if !e.agree {
		return nil, s.refuse(ctx, "Ecdh", connect.CodeInvalidArgument, reasonPurpose, "purpose")
	}
	peer, err := ecdh.P384().NewPublicKey(req.Msg.GetPeerPublic())
	if err != nil {
		return nil, s.refuse(ctx, "Ecdh", connect.CodeInvalidArgument, reasonPeer, "peer_public")
	}
	var secret []byte
	if _, cerr := s.use(ctx, "Ecdh", name, func(sess *session, k *slotKey, budget time.Duration) error {
		var err error
		secret, err = sess.card.Agree(k.slot, k.cardAlg, peer.Bytes(), budget)
		return err
	}); cerr != nil {
		return nil, cerr
	}
	return connect.NewResponse(&keyv1alpha1.EcdhResponse{SharedSecret: secret}), nil
}

// use runs one operation with the key of a purpose: it takes the card, meets the key's PIN policy with the PIN the driver holds, runs the
// operation within its budget (the touch budget for a key that needs a touch), and applies what the PIN's hold says afterwards.
func (s *Service) use(ctx context.Context, method, name string, op func(*session, *slotKey, time.Duration) error) (*slotKey, *connect.Error) {
	release, cerr := s.enter(ctx, method)
	if cerr != nil {
		return nil, cerr
	}
	defer release()
	sess, cerr := s.session(ctx, method)
	if cerr != nil {
		return nil, cerr
	}
	k, cerr := s.keyOf(ctx, method, sess, name)
	if cerr != nil {
		return nil, cerr
	}
	if k == nil {
		return nil, s.refuse(ctx, method, connect.CodeNotFound, reasonAbsent, "purpose")
	}
	if err := ctx.Err(); err != nil {
		return nil, s.refuse(ctx, method, connect.CodeCanceled, reasonCanceled, "")
	}
	if cerr := s.meetPIN(ctx, method, sess, k); cerr != nil {
		return nil, cerr
	}
	budget := s.budget
	if k.needsTouch() {
		budget = s.touchB
	}
	err := op(sess, k, budget)
	if k.pin == piv.PINAlways {
		s.afterAlways()
	}
	if err == nil {
		return k, nil
	}
	if piv.Refused(err, piv.SWSecurity) && k.needsTouch() {
		// The PIN was met right before (or is not needed), so the card refused for the touch: it gave up waiting for one.
		s.log().Warn("the card gave up waiting for a touch", "method", method, "purpose", name)
		return nil, s.refuse(ctx, method, connect.CodeFailedPrecondition, reasonTouch, "")
	}
	if piv.Refused(err, piv.SWSecurity) {
		// The card does not count the PIN as verified any more (another program ended it): locked, so that a person unlocks it again.
		s.lockLocked("the card refused the key for its PIN")
		return nil, s.refuse(ctx, method, connect.CodeFailedPrecondition, reasonLocked, "")
	}
	return nil, s.cardFailed(ctx, method, err)
}

// meetPIN gives the card what the key's PIN policy asks for: nothing for never; for once, the held PIN when the session has not verified
// it yet; for always, the held PIN right before the operation. A driver that holds no PIN refuses with locked. A PIN that the card
// refuses is wiped and never tried again. The counter is read before a held PIN is sent: with one try left, or with a counter the card
// does not say, it is wiped and not sent.
func (s *Service) meetPIN(ctx context.Context, method string, sess *session, k *slotKey) *connect.Error {
	if k.pin == piv.PINNever || (k.pin == piv.PINOnce && sess.verified) {
		return nil
	}
	if s.hold == keyv1alpha1.PinHold_PIN_HOLD_SESSION && s.d.now().Sub(s.used) > s.idle {
		s.lockLocked("the PIN held for the session reached its idle time")
	}
	pin, ok := s.pin.get()
	if !ok {
		return s.refuse(ctx, method, connect.CodeFailedPrecondition, reasonLocked, "")
	}
	defer clear(pin)
	retries, verified, err := s.pinCounter(sess)
	switch {
	case err != nil && piv.SW(err) == 0:
		return s.cardFailed(ctx, method, err)
	case err == nil && !verified && retries == 0:
		return s.dropPIN(ctx, method, reasonBlocked, "pin_blocked: no try of the PIN is left; the held PIN is wiped and was not sent: unblock the PIN, then Unlock again")
	case err != nil || verified || retries == 1:
		return s.dropPIN(ctx, method, reasonRetries, "pin_retries: the card has one try left, or does not say how many; the held PIN is wiped and was not sent: Unlock again")
	}
	if err := sess.card.Verify(pin, s.budget); err != nil {
		var pe *piv.PINError
		if errors.As(err, &pe) {
			s.lockLocked("the card refused the held PIN; it is not tried again")
			return s.refuse(ctx, method, connect.CodeFailedPrecondition, reasonLocked, "")
		}
		var ue *piv.UncertainError
		if errors.As(err, &ue) {
			// The card may have counted a try: the same PIN is not sent again.
			s.lockLocked("the card did not say what became of the held PIN")
		}
		return s.cardFailed(ctx, method, err)
	}
	sess.verified = true
	return nil
}

// pinCounter reads how many tries the PIN has left. The card hides the counter while the PIN is verified, so a verification is ended
// first. verified is true only when the card still says so after that. The caller holds the card token.
func (s *Service) pinCounter(sess *session) (retries int, verified bool, err error) {
	retries, verified, err = sess.card.PINStatus(s.budget)
	if err != nil || !verified {
		return retries, verified, err
	}
	sess.verified = false
	if err := sess.card.EndVerification(s.budget); err != nil {
		return 0, false, err
	}
	return sess.card.PINStatus(s.budget)
}

// dropPIN wipes the held PIN that the driver does not send, and refuses with the reason and a fixed text that says what to do. The text
// is the message of the error in place of the bare reason; it holds no value.
func (s *Service) dropPIN(ctx context.Context, method, reason, text string) *connect.Error {
	s.lockLocked("the held PIN is not sent: " + reason)
	refused := s.refuse(ctx, method, connect.CodeFailedPrecondition, reason, "")
	cerr := connect.NewError(refused.Code(), errors.New(text))
	for _, d := range refused.Details() {
		cerr.AddDetail(d)
	}
	return cerr
}

// afterAlways ends what a PIN serves after an operation of a key with the PIN policy always: a PIN for one operation is wiped; a PIN held
// for the session counts its idle time from now. The caller holds the card token.
func (s *Service) afterAlways() {
	if s.hold == keyv1alpha1.PinHold_PIN_HOLD_SESSION {
		s.used = s.d.now()
		s.armIdle()
		return
	}
	if s.pin.held() {
		s.pin.wipe()
		s.log().Info("the PIN served one operation of a key with the PIN policy always, and is wiped")
	}
}

// lockLocked wipes the PIN. The caller holds the card token.
func (s *Service) lockLocked(why string) {
	s.stopIdle()
	if s.pin.held() {
		s.log().Warn("the PIN is wiped: the driver is locked", "why", why)
	}
	s.pin.wipe()
	s.hold = keyv1alpha1.PinHold_PIN_HOLD_UNSPECIFIED
}

// armIdle wipes a PIN held for the session when its idle time has passed with no operation, on the real clock.
func (s *Service) armIdle() {
	s.idleMu.Lock()
	defer s.idleMu.Unlock()
	if s.idleTimer != nil {
		s.idleTimer.Stop()
	}
	s.idleTimer = time.AfterFunc(s.idle, s.expireIdle)
}

// expireIdle wipes a PIN held for the session whose idle time has passed: what the timer runs.
func (s *Service) expireIdle() {
	s.card <- struct{}{}
	defer func() { <-s.card }()
	if !s.closed {
		s.expirePIN()
	}
}

// expirePIN is expireIdle for the holder of the card token.
func (s *Service) expirePIN() {
	if s.hold == keyv1alpha1.PinHold_PIN_HOLD_SESSION && s.d.now().Sub(s.used) >= s.idle {
		s.lockLocked("the PIN held for the session reached its idle time")
	}
}

func (s *Service) stopIdle() {
	s.idleMu.Lock()
	defer s.idleMu.Unlock()
	if s.idleTimer != nil {
		s.idleTimer.Stop()
		s.idleTimer = nil
	}
}

// Attest returns the attestation of the key of a purpose: the slot certificate the card made when the key was adopted, and the card's
// attestation certificate that signed it.
func (s *Service) Attest(ctx context.Context, req *connect.Request[keyv1alpha1.AttestRequest]) (*connect.Response[keyv1alpha1.AttestResponse], error) {
	name := req.Msg.GetPurpose()
	if _, ok := s.planFor(name); !ok {
		return nil, s.refuse(ctx, "Attest", connect.CodeInvalidArgument, reasonPurpose, "purpose")
	}
	release, cerr := s.enter(ctx, "Attest")
	if cerr != nil {
		return nil, cerr
	}
	defer release()
	sess, cerr := s.session(ctx, "Attest")
	if cerr != nil {
		return nil, cerr
	}
	k, cerr := s.keyOf(ctx, "Attest", sess, name)
	if cerr != nil {
		return nil, cerr
	}
	if k == nil {
		return nil, s.refuse(ctx, "Attest", connect.CodeNotFound, reasonAbsent, "purpose")
	}
	return connect.NewResponse(&keyv1alpha1.AttestResponse{Attestation: k.attestation, AttestationSigner: s.signer}), nil
}

// VerifyAttestation reads the attestation of a key of another card against the vendor's pinned certificates: it must chain, be of a key a
// card generated, state its facts and a firmware at or above the floor.
func (s *Service) VerifyAttestation(ctx context.Context, req *connect.Request[keyv1alpha1.VerifyAttestationRequest]) (*connect.Response[keyv1alpha1.VerifyAttestationResponse], error) {
	ev, err := s.d.verifier.VerifyDER(req.Msg.GetAttestation(), req.Msg.GetAttestationSigner())
	if err != nil {
		s.log().Warn("attestation refused", "error", err.Error())
		return nil, s.refuse(ctx, "VerifyAttestation", connect.CodeInvalidArgument, reasonAttestation, "attestation")
	}
	if !ev.Generated || !ev.HasFirmware || !ev.HasSerial || !ev.HasSlot || !ev.HasPolicy || !atLeast(ev.Firmware, FirmwareFloor) {
		return nil, s.refuse(ctx, "VerifyAttestation", connect.CodeInvalidArgument, reasonAttestation, "attestation")
	}
	spki, err := x509.MarshalPKIXPublicKey(ev.PublicKey)
	if err != nil {
		return nil, s.refuse(ctx, "VerifyAttestation", connect.CodeInvalidArgument, reasonAttestation, "attestation")
	}
	return connect.NewResponse(&keyv1alpha1.VerifyAttestationResponse{SpkiDer: spki, Slot: fmt.Sprintf("%02x", ev.Slot),
		PinPolicy: policyWord(int(ev.PIN), []string{"never", "once", "always"}), TouchPolicy: policyWord(int(ev.Touch), []string{"never", "always", "cached"}),
		Serial: ev.Serial}), nil
}

func policyWord(v int, words []string) string {
	if v < 1 || v > len(words) {
		return ""
	}
	return words[v-1]
}
