package yubikey

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"connectrpc.com/connect"

	cardv1alpha1 "atoom.id/key/gen/atoom/key/card/v1alpha1"
	"atoom.id/key/keyid"
	"atoom.id/key/yubikey/internal/piv"
)

// cardCalls is the one implementation of the calls of the card service: the RPC handler (cardService) and the Go interface (CardSetup)
// both call it, so that every rule holds on both.
//
// Every call has one shape: the host's rule; the fields, with the secrets copied to locked memory; the card token, as every call of the
// key port takes it; what the card says of itself; the management key, when the call needs it; and last the one command that changes the
// card, sent once. After a call that sent a secret the card is powered on anew (renew), so that nothing it authenticated outlives it.
type cardCalls struct {
	s *Service
	// ofRequest says that the secrets are the slices of a request that the handler decoded: they are the driver's, and are cleared once
	// they are copied or refused. The slices of a Go caller are the caller's: the driver never writes them.
	ofRequest bool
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
func with(cerr *connect.Error, out *cardv1alpha1.CardOutcome) *CardError {
	if d, err := connect.NewErrorDetail(out); err == nil {
		cerr.AddDetail(d)
	}
	return &CardError{wire: cerr, outcome: out}
}

// deny is a refusal before any command that changes the card.
func (c cardCalls) deny(ctx context.Context, verb string, code connect.Code, reason, field string) *CardError {
	return with(c.s.refuse(ctx, verb, code, reason, field), notSent())
}

// allow asks the host's rule.
func (c cardCalls) allow(ctx context.Context, call CardCall) *CardError {
	if err := c.s.admin.Allow(ctx, call); err != nil {
		return c.deny(ctx, call.Verb, connect.CodePermissionDenied, reasonCaller, "")
	}
	return nil
}

// consumed clears the secrets of a request. It does nothing to those of a Go caller.
func (c cardCalls) consumed(secrets ...[]byte) {
	if !c.ofRequest {
		return
	}
	for _, b := range secrets {
		clear(b)
	}
}

// hold copies secrets into locked memory, a page each; the secrets of a request are then cleared. free wipes the pages.
func (c cardCalls) hold(ctx context.Context, verb string, secrets ...[]byte) (held []*secretMemory, free func(), cerr *CardError) {
	free = func() {
		for _, m := range held {
			m.release()
		}
	}
	defer c.consumed(secrets...)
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
func (c cardCalls) take(ctx context.Context, verb string) (sess *session, release func(), cerr *CardError) {
	release, refused := c.s.enter(ctx, verb)
	if refused != nil {
		return nil, nil, ended(ctx, with(refused, notSent()))
	}
	sess, refused = c.s.session(ctx, verb)
	if refused != nil {
		release()
		cerr := with(refused, notSent())
		cerr.cause = c.s.searchErr
		return nil, nil, cerr
	}
	return sess, release, nil
}

// failed maps an error of the card that has no refusal of its own. parts are what the command that failed changes; none for a command
// that changes nothing.
//
// An *piv.UncertainError is the outcome "unknown": the command was sent and nobody knows what became of it. An error with no status word
// (the card pulled out, a transport that failed, an answer that is no answer) and an unknown outcome end the session: the PIN is wiped and
// the next call finds the card again. Nothing is repeated.
func (c cardCalls) failed(ctx context.Context, verb string, err error, out *cardv1alpha1.CardOutcome, parts ...cardv1alpha1.CardPart) *CardError {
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
func (c cardCalls) renew(verb string) {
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
func (c cardCalls) ready(ctx context.Context, verb string) *CardError {
	if ctx.Err() != nil {
		return ended(ctx, c.deny(ctx, verb, connect.CodeCanceled, reasonCanceled, ""))
	}
	return nil
}

// ended keeps, on a refusal that says the caller went, why the caller's context ended: a cancel or a deadline.
func ended(ctx context.Context, cerr *CardError) *CardError {
	if cerr.Reason() == reasonCanceled {
		cerr.cause = ctx.Err()
	}
	return cerr
}

// done logs a call that changed the card.
func (c cardCalls) done(verb string, args ...any) {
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
func (c cardCalls) tries(sess *session, ref byte) (int, error) {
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
// read from the metadata, which counts to 255; nil, so that the outcome states none, when the card does not give it there. A card that
// is lost at that read ends the session.
func (c cardCalls) triesAfter(verb string, sess *session, ref byte, n int) *int32 {
	if n == statusTries {
		f, err := sess.card.Facts(ref, c.s.budget)
		if err != nil && lost(err) {
			c.s.drop(verb, err)
		}
		if err != nil || f.Left == nil {
			return nil
		}
		n = *f.Left
	}
	left := int32(min(max(n, 0), 255))
	return &left
}

// secretChange is one of the calls that send a PIN or a PUK: three set a new value, and CheckPuk sets the value that was sent.
type secretChange struct {
	verb               string
	ref                byte // the value that is sent, whose tries count
	current, next      []byte
	currentF, nextF    string // the fields
	factory            []byte // the factory value of what is set
	lastTry            bool
	send               func(card *piv.Card, current, next []byte, budget time.Duration) error
	needsBlockedPIN    bool
	check              bool                    // next is current: nothing new is set, so the rules of a new value do not apply
	changes            []cardv1alpha1.CardPart // what the command changes
	tries              cardv1alpha1.CardPart   // the counter a wrong value spends
	wrong, blocked, on string                  // the reasons: a wrong value, no try left, the last try
}

// run runs one of them: one attempt, never repeated.
func (c cardCalls) run(ctx context.Context, r secretChange) *CardError {
	defer c.consumed(r.current, r.next)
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
	if !r.check && !newValue(r.next, old, r.factory) {
		return c.deny(ctx, r.verb, connect.CodeInvalidArgument, reasonValue, r.nextF)
	}
	secrets := [][]byte{r.current, r.next}
	if r.check {
		secrets = secrets[:1]
	}
	held, free, cerr := c.hold(ctx, r.verb, secrets...)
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
	defer c.renew(r.verb)
	next := held[len(held)-1].view() // of a check, the current value itself
	err = r.send(sess.card, held[0].view(), next, c.s.touchB)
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
		if r.check {
			c.s.log().Info("the PUK was checked and is the card's: its counter has all its tries", "method", r.verb)
		} else {
			c.done(r.verb)
		}
		return nil
	case errors.As(err, &pe):
		out := answered(r.tries)
		out.TriesLeft = c.triesAfter(r.verb, sess, r.ref, pe.Retries)
		if pe.Retries == 0 {
			refused := with(c.s.refuse(ctx, r.verb, connect.CodeFailedPrecondition, r.blocked, r.currentF), out)
			refused.uncompared = pe.NotCompared
			return refused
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
			out.TriesLeft = c.triesAfter(r.verb, sess, r.ref, after)
		}
		return with(c.s.refuse(ctx, r.verb, connect.CodeFailedPrecondition, reasonValue, r.nextF), out)
	}
	return c.failed(ctx, r.verb, err, answered(), r.changes...)
}

func changeReference(ref byte) func(*piv.Card, []byte, []byte, time.Duration) error {
	return func(card *piv.Card, current, next []byte, budget time.Duration) error {
		return card.ChangeReference(ref, current, next, budget)
	}
}

func (c cardCalls) changePin(ctx context.Context, current, next []byte, lastTry bool) *CardError {
	return c.run(ctx, secretChange{verb: "ChangePin", ref: piv.RefPIN, current: current, next: next,
		currentF: "current_pin", nextF: "new_pin", factory: factoryPINValue, lastTry: lastTry, send: changeReference(piv.RefPIN),
		changes: []cardv1alpha1.CardPart{partPIN, partPINTries}, tries: partPINTries,
		wrong: reasonPIN, blocked: reasonBlocked, on: reasonRetries})
}

func (c cardCalls) changePuk(ctx context.Context, current, next []byte, lastTry bool) *CardError {
	return c.run(ctx, secretChange{verb: "ChangePuk", ref: piv.RefPUK, current: current, next: next,
		currentF: "current_puk", nextF: "new_puk", factory: factoryPUKValue, lastTry: lastTry, send: changeReference(piv.RefPUK),
		changes: []cardv1alpha1.CardPart{partPUK, partPUKTries}, tries: partPUKTries,
		wrong: reasonPUK, blocked: reasonPUKBlocked, on: reasonPUKRetries})
}

// checkPuk proves a PUK. The card has no command that only checks one, so it is CHANGE REFERENCE DATA with the value as the old and
// as the new one: the value cannot change, and the counter does, as with a change.
func (c cardCalls) checkPuk(ctx context.Context, puk []byte, lastTry bool) *CardError {
	return c.run(ctx, secretChange{verb: "CheckPuk", ref: piv.RefPUK, current: puk, check: true,
		currentF: "puk", nextF: "puk", lastTry: lastTry, send: changeReference(piv.RefPUK),
		changes: []cardv1alpha1.CardPart{partPUKTries}, tries: partPUKTries,
		wrong: reasonPUK, blocked: reasonPUKBlocked, on: reasonPUKRetries})
}

func (c cardCalls) unblockPin(ctx context.Context, puk, next []byte, lastTry bool) *CardError {
	return c.run(ctx, secretChange{verb: "UnblockPin", ref: piv.RefPUK, current: puk, next: next,
		currentF: "puk", nextF: "new_pin", factory: factoryPINValue, lastTry: lastTry,
		send: func(card *piv.Card, current, next []byte, budget time.Duration) error {
			return card.ResetRetry(current, next, budget)
		},
		needsBlockedPIN: true,
		changes:         []cardv1alpha1.CardPart{partPIN, partPINTries, partPUKTries}, tries: partPUKTries,
		wrong: reasonPUK, blocked: reasonPUKBlocked, on: reasonPUKRetries})
}

// proof is the answer of the card to a management key.
type proof struct {
	right  bool
	touch  bool  // the key of the card needs a touch, so that a refusal may be a missing touch
	waited int32 // how long the card took, in milliseconds
}

// prove runs the authentication with the management key. The card has no counter of tries for it. A key that needs a touch waits for one, and
// the driver waits for the card: nothing stops the card before it gives up. The caller renews the card.
func (c cardCalls) prove(ctx context.Context, verb string, sess *session, key []byte) (proof, *CardError) {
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
	case !piv.Refused(err, piv.SWSecurity):
		return proof{}, c.failed(ctx, verb, err, notSent())
	}
	return p, nil
}

// authenticate is prove for a call that goes on only with the right key.
func (c cardCalls) authenticate(ctx context.Context, verb, field string, sess *session, key []byte) *CardError {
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

func (c cardCalls) setManagementKey(ctx context.Context, current, next []byte) *CardError {
	const verb = "SetManagementKey"
	defer c.consumed(current, next)
	if cerr := c.allow(ctx, CardCall{Verb: verb}); cerr != nil {
		return cerr
	}
	if !managementKeyOK(current) {
		return c.deny(ctx, verb, connect.CodeInvalidArgument, reasonManagementKey, "current_key")
	}
	if !managementKeyOK(next) || bytes.Equal(next, current) || bytes.Equal(next, factoryManagementKey) ||
		bytes.Count(next, next[:1]) == len(next) {
		return c.deny(ctx, verb, connect.CodeInvalidArgument, reasonValue, "new_key")
	}
	held, free, cerr := c.hold(ctx, verb, current, next)
	if cerr != nil {
		return cerr
	}
	defer free()
	sess, release, cerr := c.take(ctx, verb)
	if cerr != nil {
		return cerr
	}
	defer release()
	defer c.renew(verb)
	if cerr := c.authenticate(ctx, verb, "current_key", sess, held[0].view()); cerr != nil {
		return cerr
	}
	if cerr := c.ready(ctx, verb); cerr != nil {
		return cerr
	}
	if err := sess.card.SetManagementKey(held[1].view(), c.s.touchB); err != nil {
		return c.failed(ctx, verb, err, answered(), partManagement)
	}
	c.done(verb)
	return nil
}

func (c cardCalls) checkManagementKey(ctx context.Context, key []byte) (*cardv1alpha1.CheckManagementKeyResponse, *CardError) {
	const verb = "CheckManagementKey"
	defer c.consumed(key)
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
	return res, nil
}

// makeKeyOf makes the key of a declared purpose in its empty slot, with the declared policies, and adopts it on its attestation: the key
// port serves it from then on. It needs no Options.AllowFactoryDefaults: the host gives the management key.
func (c cardCalls) makeKeyOf(ctx context.Context, name string, key []byte) (*cardv1alpha1.MakeKeyResponse, *CardError) {
	const verb = "MakeKey"
	s := c.s
	defer c.consumed(key)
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
	return &cardv1alpha1.MakeKeyResponse{SpkiDer: k.spki, KeyId: keyid.Card(k.slotName(), k.spki), Slot: k.slotName(),
		PinPolicy: pinWord(&k.pin), TouchPolicy: touchWord(&k.touch),
		// What adopt read and checked: the card is not asked again.
		Attestation: k.attestation, AttestationSigner: s.signer}, nil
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

// deleteKey deletes the key of a slot when it is the key the caller expects there. The certificate object of the slot stays.
func (c cardCalls) deleteKey(ctx context.Context, word string, expected, key []byte) *CardError {
	const verb = "DeleteKey"
	s := c.s
	defer c.consumed(key)
	if cerr := c.allow(ctx, CardCall{Verb: verb, Slot: word}); cerr != nil {
		return cerr
	}
	slot, ok := parseSlot(word)
	if !ok {
		return c.deny(ctx, verb, connect.CodeInvalidArgument, reasonSlot, "slot")
	}
	if len(expected) == 0 {
		return c.deny(ctx, verb, connect.CodeInvalidArgument, reasonExpectedKey, "expected_spki_der")
	}
	if !managementKeyOK(key) {
		return c.deny(ctx, verb, connect.CodeInvalidArgument, reasonManagementKey, "management_key")
	}
	held, free, cerr := c.hold(ctx, verb, key)
	if cerr != nil {
		return cerr
	}
	defer free()
	sess, release, cerr := c.take(ctx, verb)
	if cerr != nil {
		return cerr
	}
	defer release()
	f, err := sess.card.Facts(slot, s.budget)
	switch {
	case errors.Is(err, piv.ErrNoKey):
		return c.deny(ctx, verb, connect.CodeNotFound, reasonAbsent, "slot")
	case err != nil:
		return c.failed(ctx, verb, err, notSent())
	}
	if spki := spkiOf(f); len(spki) == 0 || !bytes.Equal(spki, expected) {
		return c.deny(ctx, verb, connect.CodeFailedPrecondition, reasonExpectedKey, "expected_spki_der")
	}
	defer c.renew(verb)
	if cerr := c.authenticate(ctx, verb, "management_key", sess, held[0].view()); cerr != nil {
		return cerr
	}
	if cerr := c.ready(ctx, verb); cerr != nil {
		return cerr
	}
	if err := sess.card.DeleteKey(slot, s.touchB); err != nil {
		if piv.SW(err) == piv.SWUnknownINS {
			// Deleting a key needs firmware 5.7.
			return with(s.refuse(ctx, verb, connect.CodeFailedPrecondition, reasonFirmware, ""), answered())
		}
		return c.failed(ctx, verb, err, answered(), partKey)
	}
	for _, e := range s.plan {
		if e.slot == slot {
			delete(s.keys, e.purpose)
			delete(s.unread, e.purpose)
		}
	}
	c.done(verb, "slot", word)
	return nil
}

// writeCertificate writes, or removes, the certificate object of a key slot. The octets are the host's: the driver checks their number.
func (c cardCalls) writeCertificate(ctx context.Context, word string, cert []byte, replace, remove bool, key []byte) *CardError {
	const verb = "WriteCertificate"
	s := c.s
	defer c.consumed(key)
	if cerr := c.allow(ctx, CardCall{Verb: verb, Slot: word, Replace: replace, Remove: remove}); cerr != nil {
		return cerr
	}
	slot, ok := parseSlot(word)
	if !ok {
		return c.deny(ctx, verb, connect.CodeInvalidArgument, reasonSlot, "slot")
	}
	if len(cert) > piv.MaxCertificate || (len(cert) == 0) != remove {
		return c.deny(ctx, verb, connect.CodeInvalidArgument, reasonCertificate, "certificate")
	}
	if !managementKeyOK(key) {
		return c.deny(ctx, verb, connect.CodeInvalidArgument, reasonManagementKey, "management_key")
	}
	held, free, cerr := c.hold(ctx, verb, key)
	if cerr != nil {
		return cerr
	}
	defer free()
	sess, release, cerr := c.take(ctx, verb)
	if cerr != nil {
		return cerr
	}
	defer release()
	// Any object counts, also one that the driver cannot read.
	_, err := sess.card.SlotCertificate(slot, s.budget)
	absent := errors.Is(err, piv.ErrNoCertificate)
	switch {
	case err != nil && !absent && !errors.Is(err, piv.ErrMalformed):
		return c.failed(ctx, verb, err, notSent())
	case remove && absent:
		return c.deny(ctx, verb, connect.CodeNotFound, reasonAbsent, "slot")
	case !remove && !absent && !replace:
		return c.deny(ctx, verb, connect.CodeAlreadyExists, reasonOccupied, "slot")
	}
	defer c.renew(verb)
	if cerr := c.authenticate(ctx, verb, "management_key", sess, held[0].view()); cerr != nil {
		return cerr
	}
	if cerr := c.ready(ctx, verb); cerr != nil {
		return cerr
	}
	if err := sess.card.PutCertificate(slot, cert, s.touchB); err != nil {
		if piv.SW(err) == piv.SWNoSpace {
			return with(s.refuse(ctx, verb, connect.CodeFailedPrecondition, reasonCertificate, "certificate"), answered())
		}
		return c.failed(ctx, verb, err, answered(), partCertificate)
	}
	c.done(verb, "slot", word, "removed", remove)
	return nil
}

// readCertificate returns the octets that writeCertificate was given.
func (c cardCalls) readCertificate(ctx context.Context, word string) ([]byte, *CardError) {
	const verb = "ReadCertificate"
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
	return b, nil
}
