package yubikey

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/codec"
	cardv1alpha1 "atoom.id/key/gen/atoom/key/card/v1alpha1"
	"atoom.id/key/gen/atoom/key/card/v1alpha1/cardv1alpha1connect"
	"atoom.id/key/keyid"
	"atoom.id/key/yubikey/internal/piv"
)

// CardOptions turns on the card service (record 0066, docs/card-service.md) and says who may use it.
type CardOptions struct {
	// Allow is the host's rule: it is asked first in every call, before the fields of the request are looked at and before the card, and an
	// error refuses the call. A request that the handler does not read (not binary Protobuf, compressed, too large) is refused before it.
	// Required: there is no default. The driver logs that a call was refused and never the text of the error.
	Allow func(context.Context, CardCall) error
	// StartWithRefusedKeys starts the driver although a declared slot holds a key that it does not adopt (an imported one, one with other
	// policies, one of another card): the purpose is left absent and the journal says why, as in a later session. It is for the host
	// that wants to Describe such a card and delete the key. The default refuses the start.
	StartWithRefusedKeys bool
}

// CardCall is what the host's rule decides about. It holds no secret.
type CardCall struct {
	Verb    string // the method of CardService: Describe, ChangePin, ...
	Slot    string // the slot the request names, as it was sent; empty when it names none
	Purpose string // the purpose of MakeKey, as it was sent
	LastTry bool   // the caller asks to send a PIN or a PUK also on its last try: a wrong one blocks it
}

// ErrCardRule is a start with the card service on and no rule.
var ErrCardRule = errors.New("yubikey: the card service needs the host's rule (CardOptions.Allow): there is no default")

// ErrCardOff is a CardHandler of a driver whose host did not turn the card service on.
var ErrCardOff = errors.New("yubikey: the card service is off: the host did not set Options.Card")

// The reasons of the card service, besides those of the key port and of the unlock service.
const (
	reasonCaller            = "caller"                  // the host's rule refused the call
	reasonSlot              = "slot"                    // not one of the 24 key slots; the attestation slot f9 is none
	reasonValue             = "value"                   // a new PIN, PUK or management key that is not taken
	reasonPUK               = "puk"                     // the card refused the PUK
	reasonPUKBlocked        = "puk_blocked"             // no try of the PUK is left
	reasonPUKRetries        = "puk_retries"             // one try of the PUK is left, or the card does not say how many
	reasonNotBlocked        = "pin_not_blocked"         // UnblockPin on a card whose PIN is not blocked
	reasonManagementKey     = "management_key"          // the management key is wrong
	reasonManagementOrTouch = "management_key_or_touch" // it is wrong, or nobody touched the card
	reasonManagementType    = "management_key_type"     // the management key of the card is not AES-192
	reasonOccupied          = "occupied"                // the slot holds a key, or a certificate object
	reasonExpectedKey       = "expected_key"            // the slot holds another key than the caller expects
	reasonFirmware          = "firmware"                // the card is older than the command
	reasonCertificate       = "certificate"             // the octets do not fit, or the object is not of the plain form
	reasonServed            = "served"                  // ReadUnacceptedAttestation of a key that the driver serves
)

// The factory PIN and PUK (docs/card-service.md cites the vendor's page): never taken as a new value.
var (
	factoryPINValue = []byte("123456")
	factoryPUKValue = []byte("12345678")
)

// The parts of the card, short.
const (
	partPIN         = cardv1alpha1.CardPart_CARD_PART_PIN
	partPINTries    = cardv1alpha1.CardPart_CARD_PART_PIN_TRIES
	partPUK         = cardv1alpha1.CardPart_CARD_PART_PUK
	partPUKTries    = cardv1alpha1.CardPart_CARD_PART_PUK_TRIES
	partManagement  = cardv1alpha1.CardPart_CARD_PART_MANAGEMENT_KEY
	partKey         = cardv1alpha1.CardPart_CARD_PART_KEY
	partCertificate = cardv1alpha1.CardPart_CARD_PART_CERTIFICATE
)

// cardReadLimit is the most octets of one request of the card service: the largest, a certificate with its management key, takes about a
// fifth of it. envelopeHeader is what gRPC and gRPC-Web put before the message in the body.
const (
	cardReadLimit  = 16 << 10
	envelopeHeader = 5
)

// cardContentTypes are the content types of a unary call with a binary Protobuf message: Connect, gRPC and gRPC-Web.
var cardContentTypes = []string{"application/proto", "application/grpc", "application/grpc+proto", "application/grpc-web", "application/grpc-web+proto"}

// errEncoding is the answer to a request in any other encoding. Its text is fixed: nothing of the request is in it.
var errEncoding = errors.New("yubikey: the card service takes binary Protobuf messages only (Connect, gRPC or gRPC-Web with proto)")

// CardHandler returns the Connect handler of the card service, or ErrCardOff. A host mounts it apart from the key-store service, where
// only who sets up cards reaches it, and never on an address that others reach: the requests carry a PIN, a PUK and a management key.
//
// It takes binary Protobuf messages only, uncompressed, and reads at most 16 KiB of a request, whatever opts say; a host may set a lower
// limit with connect.WithReadMaxBytes. A JSON request is refused before its body is read: a decoder of JSON repeats in its error what
// it could not read, which here is a secret.
func (s *Service) CardHandler(opts ...connect.HandlerOption) (string, http.Handler, error) {
	if s.admin == nil {
		return "", nil, ErrCardOff
	}
	binaryOnly := func(ctx context.Context, spec connect.Spec, _ connect.Peer, header http.Header) (context.Context, error) {
		if !slices.Contains(cardContentTypes, header.Get("Content-Type")) {
			s.log().Warn("refused: a request that is not binary Protobuf", "procedure", spec.Procedure)
			return nil, connect.NewError(connect.CodeInvalidArgument, errEncoding)
		}
		return ctx, nil
	}
	all := append([]connect.HandlerOption{connect.WithReadMaxBytes(cardReadLimit)}, opts...)
	// After the host's options, so that none of them undoes these. Without compression the body is the message, so that the bound on the
	// body below is one on the message too, also for a host that set a higher limit, or none.
	all = append(all, connect.WithCompression("gzip", nil, nil), connect.WithRequestGate(binaryOnly))
	path, h := cardv1alpha1connect.NewCardServiceHandler(cardService{s: s}, codec.HandlerOptions(all...)...)
	return path, http.MaxBytesHandler(h, cardReadLimit+envelopeHeader), nil
}

// cardService implements the card service over a Service.
//
// Every call has one shape: the host's rule; the request, with its secrets moved to locked memory; the card token, as every call of the
// key port takes it; what the card says of itself; the management key, when the call needs it; and last the one command that changes the
// card, sent once. After a call that sent a secret the card is powered on anew (renew), so that nothing it authenticated outlives it.
type cardService struct {
	cardv1alpha1connect.UnimplementedCardServiceHandler
	s *Service
}

// The outcomes of a refusal.
func notSent() *cardv1alpha1.CardOutcome {
	return &cardv1alpha1.CardOutcome{Change: cardv1alpha1.CardChange_CARD_CHANGE_NOT_SENT}
}

func answered(parts ...cardv1alpha1.CardPart) *cardv1alpha1.CardOutcome {
	return &cardv1alpha1.CardOutcome{Change: cardv1alpha1.CardChange_CARD_CHANGE_ANSWERED, Parts: parts}
}

func unknown(parts ...cardv1alpha1.CardPart) *cardv1alpha1.CardOutcome {
	return &cardv1alpha1.CardOutcome{Change: cardv1alpha1.CardChange_CARD_CHANGE_UNKNOWN, Parts: parts}
}

// with adds the outcome to a refusal.
func with(cerr *connect.Error, out *cardv1alpha1.CardOutcome) *connect.Error {
	if d, err := connect.NewErrorDetail(out); err == nil {
		cerr.AddDetail(d)
	}
	return cerr
}

// deny is a refusal before any command that changes the card.
func (c cardService) deny(ctx context.Context, verb string, code connect.Code, reason, field string) *connect.Error {
	return with(c.s.refuse(ctx, verb, code, reason, field), notSent())
}

// allow asks the host's rule.
func (c cardService) allow(ctx context.Context, call CardCall) *connect.Error {
	if err := c.s.admin.Allow(ctx, call); err != nil {
		return c.deny(ctx, call.Verb, connect.CodePermissionDenied, reasonCaller, "")
	}
	return nil
}

// hold moves secrets of a request into locked memory, a page each, and clears the slices of the request. free wipes them.
func (c cardService) hold(ctx context.Context, verb string, secrets ...[]byte) (held []*secretMemory, free func(), cerr *connect.Error) {
	free = func() {
		for _, m := range held {
			m.release()
		}
	}
	defer func() {
		for _, b := range secrets {
			clear(b)
		}
	}()
	for _, b := range secrets {
		m := &secretMemory{}
		if err := m.set(b); err != nil {
			free()
			c.s.log().Error("the call is refused: a secret cannot be held in locked memory", "method", verb, "error", err.Error())
			return nil, nil, c.deny(ctx, verb, connect.CodeFailedPrecondition, reasonMemory, "")
		}
		held = append(held, m)
	}
	return held, free, nil
}

// take admits a call to the card and gives its session. release gives the card back.
func (c cardService) take(ctx context.Context, verb string) (sess *session, release func(), cerr *connect.Error) {
	release, cerr = c.s.enter(ctx, verb)
	if cerr != nil {
		return nil, nil, with(cerr, notSent())
	}
	sess, cerr = c.s.session(ctx, verb)
	if cerr != nil {
		release()
		return nil, nil, with(cerr, notSent())
	}
	return sess, release, nil
}

// failed maps an error of the card that has no refusal of its own. parts are what the command that failed changes; none for a command
// that changes nothing.
//
// An *piv.UncertainError is the outcome "unknown": the command was sent and nobody knows what became of it. An error with no status word
// (the card pulled out, a transport that failed, an answer that is no answer) and an unknown outcome end the session: the PIN is wiped and
// the next call finds the card again. Nothing is repeated.
func (c cardService) failed(ctx context.Context, verb string, err error, out *cardv1alpha1.CardOutcome, parts ...cardv1alpha1.CardPart) *connect.Error {
	s := c.s
	var ue *piv.UncertainError
	uncertain := errors.As(err, &ue)
	code, reason := connect.CodeInternal, reasonStore
	if piv.SW(err) == 0 {
		code, reason = connect.CodeUnavailable, reasonCard
		out = notSent() // of a command in parts, the last part was not given to the reader
	}
	if uncertain {
		out = unknown(parts...)
	}
	if (uncertain || piv.SW(err) == 0) && s.sess != nil {
		s.drop(verb, err)
	} else {
		s.log().Error("the card failed", "method", verb, "error", err.Error())
	}
	return with(s.refuse(ctx, verb, code, reason, ""), out)
}

// renew ends what a call authenticated: it powers the card on anew and selects PIV. The PIN that the driver holds stays and is given to
// the card again when a key needs it. A SELECT alone would not do: SP 800-73-4 leaves the security status as it is when the selected
// application is selected again. A card that cannot be renewed is dropped; what the call answers stays true.
func (c cardService) renew(verb string) {
	s := c.s
	if s.sess == nil {
		return
	}
	s.sess.verified = false
	_, err := s.sess.reader.PowerOn(s.budget)
	if err == nil {
		err = s.sess.card.Select(s.budget)
	}
	if err != nil {
		s.drop(verb, err)
	}
}

// ready says whether the caller is still there. It is asked right before the one command that changes the card: once that is sent the
// driver waits for the card whatever the caller does.
func (c cardService) ready(ctx context.Context, verb string) *connect.Error {
	if ctx.Err() != nil {
		return c.deny(ctx, verb, connect.CodeCanceled, reasonCanceled, "")
	}
	return nil
}

// done logs a call that changed the card.
func (c cardService) done(verb string, args ...any) {
	c.s.log().Info("the card was changed", append([]any{"method", verb}, args...)...)
}

// secretValue is a PIN or a PUK that the caller says is on the card: 6 to 8 octets, not ending in the padding of the wire.
func secretValue(b []byte) bool {
	return len(b) >= pinMin && len(b) <= pinMax && b[len(b)-1] != 0xFF
}

// newValue is a PIN or a PUK that the driver sets: 6 to 8 printable ASCII characters, neither the current value nor a factory one.
func newValue(next, current, factory []byte) bool {
	if len(next) < pinMin || len(next) > pinMax || bytes.Equal(next, current) || bytes.Equal(next, factory) {
		return false
	}
	for _, b := range next {
		if b < 0x20 || b > 0x7E {
			return false
		}
	}
	return true
}

// tries reads how many tries the PIN or the PUK has left; -1 when the card does not say.
func (c cardService) tries(sess *session, ref byte) (int, error) {
	f, err := sess.card.Facts(ref, c.s.budget)
	switch {
	case err == nil && f.Left != nil:
		return *f.Left, nil
	case err != nil && piv.SW(err) == 0:
		return 0, err
	case ref == piv.RefPUK:
		return -1, nil
	}
	n, verified, err := sess.card.PINStatus(c.s.budget)
	switch {
	case err != nil && piv.SW(err) == 0:
		return 0, err
	case err != nil || verified:
		return -1, nil
	}
	return n, nil
}

// statusTries is the most tries that the status word 63Cx can count: a card that says it has that many may have more.
const statusTries = 15

// triesAfter is the number of tries left that an outcome states, from n as the card's answer counted it. At statusTries the number is
// read from the metadata, which counts to 255; nil, so that the outcome states none, when the card does not give it there.
func (c cardService) triesAfter(sess *session, ref byte, n int) *int32 {
	if n == statusTries {
		f, err := sess.card.Facts(ref, c.s.budget)
		if err != nil || f.Left == nil {
			return nil
		}
		n = *f.Left
	}
	left := int32(min(max(n, 0), 255))
	return &left
}

// secretChange is one of the three calls that send a PIN or a PUK and set a new value.
type secretChange struct {
	verb               string
	ref                byte // the value that is sent, whose tries count
	current, next      []byte
	currentF, nextF    string // the fields
	factory            []byte // the factory value of what is set
	lastTry            bool
	send               func(card *piv.Card, current, next []byte, budget time.Duration) error
	needsBlockedPIN    bool
	changes            []cardv1alpha1.CardPart // what the command changes
	tries              cardv1alpha1.CardPart   // the counter a wrong value spends
	wrong, blocked, on string                  // the reasons: a wrong value, no try left, the last try
}

// run runs one of them: one attempt, never repeated.
func (c cardService) run(ctx context.Context, r secretChange) *connect.Error {
	defer clear(r.current)
	defer clear(r.next)
	if cerr := c.allow(ctx, CardCall{Verb: r.verb, LastTry: r.lastTry}); cerr != nil {
		return cerr
	}
	if !secretValue(r.current) {
		return c.deny(ctx, r.verb, connect.CodeInvalidArgument, r.wrong, r.currentF)
	}
	old := r.current
	if r.needsBlockedPIN {
		old = nil // the PUK is no earlier value of the PIN
	}
	if !newValue(r.next, old, r.factory) {
		return c.deny(ctx, r.verb, connect.CodeInvalidArgument, reasonValue, r.nextF)
	}
	held, free, cerr := c.hold(ctx, r.verb, r.current, r.next)
	if cerr != nil {
		return cerr
	}
	defer free()
	sess, release, cerr := c.take(ctx, r.verb)
	if cerr != nil {
		return cerr
	}
	defer release()
	if r.needsBlockedPIN {
		n, err := c.tries(sess, piv.RefPIN)
		if err != nil {
			return c.failed(ctx, r.verb, err, notSent())
		}
		if n != 0 {
			return c.deny(ctx, r.verb, connect.CodeFailedPrecondition, reasonNotBlocked, "")
		}
	}
	before, err := c.tries(sess, r.ref)
	switch {
	case err != nil:
		return c.failed(ctx, r.verb, err, notSent())
	case before == 0:
		return c.deny(ctx, r.verb, connect.CodeFailedPrecondition, r.blocked, r.currentF)
	case (before == 1 || before < 0) && !r.lastTry:
		// A card that does not say how many tries are left is treated as on its last one.
		return c.deny(ctx, r.verb, connect.CodeFailedPrecondition, r.on, r.currentF)
	}
	if cerr := c.ready(ctx, r.verb); cerr != nil {
		return cerr
	}
	err = r.send(sess.card, held[0].view(), held[1].view(), c.s.touchB)
	defer c.renew(r.verb)
	if err != nil && r.ref == piv.RefPIN {
		// The held PIN is right: sending it later would reset the card's counter, and a caller could guess the PIN here without end.
		c.s.lockLocked("the card refused a change of the PIN")
	}
	var pe *piv.PINError
	switch {
	case err == nil:
		if slices.Contains(r.changes, partPIN) {
			c.s.lockLocked("the PIN of the card was changed")
		}
		c.done(r.verb)
		return nil
	case errors.As(err, &pe):
		out := answered(r.tries)
		out.TriesLeft = c.triesAfter(sess, r.ref, pe.Retries)
		if pe.Retries == 0 {
			return with(c.s.refuse(ctx, r.verb, connect.CodeFailedPrecondition, r.blocked, r.currentF), out)
		}
		return with(c.s.refuse(ctx, r.verb, connect.CodePermissionDenied, r.wrong, r.currentF), out)
	case piv.SW(err) == piv.SWConditions || piv.SW(err) == piv.SWWrongData:
		// The new value does not follow a rule of the card. Whether that spent a try, the card is asked.
		out := answered()
		if after, terr := c.tries(sess, r.ref); terr != nil || after < 0 {
			out = unknown(r.tries)
		} else {
			if after != before {
				out.Parts = append(out.Parts, r.tries)
			}
			out.TriesLeft = c.triesAfter(sess, r.ref, after)
		}
		return with(c.s.refuse(ctx, r.verb, connect.CodeFailedPrecondition, reasonValue, r.nextF), out)
	}
	return c.failed(ctx, r.verb, err, answered(), r.changes...)
}

// ChangePin replaces the PIN. The driver then holds no PIN: the next Unlock gives the new one.
func (c cardService) ChangePin(ctx context.Context, req *connect.Request[cardv1alpha1.ChangePinRequest]) (*connect.Response[cardv1alpha1.ChangePinResponse], error) {
	if cerr := c.run(ctx, secretChange{verb: "ChangePin", ref: piv.RefPIN, current: req.Msg.GetCurrentPin(), next: req.Msg.GetNewPin(),
		currentF: "current_pin", nextF: "new_pin", factory: factoryPINValue, lastTry: req.Msg.GetAllowLastTry(),
		send: func(card *piv.Card, current, next []byte, budget time.Duration) error {
			return card.ChangeReference(piv.RefPIN, current, next, budget)
		},
		changes: []cardv1alpha1.CardPart{partPIN, partPINTries}, tries: partPINTries,
		wrong: reasonPIN, blocked: reasonBlocked, on: reasonRetries}); cerr != nil {
		return nil, cerr
	}
	return connect.NewResponse(&cardv1alpha1.ChangePinResponse{}), nil
}

// ChangePuk replaces the PUK.
func (c cardService) ChangePuk(ctx context.Context, req *connect.Request[cardv1alpha1.ChangePukRequest]) (*connect.Response[cardv1alpha1.ChangePukResponse], error) {
	if cerr := c.run(ctx, secretChange{verb: "ChangePuk", ref: piv.RefPUK, current: req.Msg.GetCurrentPuk(), next: req.Msg.GetNewPuk(),
		currentF: "current_puk", nextF: "new_puk", factory: factoryPUKValue, lastTry: req.Msg.GetAllowLastTry(),
		send: func(card *piv.Card, current, next []byte, budget time.Duration) error {
			return card.ChangeReference(piv.RefPUK, current, next, budget)
		},
		changes: []cardv1alpha1.CardPart{partPUK, partPUKTries}, tries: partPUKTries,
		wrong: reasonPUK, blocked: reasonPUKBlocked, on: reasonPUKRetries}); cerr != nil {
		return nil, cerr
	}
	return connect.NewResponse(&cardv1alpha1.ChangePukResponse{}), nil
}

// UnblockPin sets a new PIN on a card whose PIN is blocked, with the PUK.
func (c cardService) UnblockPin(ctx context.Context, req *connect.Request[cardv1alpha1.UnblockPinRequest]) (*connect.Response[cardv1alpha1.UnblockPinResponse], error) {
	if cerr := c.run(ctx, secretChange{verb: "UnblockPin", ref: piv.RefPUK, current: req.Msg.GetPuk(), next: req.Msg.GetNewPin(),
		currentF: "puk", nextF: "new_pin", factory: factoryPINValue, lastTry: req.Msg.GetAllowLastTry(),
		send: func(card *piv.Card, current, next []byte, budget time.Duration) error {
			return card.ResetRetry(current, next, budget)
		},
		needsBlockedPIN: true,
		changes:         []cardv1alpha1.CardPart{partPIN, partPINTries, partPUKTries}, tries: partPUKTries,
		wrong: reasonPUK, blocked: reasonPUKBlocked, on: reasonPUKRetries}); cerr != nil {
		return nil, cerr
	}
	return connect.NewResponse(&cardv1alpha1.UnblockPinResponse{}), nil
}

// proof is the answer of the card to a management key.
type proof struct {
	right  bool
	touch  bool  // the key of the card needs a touch, so that a refusal may be a missing touch
	waited int32 // how long the card took, in milliseconds
}

// prove runs the authentication with the management key. The card has no counter of tries for it. A key that needs a touch waits for one, and
// the driver waits for the card: nothing stops the card before it gives up. The caller renews the card.
func (c cardService) prove(ctx context.Context, verb string, sess *session, key []byte) (proof, *connect.Error) {
	s := c.s
	mk, err := sess.card.ManagementKey(s.budget)
	if err != nil {
		return proof{}, c.failed(ctx, verb, err, notSent())
	}
	if mk.Algorithm != piv.AlgAES192 {
		return proof{}, c.deny(ctx, verb, connect.CodeFailedPrecondition, reasonManagementType, "")
	}
	budget := s.budget
	if mk.Touch {
		budget = s.touchB
	}
	start := s.d.now()
	err = sess.card.Authenticate(piv.AlgAES192, key, budget)
	p := proof{touch: mk.Touch, waited: int32(min(max(s.d.now().Sub(start).Milliseconds(), 0), 1<<30))}
	switch {
	case err == nil:
		p.right = true
	case piv.SW(err) != piv.SWSecurity:
		return proof{}, c.failed(ctx, verb, err, notSent())
	}
	return p, nil
}

// authenticate is prove for a call that goes on only with the right key.
func (c cardService) authenticate(ctx context.Context, verb, field string, sess *session, key []byte) *connect.Error {
	p, cerr := c.prove(ctx, verb, sess, key)
	if cerr != nil || p.right {
		return cerr
	}
	out := notSent()
	out.WaitedMs = &p.waited
	if p.touch {
		// One status word for a wrong key and for a touch that was not given (record 0026): the wait tells a person which it was.
		return with(c.s.refuse(ctx, verb, connect.CodeFailedPrecondition, reasonManagementOrTouch, field), out)
	}
	return with(c.s.refuse(ctx, verb, connect.CodePermissionDenied, reasonManagementKey, field), out)
}

// managementKeyOK says that a value has the length of an AES-192 key.
func managementKeyOK(b []byte) bool { return len(b) == piv.ManagementKeyLen }

// SetManagementKey replaces the management key by the host's AES-192 key, with a touch for each use. The driver keeps neither key.
func (c cardService) SetManagementKey(ctx context.Context, req *connect.Request[cardv1alpha1.SetManagementKeyRequest]) (*connect.Response[cardv1alpha1.SetManagementKeyResponse], error) {
	const verb = "SetManagementKey"
	current, next := req.Msg.GetCurrentKey(), req.Msg.GetNewKey()
	defer clear(current)
	defer clear(next)
	if cerr := c.allow(ctx, CardCall{Verb: verb}); cerr != nil {
		return nil, cerr
	}
	if !managementKeyOK(current) {
		return nil, c.deny(ctx, verb, connect.CodeInvalidArgument, reasonManagementKey, "current_key")
	}
	if !managementKeyOK(next) || bytes.Equal(next, current) || bytes.Equal(next, factoryManagementKey) ||
		bytes.Count(next, next[:1]) == len(next) {
		return nil, c.deny(ctx, verb, connect.CodeInvalidArgument, reasonValue, "new_key")
	}
	held, free, cerr := c.hold(ctx, verb, current, next)
	if cerr != nil {
		return nil, cerr
	}
	defer free()
	sess, release, cerr := c.take(ctx, verb)
	if cerr != nil {
		return nil, cerr
	}
	defer release()
	defer c.renew(verb)
	if cerr := c.authenticate(ctx, verb, "current_key", sess, held[0].view()); cerr != nil {
		return nil, cerr
	}
	if cerr := c.ready(ctx, verb); cerr != nil {
		return nil, cerr
	}
	if err := sess.card.SetManagementKey(held[1].view(), c.s.touchB); err != nil {
		return nil, c.failed(ctx, verb, err, answered(), partManagement)
	}
	c.done(verb)
	return connect.NewResponse(&cardv1alpha1.SetManagementKeyResponse{}), nil
}

// CheckManagementKey says whether a key is the management key of the card.
func (c cardService) CheckManagementKey(ctx context.Context, req *connect.Request[cardv1alpha1.CheckManagementKeyRequest]) (*connect.Response[cardv1alpha1.CheckManagementKeyResponse], error) {
	const verb = "CheckManagementKey"
	key := req.Msg.GetKey()
	defer clear(key)
	if cerr := c.allow(ctx, CardCall{Verb: verb}); cerr != nil {
		return nil, cerr
	}
	if !managementKeyOK(key) {
		return nil, c.deny(ctx, verb, connect.CodeInvalidArgument, reasonManagementKey, "key")
	}
	held, free, cerr := c.hold(ctx, verb, key)
	if cerr != nil {
		return nil, cerr
	}
	defer free()
	sess, release, cerr := c.take(ctx, verb)
	if cerr != nil {
		return nil, cerr
	}
	defer release()
	defer c.renew(verb)
	p, cerr := c.prove(ctx, verb, sess, held[0].view())
	if cerr != nil {
		return nil, cerr
	}
	res := &cardv1alpha1.CheckManagementKeyResponse{Result: cardv1alpha1.ManagementKeyCheck_MANAGEMENT_KEY_CHECK_WRONG, WaitedMs: p.waited}
	switch {
	case p.right:
		res.Result = cardv1alpha1.ManagementKeyCheck_MANAGEMENT_KEY_CHECK_RIGHT
	case p.touch:
		res.Result = cardv1alpha1.ManagementKeyCheck_MANAGEMENT_KEY_CHECK_WRONG_OR_NOT_TOUCHED
	}
	return connect.NewResponse(res), nil
}

// MakeKey makes the key of a declared purpose in its empty slot, with the declared policies, and adopts it on its attestation: the key port
// serves it from then on. It needs no Options.AllowFactoryDefaults: the host gives the management key.
func (c cardService) MakeKey(ctx context.Context, req *connect.Request[cardv1alpha1.MakeKeyRequest]) (*connect.Response[cardv1alpha1.MakeKeyResponse], error) {
	const verb = "MakeKey"
	s, name, key := c.s, req.Msg.GetPurpose(), req.Msg.GetManagementKey()
	defer clear(key)
	if cerr := c.allow(ctx, CardCall{Verb: verb, Purpose: name}); cerr != nil {
		return nil, cerr
	}
	e, ok := s.planFor(name)
	if !ok {
		return nil, c.deny(ctx, verb, connect.CodeInvalidArgument, reasonPurpose, "purpose")
	}
	if !managementKeyOK(key) {
		return nil, c.deny(ctx, verb, connect.CodeInvalidArgument, reasonManagementKey, "management_key")
	}
	held, free, cerr := c.hold(ctx, verb, key)
	if cerr != nil {
		return nil, cerr
	}
	defer free()
	sess, release, cerr := c.take(ctx, verb)
	if cerr != nil {
		return nil, cerr
	}
	defer release()
	// The card is asked, and not what the driver adopted: a slot that holds any key is refused, and only the card's "no key" is empty.
	if _, err := sess.card.Facts(e.slot, s.budget); err == nil {
		return nil, c.deny(ctx, verb, connect.CodeAlreadyExists, reasonOccupied, "purpose")
	} else if !errors.Is(err, piv.ErrNoKey) {
		return nil, c.failed(ctx, verb, err, notSent())
	}
	defer c.renew(verb)
	if cerr := c.authenticate(ctx, verb, "management_key", sess, held[0].view()); cerr != nil {
		return nil, cerr
	}
	if cerr := c.ready(ctx, verb); cerr != nil {
		return nil, cerr
	}
	k, err := s.makeKey(sess, e, s.touchB)
	var na *notAdoptedError
	switch {
	case errors.As(err, &na):
		// The slot holds a new key and the driver does not serve it.
		s.log().Error("a key was made and is not adopted", "method", verb, "purpose", name, "slot", e.slotName(), "error", err.Error())
		if lost(err) {
			// The card went after it made the key. A later session adopts the key, or refuses it.
			s.drop(verb, err)
			return nil, with(s.refuse(ctx, verb, connect.CodeUnavailable, reasonCard, ""), answered(partKey))
		}
		var ue *unreadError
		if errors.As(err, &ue) {
			// Nothing says that the key is bad: the next use in this session reads its proof again.
			return nil, with(s.refuse(ctx, verb, connect.CodeUnavailable, reasonUnread, "purpose"), answered(partKey))
		}
		// The proof was read and is bad. The host reads the key with Describe and deletes it.
		return nil, with(s.refuse(ctx, verb, connect.CodeFailedPrecondition, reasonAttestation, "purpose"), answered(partKey))
	case err != nil:
		return nil, c.failed(ctx, verb, err, answered(), partKey)
	}
	s.keys[name] = k
	c.done(verb, "purpose", name, "slot", e.slotName(), "algorithm", e.algorithm)
	return connect.NewResponse(&cardv1alpha1.MakeKeyResponse{SpkiDer: k.spki, KeyId: keyid.Card(k.slotName(), k.spki), Slot: k.slotName(),
		PinPolicy: pinWord(&k.pin), TouchPolicy: touchWord(&k.touch)}), nil
}

// parseSlot reads a slot as two lower-case hex digits; ok is false for anything that is no key slot, the attestation slot f9 included.
func parseSlot(word string) (byte, bool) {
	for _, slot := range piv.KeySlots() {
		if word == strconv.FormatUint(uint64(slot), 16) {
			return slot, true
		}
	}
	return 0, false
}

// DeleteKey deletes the key of a slot when it is the key the caller expects there. The certificate object of the slot stays.
func (c cardService) DeleteKey(ctx context.Context, req *connect.Request[cardv1alpha1.DeleteKeyRequest]) (*connect.Response[cardv1alpha1.DeleteKeyResponse], error) {
	const verb = "DeleteKey"
	s, word, expected, key := c.s, req.Msg.GetSlot(), req.Msg.GetExpectedSpkiDer(), req.Msg.GetManagementKey()
	defer clear(key)
	if cerr := c.allow(ctx, CardCall{Verb: verb, Slot: word}); cerr != nil {
		return nil, cerr
	}
	slot, ok := parseSlot(word)
	if !ok {
		return nil, c.deny(ctx, verb, connect.CodeInvalidArgument, reasonSlot, "slot")
	}
	if len(expected) == 0 {
		return nil, c.deny(ctx, verb, connect.CodeInvalidArgument, reasonExpectedKey, "expected_spki_der")
	}
	if !managementKeyOK(key) {
		return nil, c.deny(ctx, verb, connect.CodeInvalidArgument, reasonManagementKey, "management_key")
	}
	held, free, cerr := c.hold(ctx, verb, key)
	if cerr != nil {
		return nil, cerr
	}
	defer free()
	sess, release, cerr := c.take(ctx, verb)
	if cerr != nil {
		return nil, cerr
	}
	defer release()
	f, err := sess.card.Facts(slot, s.budget)
	switch {
	case errors.Is(err, piv.ErrNoKey):
		return nil, c.deny(ctx, verb, connect.CodeNotFound, reasonAbsent, "slot")
	case err != nil:
		return nil, c.failed(ctx, verb, err, notSent())
	}
	if spki := spkiOf(f); len(spki) == 0 || !bytes.Equal(spki, expected) {
		return nil, c.deny(ctx, verb, connect.CodeFailedPrecondition, reasonExpectedKey, "expected_spki_der")
	}
	defer c.renew(verb)
	if cerr := c.authenticate(ctx, verb, "management_key", sess, held[0].view()); cerr != nil {
		return nil, cerr
	}
	if cerr := c.ready(ctx, verb); cerr != nil {
		return nil, cerr
	}
	if err := sess.card.DeleteKey(slot, s.touchB); err != nil {
		if piv.SW(err) == piv.SWUnknownINS {
			// Deleting a key needs firmware 5.7.
			return nil, with(s.refuse(ctx, verb, connect.CodeFailedPrecondition, reasonFirmware, ""), answered())
		}
		return nil, c.failed(ctx, verb, err, answered(), partKey)
	}
	for _, e := range s.plan {
		if e.slot == slot {
			delete(s.keys, e.purpose)
			delete(s.unread, e.purpose)
		}
	}
	c.done(verb, "slot", word)
	return connect.NewResponse(&cardv1alpha1.DeleteKeyResponse{}), nil
}

// WriteCertificate writes, or removes, the certificate object of a key slot. The octets are the host's: the driver checks their number.
func (c cardService) WriteCertificate(ctx context.Context, req *connect.Request[cardv1alpha1.WriteCertificateRequest]) (*connect.Response[cardv1alpha1.WriteCertificateResponse], error) {
	const verb = "WriteCertificate"
	s, word, cert, remove, key := c.s, req.Msg.GetSlot(), req.Msg.GetCertificate(), req.Msg.GetRemove(), req.Msg.GetManagementKey()
	defer clear(key)
	if cerr := c.allow(ctx, CardCall{Verb: verb, Slot: word}); cerr != nil {
		return nil, cerr
	}
	slot, ok := parseSlot(word)
	if !ok {
		return nil, c.deny(ctx, verb, connect.CodeInvalidArgument, reasonSlot, "slot")
	}
	if len(cert) > piv.MaxCertificate || (len(cert) == 0) != remove {
		return nil, c.deny(ctx, verb, connect.CodeInvalidArgument, reasonCertificate, "certificate")
	}
	if !managementKeyOK(key) {
		return nil, c.deny(ctx, verb, connect.CodeInvalidArgument, reasonManagementKey, "management_key")
	}
	held, free, cerr := c.hold(ctx, verb, key)
	if cerr != nil {
		return nil, cerr
	}
	defer free()
	sess, release, cerr := c.take(ctx, verb)
	if cerr != nil {
		return nil, cerr
	}
	defer release()
	// Any object counts, also one that the driver cannot read.
	_, err := sess.card.SlotCertificate(slot, s.budget)
	absent := errors.Is(err, piv.ErrNoCertificate)
	switch {
	case err != nil && !absent && !errors.Is(err, piv.ErrMalformed):
		return nil, c.failed(ctx, verb, err, notSent())
	case remove && absent:
		return nil, c.deny(ctx, verb, connect.CodeNotFound, reasonAbsent, "slot")
	case !remove && !absent && !req.Msg.GetReplace():
		return nil, c.deny(ctx, verb, connect.CodeAlreadyExists, reasonOccupied, "slot")
	}
	defer c.renew(verb)
	if cerr := c.authenticate(ctx, verb, "management_key", sess, held[0].view()); cerr != nil {
		return nil, cerr
	}
	if cerr := c.ready(ctx, verb); cerr != nil {
		return nil, cerr
	}
	if err := sess.card.PutCertificate(slot, cert, s.touchB); err != nil {
		if piv.SW(err) == piv.SWNoSpace {
			return nil, with(s.refuse(ctx, verb, connect.CodeFailedPrecondition, reasonCertificate, "certificate"), answered())
		}
		return nil, c.failed(ctx, verb, err, answered(), partCertificate)
	}
	c.done(verb, "slot", word, "removed", remove)
	return connect.NewResponse(&cardv1alpha1.WriteCertificateResponse{}), nil
}

// ReadCertificate returns the octets that WriteCertificate was given.
func (c cardService) ReadCertificate(ctx context.Context, req *connect.Request[cardv1alpha1.ReadCertificateRequest]) (*connect.Response[cardv1alpha1.ReadCertificateResponse], error) {
	const verb = "ReadCertificate"
	word := req.Msg.GetSlot()
	if cerr := c.allow(ctx, CardCall{Verb: verb, Slot: word}); cerr != nil {
		return nil, cerr
	}
	slot, ok := parseSlot(word)
	if !ok {
		return nil, c.deny(ctx, verb, connect.CodeInvalidArgument, reasonSlot, "slot")
	}
	sess, release, cerr := c.take(ctx, verb)
	if cerr != nil {
		return nil, cerr
	}
	defer release()
	b, err := sess.card.SlotCertificate(slot, c.s.budget)
	switch {
	case errors.Is(err, piv.ErrNoCertificate):
		return nil, c.deny(ctx, verb, connect.CodeNotFound, reasonAbsent, "slot")
	case errors.Is(err, piv.ErrMalformed):
		return nil, c.deny(ctx, verb, connect.CodeFailedPrecondition, reasonCertificate, "slot")
	case err != nil:
		return nil, c.failed(ctx, verb, err, notSent())
	}
	return connect.NewResponse(&cardv1alpha1.ReadCertificateResponse{Certificate: b}), nil
}
