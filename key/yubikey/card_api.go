package yubikey

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	cardv1alpha1 "atoom.id/key/gen/atoom/key/card/v1alpha1"
)

// CardSetup is the card service in Go, for a host in the driver's own process: the same calls as CardService, with the same rules, the
// same implementation and no Protobuf message between (docs/card-service.md, "The calls in Go").
//
// PIN, PUK and management key are byte slices, which the host can keep in locked memory from start to end. THE CALLER OWNS THEM: the
// driver never writes them, keeps no reference to them after the call returns, and the caller wipes them. Every copy that the driver
// makes and can wipe, it wipes before the call returns, also on an error and on a panic; what it cannot wipe is on the page under
// "Secrets". A caller does not change a slice while its call runs.
//
// Every error that a method returns is a *CardError. It says why, whether the command that changes the card was sent, whether a try may
// have been spent and whether the card may have changed. Nothing is ever repeated.
type CardSetup interface {
	Describe(ctx context.Context) (CardDescription, error)

	ChangePin(ctx context.Context, current, next []byte, allowLastTry bool) error
	ChangePuk(ctx context.Context, current, next []byte, allowLastTry bool) error
	// CheckPuk proves a PUK and leaves its value as it is. nil: it is the card's PUK, and the PUK has all its tries again. A wrong one
	// spends a try (ErrCardWrongSecret).
	CheckPuk(ctx context.Context, puk []byte, allowLastTry bool) error
	UnblockPin(ctx context.Context, puk, next []byte, allowLastTry bool) error

	SetManagementKey(ctx context.Context, current, next []byte) error
	// CheckManagementKey says whether a key is the card's. A wrong key is an answer and not an error.
	CheckManagementKey(ctx context.Context, key []byte) (CardKeyCheck, error)

	MakeKey(ctx context.Context, purpose string, managementKey []byte) (CardNewKey, error)
	DeleteKey(ctx context.Context, slot string, expectedSPKI, managementKey []byte) error

	WriteCertificate(ctx context.Context, w CardCertificateWrite, managementKey []byte) error
	ReadCertificate(ctx context.Context, slot string) ([]byte, error)
	ReadUnacceptedAttestation(ctx context.Context, slot string) (CardUnaccepted, error)
}

// CardSetup returns the card service in Go, or ErrCardOff.
func (s *Service) CardSetup() (CardSetup, error) {
	if s.admin == nil {
		return nil, ErrCardOff
	}
	return cardSetup{cardCalls{s: s}}, nil
}

// CardAnswer is what the card says to a question of yes or no.
type CardAnswer int32

// The answers. The zero value is none of them.
const (
	CardNotReported = CardAnswer(cardv1alpha1.Answer_ANSWER_NOT_REPORTED)
	CardYes         = CardAnswer(cardv1alpha1.Answer_ANSWER_YES)
	CardNo          = CardAnswer(cardv1alpha1.Answer_ANSWER_NO)
)

// CardDescription is the state of the card (DescribeResponse of the contract).
type CardDescription struct {
	Serial        uint32
	Firmware      string // "5.8.0"
	PIN, PUK      CardSecretState
	ManagementKey CardManagementKeyState
	Slots         []CardSlot // the 24 key slots
}

// CardSecretState is what the card says of the PIN or the PUK.
type CardSecretState struct {
	Factory    CardAnswer
	TriesLeft  int // -1: not reported; 0: blocked
	TriesTotal int // -1: not reported
}

// CardManagementKeyState is what the card says of the management key.
type CardManagementKeyState struct {
	Factory, Touch CardAnswer
	Algorithm      string // "AES-192"; "not_reported" when the card does not say
}

// CardSlot is what the card says of one key slot, as SlotState of the contract.
type CardSlot struct {
	Slot                   string
	Key                    CardAnswer
	Algorithm              string
	PINPolicy, TouchPolicy string
	Origin                 string
	SPKI                   []byte
	Purpose                string
	Served                 bool
}

// CardKeyResult is the answer to CheckManagementKey.
type CardKeyResult int32

// The results. The zero value is none of them.
const (
	CardKeyRight             = CardKeyResult(cardv1alpha1.ManagementKeyCheck_MANAGEMENT_KEY_CHECK_RIGHT)
	CardKeyWrong             = CardKeyResult(cardv1alpha1.ManagementKeyCheck_MANAGEMENT_KEY_CHECK_WRONG)
	CardKeyWrongOrNotTouched = CardKeyResult(cardv1alpha1.ManagementKeyCheck_MANAGEMENT_KEY_CHECK_WRONG_OR_NOT_TOUCHED)
)

// CardKeyCheck is what CheckManagementKey found.
type CardKeyCheck struct {
	Result CardKeyResult
	Waited time.Duration // how long the card took to answer
}

// CardNewKey is a key that MakeKey made and the driver serves.
type CardNewKey struct {
	SPKI                   []byte
	KeyID                  string
	Slot                   string
	PINPolicy, TouchPolicy string
	// Attestation is the certificate that the card made for the key, and AttestationSigner the card's attestation certificate (slot f9)
	// that signed it, both DER. They are what the driver read and checked before it adopted the key.
	Attestation, AttestationSigner []byte
}

// CardCertificateWrite says what WriteCertificate does to the certificate object of a slot.
type CardCertificateWrite struct {
	Slot        string
	Certificate []byte // the host's octets; empty only with Remove
	Replace     bool   // overwrite an object that is there
	Remove      bool
}

// CardAttestationFailure is the part of the driver's check of a key that failed.
type CardAttestationFailure int32

// The failures (docs/card-service.md, "A key that the driver does not accept").
const (
	CardFailureChain      = CardAttestationFailure(cardv1alpha1.AttestationFailure_ATTESTATION_FAILURE_CHAIN)
	CardFailureStatement  = CardAttestationFailure(cardv1alpha1.AttestationFailure_ATTESTATION_FAILURE_STATEMENT)
	CardFailureUnreadable = CardAttestationFailure(cardv1alpha1.AttestationFailure_ATTESTATION_FAILURE_UNREADABLE)
	CardFailureNoneNow    = CardAttestationFailure(cardv1alpha1.AttestationFailure_ATTESTATION_FAILURE_NONE_NOW)
)

// CardUnaccepted is the attestation of a key that the driver does not serve. NOTHING in it is accepted.
type CardUnaccepted struct {
	Attestation, Signer []byte
	Failure             CardAttestationFailure
}

// CardChange says how far a refused call came with the ONE command of the call that can change the card or spend a try: CHANGE
// REFERENCE DATA, RESET RETRY COUNTER, SET MANAGEMENT KEY, GENERATE, DELETE KEY or PUT DATA. Reading the card (the counters of tries,
// metadata, objects, attestations) and authenticating the management key, which has no counter, do not count.
type CardChange int32

// The changes.
const (
	// CardNotSent: the command was not sent. The card has the values, keys, objects and counters that it had.
	CardNotSent = CardChange(cardv1alpha1.CardChange_CARD_CHANGE_NOT_SENT)
	// CardAnswered: the card answered; exactly the named parts changed, often none.
	CardAnswered = CardChange(cardv1alpha1.CardChange_CARD_CHANGE_ANSWERED)
	// CardUnknown: the command was given to the reader and no usable answer came: each named part is as before or as after.
	CardUnknown = CardChange(cardv1alpha1.CardChange_CARD_CHANGE_UNKNOWN)
)

// CardPart is a part of the card that a call changes.
type CardPart int32

// The parts.
const (
	CardPartPIN           = CardPart(partPIN)
	CardPartPINTries      = CardPart(partPINTries)
	CardPartPUK           = CardPart(partPUK)
	CardPartPUKTries      = CardPart(partPUKTries)
	CardPartManagementKey = CardPart(partManagement)
	CardPartKey           = CardPart(partKey)
	CardPartCertificate   = CardPart(partCertificate)
)

// The kinds of a refusal that a host acts on: errors.Is(err, ErrCardOutcomeUnknown), and so on. One error can be of several.
var (
	// ErrCardWrongSecret: the card compared the PIN, the PUK or the management key that was sent and refused it. TriesLeft says what
	// is left of a PIN or a PUK. A card that answers "blocked" to a value compared nothing: that is ErrCardBlocked only.
	ErrCardWrongSecret = errors.New("yubikey: the card refused the PIN, the PUK or the management key")
	// ErrCardBlocked: no try of the PIN or the PUK is left, found before anything was sent or by the refusal of the last one.
	ErrCardBlocked = errors.New("yubikey: the PIN or the PUK is blocked")
	// ErrCardTooFewTries: one try is left, or the card does not say how many, and the call did not allow the last one. Nothing was sent.
	ErrCardTooFewTries = errors.New("yubikey: too few tries are left: nothing was sent")
	// ErrCardNoTouch: the management key was refused by a card that wants a touch: nobody touched it in time, or the key is wrong. The
	// card gives one answer for both; Waited tells a person which it likely was.
	ErrCardNoTouch = errors.New("yubikey: no touch in time, or a wrong management key")
	// ErrCardValue: a new PIN, PUK or management key that the driver or the card does not take. For CheckPuk the card's own rule refused
	// the value as a new one, and nothing says whether it is the PUK.
	ErrCardValue = errors.New("yubikey: the value is not taken")
	// ErrCardGone: the card could not be reached: it is gone, the transport failed, or another process holds the reader. When the
	// card was looked for and not found, the error is also ErrNoCard.
	ErrCardGone = errors.New("yubikey: the card cannot be reached")
	// ErrCardAbsent: there is no certificate or key there, in the slot that the call names (reason absent).
	ErrCardAbsent = errors.New("yubikey: nothing there")
	// ErrCardOutcomeUnknown: the command was sent and no usable answer came: nobody knows whether the card changed. Read the card back:
	// for a new PIN or PUK try the new value (CheckPuk, Unlock), then the old one. With one try left, do not spend it on a guess:
	// either value may be the wrong one, and the PUK is then blocked for good.
	ErrCardOutcomeUnknown = errors.New("yubikey: it is unknown whether the card changed")
)

// CardError is the refusal of a call of the card service or of Unlocker. It holds no secret. Of a card call it is the same refusal
// that a remote caller gets as a Connect error with the details Refusal and CardOutcome; a remote caller of the unlock service gets
// the reason and the field, and no outcome. For Unlock the command that may spend a try is VERIFY.
type CardError struct {
	wire    *connect.Error
	outcome *cardv1alpha1.CardOutcome
	// cause is why the caller's context ended, on a refusal that says it did, or why the search for the card failed.
	cause error
	// uncompared: the card answered "blocked" to the value that was sent, so it did not compare it.
	uncompared bool
}

func (e *CardError) Error() string {
	s := "yubikey: refused: " + e.Reason()
	if f := e.Field(); f != "" {
		s += " (" + f + ")"
	}
	if e.Change() == CardUnknown {
		s += "; it is unknown whether the card changed"
	}
	return s
}

// Reason is the word of the refusal (docs/card-service.md, "Refusals").
func (e *CardError) Reason() string {
	r, _ := refusal.Reason(e.wire)
	return r
}

// Field is the field at fault as the contract names it, or "".
func (e *CardError) Field() string {
	f, _ := refusal.FieldPath(e.wire)
	return f
}

// Change says how far the call came with the command that changes the card.
func (e *CardError) Change() CardChange { return CardChange(e.outcome.GetChange()) }

// Parts are what changed (CardAnswered) or may have changed (CardUnknown).
func (e *CardError) Parts() []CardPart {
	out := make([]CardPart, len(e.outcome.GetParts()))
	for i, p := range e.outcome.GetParts() {
		out[i] = CardPart(p)
	}
	return out
}

// Sent says that the command of the call that can change the card or spend a try was given to the reader (see CardChange). false: it
// was not, and the card is as it was. true does not prove that the card got it: with Change CardUnknown nobody knows.
func (e *CardError) Sent() bool { return e.Change() != CardNotSent }

// MayHaveSpentTry says that a try of the PIN or of the PUK was spent, or may have been.
func (e *CardError) MayHaveSpentTry() bool {
	return slices.ContainsFunc(e.Parts(), func(p CardPart) bool { return p == CardPartPINTries || p == CardPartPUKTries })
}

// MayHaveChanged says that something the card holds (the PIN, the PUK, the management key, a key or a certificate object) changed, or
// may have. A counter of tries is not counted here: MayHaveSpentTry is for that.
func (e *CardError) MayHaveChanged() bool {
	return slices.ContainsFunc(e.Parts(), func(p CardPart) bool { return p != CardPartPINTries && p != CardPartPUKTries })
}

// TriesLeft is the number of tries left of the PIN or the PUK that the call sent; false when the card did not say.
func (e *CardError) TriesLeft() (int, bool) {
	if e.outcome.TriesLeft == nil {
		return 0, false
	}
	return int(e.outcome.GetTriesLeft()), true
}

// Waited is how long the card took to refuse the management key; 0 for every other refusal.
func (e *CardError) Waited() time.Duration {
	return time.Duration(e.outcome.GetWaitedMs()) * time.Millisecond
}

// Is matches the kinds of a refusal (ErrCardWrongSecret and the others), so that a host tells them apart without reading a text. A
// refusal because the caller's context ended also matches what that context said: context.Canceled or context.DeadlineExceeded.
func (e *CardError) Is(target error) bool {
	reason := e.Reason()
	switch target {
	case ErrCardWrongSecret:
		switch reason {
		case reasonPIN, reasonPUK, reasonManagementKey:
			return e.wire.Code() == connect.CodePermissionDenied
		case reasonBlocked, reasonPUKBlocked:
			return e.Sent() && !e.uncompared // the value was sent, compared, and was the last try
		}
	case ErrCardBlocked:
		return reason == reasonBlocked || reason == reasonPUKBlocked
	case ErrCardTooFewTries:
		return reason == reasonRetries || reason == reasonPUKRetries
	case ErrCardNoTouch:
		return reason == reasonManagementOrTouch
	case ErrCardValue:
		return reason == reasonValue
	case ErrCardGone:
		return reason == reasonCard || reason == reasonInterfaceBusy
	case ErrCardOutcomeUnknown:
		return e.Change() == CardUnknown
	case ErrCardAbsent:
		return reason == reasonAbsent
	case context.Canceled, context.DeadlineExceeded, ErrNoCard, ErrFirmwareFloor:
		return errors.Is(e.cause, target)
	}
	return false
}

// cardSetup is CardSetup over cardCalls: it turns the messages of an answer into Go values, and holds no rule.
type cardSetup struct{ c cardCalls }

// asError keeps a nil *CardError from becoming an error that is not nil.
func asError(cerr *CardError) error {
	if cerr == nil {
		return nil
	}
	return cerr
}

func (s cardSetup) Describe(ctx context.Context) (CardDescription, error) {
	res, cerr := s.c.describe(ctx)
	if cerr != nil {
		return CardDescription{}, cerr
	}
	number := func(n *int32) int {
		if n == nil {
			return -1
		}
		return int(*n)
	}
	secret := func(st *cardv1alpha1.SecretState) CardSecretState {
		return CardSecretState{Factory: CardAnswer(st.GetFactory()), TriesLeft: number(st.TriesLeft), TriesTotal: number(st.TriesTotal)}
	}
	mk := res.GetManagementKey()
	d := CardDescription{Serial: res.GetSerial(), Firmware: res.GetFirmware(), PIN: secret(res.GetPin()), PUK: secret(res.GetPuk()),
		ManagementKey: CardManagementKeyState{Factory: CardAnswer(mk.GetFactory()), Touch: CardAnswer(mk.GetTouch()), Algorithm: mk.GetAlgorithm()}}
	for _, st := range res.GetSlots() {
		d.Slots = append(d.Slots, CardSlot{Slot: st.GetSlot(), Key: CardAnswer(st.GetKey()), Algorithm: st.GetAlgorithm(),
			PINPolicy: st.GetPinPolicy(), TouchPolicy: st.GetTouchPolicy(), Origin: st.GetOrigin(), SPKI: st.GetSpkiDer(),
			Purpose: st.GetPurpose(), Served: st.GetServed()})
	}
	return d, nil
}

func (s cardSetup) ChangePin(ctx context.Context, current, next []byte, allowLastTry bool) error {
	return asError(s.c.changePin(ctx, current, next, allowLastTry))
}

func (s cardSetup) ChangePuk(ctx context.Context, current, next []byte, allowLastTry bool) error {
	return asError(s.c.changePuk(ctx, current, next, allowLastTry))
}

func (s cardSetup) CheckPuk(ctx context.Context, puk []byte, allowLastTry bool) error {
	return asError(s.c.checkPuk(ctx, puk, allowLastTry))
}

func (s cardSetup) UnblockPin(ctx context.Context, puk, next []byte, allowLastTry bool) error {
	return asError(s.c.unblockPin(ctx, puk, next, allowLastTry))
}

func (s cardSetup) SetManagementKey(ctx context.Context, current, next []byte) error {
	return asError(s.c.setManagementKey(ctx, current, next))
}

func (s cardSetup) CheckManagementKey(ctx context.Context, key []byte) (CardKeyCheck, error) {
	res, cerr := s.c.checkManagementKey(ctx, key)
	if cerr != nil {
		return CardKeyCheck{}, cerr
	}
	return CardKeyCheck{Result: CardKeyResult(res.GetResult()), Waited: time.Duration(res.GetWaitedMs()) * time.Millisecond}, nil
}

func (s cardSetup) MakeKey(ctx context.Context, purpose string, managementKey []byte) (CardNewKey, error) {
	res, cerr := s.c.makeKeyOf(ctx, purpose, managementKey)
	if cerr != nil {
		return CardNewKey{}, cerr
	}
	// The bytes are the driver's own: the caller gets a copy.
	return CardNewKey{SPKI: bytes.Clone(res.GetSpkiDer()), KeyID: res.GetKeyId(), Slot: res.GetSlot(),
		PINPolicy: res.GetPinPolicy(), TouchPolicy: res.GetTouchPolicy(),
		Attestation: bytes.Clone(res.GetAttestation()), AttestationSigner: bytes.Clone(res.GetAttestationSigner())}, nil
}

func (s cardSetup) DeleteKey(ctx context.Context, slot string, expectedSPKI, managementKey []byte) error {
	return asError(s.c.deleteKey(ctx, slot, expectedSPKI, managementKey))
}

func (s cardSetup) WriteCertificate(ctx context.Context, w CardCertificateWrite, managementKey []byte) error {
	return asError(s.c.writeCertificate(ctx, w.Slot, w.Certificate, w.Replace, w.Remove, managementKey))
}

func (s cardSetup) ReadCertificate(ctx context.Context, slot string) ([]byte, error) {
	b, cerr := s.c.readCertificate(ctx, slot)
	if cerr != nil {
		return nil, cerr
	}
	return b, nil
}

func (s cardSetup) ReadUnacceptedAttestation(ctx context.Context, slot string) (CardUnaccepted, error) {
	res, cerr := s.c.readUnaccepted(ctx, slot)
	if cerr != nil {
		return CardUnaccepted{}, cerr
	}
	return CardUnaccepted{Attestation: bytes.Clone(res.GetUnacceptedAttestation()), Signer: bytes.Clone(res.GetUnacceptedAttestationSigner()),
		Failure: CardAttestationFailure(res.GetFailure())}, nil
}
