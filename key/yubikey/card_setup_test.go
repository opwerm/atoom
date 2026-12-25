package yubikey

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"connectrpc.com/connect"

	cardv1alpha1 "atoom.id/key/gen/atoom/key/card/v1alpha1"
	"atoom.id/key/pivattest/attesttest"
	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/usbccid"
	"atoom.id/key/usbccid/usbccidtest"
)

// The calls in Go (CardSetup) and their refusals, against those of the RPC handler.

// rpcSetup is the RPC handler seen as a CardSetup, so that one case runs on both paths. It hands the handler copies of the secrets, which
// the handler clears, and returns the handler's Connect errors.
type rpcSetup struct{ h cardService }

func rpcErr[T any](_ *connect.Response[T], err error) error { return err }

func (a rpcSetup) Describe(ctx context.Context) (CardDescription, error) {
	return CardDescription{}, rpcErr(a.h.Describe(ctx, connect.NewRequest(&cardv1alpha1.DescribeRequest{})))
}

func (a rpcSetup) ChangePin(ctx context.Context, current, next []byte, last bool) error {
	return rpcErr(a.h.ChangePin(ctx, connect.NewRequest(&cardv1alpha1.ChangePinRequest{
		CurrentPin: bytes.Clone(current), NewPin: bytes.Clone(next), AllowLastTry: last})))
}

func (a rpcSetup) ChangePuk(ctx context.Context, current, next []byte, last bool) error {
	return rpcErr(a.h.ChangePuk(ctx, connect.NewRequest(&cardv1alpha1.ChangePukRequest{
		CurrentPuk: bytes.Clone(current), NewPuk: bytes.Clone(next), AllowLastTry: last})))
}

func (a rpcSetup) CheckPuk(ctx context.Context, puk []byte, last bool) error {
	return rpcErr(a.h.CheckPuk(ctx, connect.NewRequest(&cardv1alpha1.CheckPukRequest{Puk: bytes.Clone(puk), AllowLastTry: last})))
}

func (a rpcSetup) UnblockPin(ctx context.Context, puk, next []byte, last bool) error {
	return rpcErr(a.h.UnblockPin(ctx, connect.NewRequest(&cardv1alpha1.UnblockPinRequest{
		Puk: bytes.Clone(puk), NewPin: bytes.Clone(next), AllowLastTry: last})))
}

func (a rpcSetup) SetManagementKey(ctx context.Context, current, next []byte) error {
	return rpcErr(a.h.SetManagementKey(ctx, connect.NewRequest(&cardv1alpha1.SetManagementKeyRequest{
		CurrentKey: bytes.Clone(current), NewKey: bytes.Clone(next)})))
}

func (a rpcSetup) CheckManagementKey(ctx context.Context, key []byte) (CardKeyCheck, error) {
	return CardKeyCheck{}, rpcErr(a.h.CheckManagementKey(ctx, connect.NewRequest(&cardv1alpha1.CheckManagementKeyRequest{Key: bytes.Clone(key)})))
}

func (a rpcSetup) MakeKey(ctx context.Context, purpose string, key []byte) (CardNewKey, error) {
	return CardNewKey{}, rpcErr(a.h.MakeKey(ctx, connect.NewRequest(&cardv1alpha1.MakeKeyRequest{Purpose: purpose, ManagementKey: bytes.Clone(key)})))
}

func (a rpcSetup) DeleteKey(ctx context.Context, slot string, spki, key []byte) error {
	return rpcErr(a.h.DeleteKey(ctx, connect.NewRequest(&cardv1alpha1.DeleteKeyRequest{
		Slot: slot, ExpectedSpkiDer: spki, ManagementKey: bytes.Clone(key)})))
}

func (a rpcSetup) WriteCertificate(ctx context.Context, w CardCertificateWrite, key []byte) error {
	return rpcErr(a.h.WriteCertificate(ctx, connect.NewRequest(&cardv1alpha1.WriteCertificateRequest{
		Slot: w.Slot, Certificate: w.Certificate, Replace: w.Replace, Remove: w.Remove, ManagementKey: bytes.Clone(key)})))
}

func (a rpcSetup) ReadCertificate(ctx context.Context, slot string) ([]byte, error) {
	return nil, rpcErr(a.h.ReadCertificate(ctx, connect.NewRequest(&cardv1alpha1.ReadCertificateRequest{Slot: slot})))
}

func (a rpcSetup) ReadUnacceptedAttestation(ctx context.Context, slot string) (CardUnaccepted, error) {
	return CardUnaccepted{}, rpcErr(a.h.ReadUnacceptedAttestation(ctx, connect.NewRequest(&cardv1alpha1.ReadUnacceptedAttestationRequest{Slot: slot})))
}

func goSetup(t *testing.T, s *Service) CardSetup {
	t.Helper()
	c, err := s.CardSetup()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// facts is what a refusal states, read from either form of it.
type facts struct {
	code          connect.Code
	reason, field string
	change        cardv1alpha1.CardChange
	parts         []cardv1alpha1.CardPart
	tries         int // -1: none stated
}

func factsOf(t *testing.T, err error) facts {
	t.Helper()
	var ce *CardError
	var out *cardv1alpha1.CardOutcome
	var wire *connect.Error
	switch {
	case errors.As(err, &ce):
		wire, out = ce.wire, ce.outcome
	case errors.As(err, &wire):
		out = outcomeOf(err)
	default:
		t.Fatalf("no refusal: %v", err)
	}
	e := &CardError{wire: wire, outcome: out}
	f := facts{code: wire.Code(), reason: e.Reason(), field: e.Field(), change: out.GetChange(), parts: out.GetParts(), tries: -1}
	if out.TriesLeft != nil {
		f.tries = int(out.GetTriesLeft())
	}
	return f
}

var kinds = []error{ErrCardWrongSecret, ErrCardBlocked, ErrCardTooFewTries, ErrCardNoTouch, ErrCardValue, ErrCardGone, ErrCardOutcomeUnknown}

// refusalCase is one refusal, run on both paths from the same start.
type refusalCase struct {
	name    string
	options pivtest.Options
	attest  attestAs
	word    struct {
		ins   byte
		sw    uint16
		carry bool
	}
	driver func(o *Options)
	ready  func(t *testing.T, w *world, c *fakeCard, r running)
	call   func(ctx context.Context, c CardSetup) error
	code   connect.Code
	reason string
	change cardv1alpha1.CardChange
	parts  []cardv1alpha1.CardPart
	kinds  []error
}

func refusalCases() []refusalCase {
	b := func(s string) []byte { return []byte(s) }
	mk := factoryManagementKey
	cp := func(cur, next string, last bool) func(context.Context, CardSetup) error {
		return func(ctx context.Context, c CardSetup) error { return c.ChangePin(ctx, b(cur), b(next), last) }
	}
	ck := func(cur, next string, last bool) func(context.Context, CardSetup) error {
		return func(ctx context.Context, c CardSetup) error { return c.ChangePuk(ctx, b(cur), b(next), last) }
	}
	check := func(puk string, last bool) func(context.Context, CardSetup) error {
		return func(ctx context.Context, c CardSetup) error { return c.CheckPuk(ctx, b(puk), last) }
	}
	unblock := func(puk, next string, last bool) func(context.Context, CardSetup) error {
		return func(ctx context.Context, c CardSetup) error { return c.UnblockPin(ctx, b(puk), b(next), last) }
	}
	wrongPUKs := func(n int) func(*testing.T, *world, *fakeCard, running) {
		return func(t *testing.T, _ *world, _ *fakeCard, r running) {
			t.Helper()
			for range n {
				if r.changePuk("wrong-0", "abcdefg", true) == nil {
					t.Fatal("a wrong PUK was taken")
				}
			}
		}
	}
	wrongPINs := func(n int) func(*testing.T, *world, *fakeCard, running) {
		return func(t *testing.T, _ *world, _ *fakeCard, r running) {
			t.Helper()
			for range n {
				if r.changePin("wrong-0", "abcdefg", true) == nil {
					t.Fatal("a wrong PIN was taken")
				}
			}
		}
	}
	made := func(t *testing.T, _ *world, _ *fakeCard, r running) {
		t.Helper()
		if _, err := r.makeKey("root", mk); err != nil {
			t.Fatal(err)
		}
	}
	lose := func(t *testing.T, _ *world, c *fakeCard, r running) {
		t.Helper()
		c.dev.FailNext(usbccidtest.DirOut, usbccid.ErrGone)
		_, _ = r.card.Describe(context.Background(), connect.NewRequest(&cardv1alpha1.DescribeRequest{}))
	}
	object := func(b []byte) func(*testing.T, *world, *fakeCard, running) {
		return func(_ *testing.T, _ *world, c *fakeCard, _ running) { c.card.PutObject(pivtest.ObjectSlot9C, b) }
	}
	write := func(w CardCertificateWrite, key []byte) func(context.Context, CardSetup) error {
		return func(ctx context.Context, c CardSetup) error { return c.WriteCertificate(ctx, w, key) }
	}
	del := func(slot string, spki, key []byte) func(context.Context, CardSetup) error {
		return func(ctx context.Context, c CardSetup) error { return c.DeleteKey(ctx, slot, spki, key) }
	}
	makeKey := func(purpose string, key []byte) func(context.Context, CardSetup) error {
		return func(ctx context.Context, c CardSetup) error { _, err := c.MakeKey(ctx, purpose, key); return err }
	}
	setKey := func(cur, next []byte) func(context.Context, CardSetup) error {
		return func(ctx context.Context, c CardSetup) error { return c.SetManagementKey(ctx, cur, next) }
	}
	read := func(slot string) func(context.Context, CardSetup) error {
		return func(ctx context.Context, c CardSetup) error { _, err := c.ReadCertificate(ctx, slot); return err }
	}
	unaccepted := func(slot string) func(context.Context, CardSetup) error {
		return func(ctx context.Context, c CardSetup) error {
			_, err := c.ReadUnacceptedAttestation(ctx, slot)
			return err
		}
	}
	canceled := func(f func(context.Context, CardSetup) error) func(context.Context, CardSetup) error {
		return func(ctx context.Context, c CardSetup) error {
			ctx, cancel := context.WithCancel(ctx)
			cancel()
			return f(ctx, c)
		}
	}

	const (
		denied  = connect.CodePermissionDenied
		invalid = connect.CodeInvalidArgument
		before  = connect.CodeFailedPrecondition
		gone    = connect.CodeUnavailable
	)
	k := func(e ...error) []error { return e }
	cases := []refusalCase{
		{name: "the host's rule", driver: func(o *Options) {
			o.Card.Allow = func(context.Context, CardCall) error { return errors.New("no") }
		}, call: check(factoryPUK, false), code: denied, reason: reasonCaller, change: sentNothing},

		{name: "a PIN of a wrong length", call: cp("123", testPIN, false), code: invalid, reason: reasonPIN, change: sentNothing},
		{name: "a new PIN not taken", call: cp(factoryPIN, factoryPIN, false), code: invalid, reason: reasonValue, change: sentNothing, kinds: k(ErrCardValue)},
		{name: "a PUK of a wrong length", call: ck("123", testPUK, false), code: invalid, reason: reasonPUK, change: sentNothing},
		{name: "a new PUK not taken", call: ck(testPUK, testPUK, false), code: invalid, reason: reasonValue, change: sentNothing, kinds: k(ErrCardValue)},
		{name: "a PUK to check of a wrong length", call: check("123456789", false), code: invalid, reason: reasonPUK, change: sentNothing},
		{name: "a new PIN of UnblockPin not taken", call: unblock(factoryPUK, factoryPIN, false), code: invalid, reason: reasonValue, change: sentNothing, kinds: k(ErrCardValue)},

		{name: "a wrong PIN", call: cp("wrong-0", testPIN, false), code: denied, reason: reasonPIN, change: wasAnswered,
			parts: []cardv1alpha1.CardPart{partPINTries}, kinds: k(ErrCardWrongSecret)},
		{name: "a wrong PUK", call: ck("wrong-0", testPUK, false), code: denied, reason: reasonPUK, change: wasAnswered,
			parts: []cardv1alpha1.CardPart{partPUKTries}, kinds: k(ErrCardWrongSecret)},
		{name: "a wrong PUK checked", call: check("wrong-0", false), code: denied, reason: reasonPUK, change: wasAnswered,
			parts: []cardv1alpha1.CardPart{partPUKTries}, kinds: k(ErrCardWrongSecret)},
		{name: "a wrong last PIN", ready: wrongPINs(2), call: cp("wrong-0", testPIN, true), code: before, reason: reasonBlocked, change: wasAnswered,
			parts: []cardv1alpha1.CardPart{partPINTries}, kinds: k(ErrCardWrongSecret, ErrCardBlocked)},
		{name: "a wrong last PUK checked", ready: wrongPUKs(2), call: check("wrong-0", true), code: before, reason: reasonPUKBlocked, change: wasAnswered,
			parts: []cardv1alpha1.CardPart{partPUKTries}, kinds: k(ErrCardWrongSecret, ErrCardBlocked)},
		{name: "a blocked PIN", ready: wrongPINs(3), call: cp(factoryPIN, testPIN, true), code: before, reason: reasonBlocked, change: sentNothing, kinds: k(ErrCardBlocked)},
		{name: "a blocked PUK", ready: wrongPUKs(3), call: check(factoryPUK, true), code: before, reason: reasonPUKBlocked, change: sentNothing, kinds: k(ErrCardBlocked)},
		{name: "one try of the PIN", ready: wrongPINs(2), call: cp(factoryPIN, testPIN, false), code: before, reason: reasonRetries, change: sentNothing, kinds: k(ErrCardTooFewTries)},
		{name: "one try of the PUK", ready: wrongPUKs(2), call: ck(factoryPUK, testPUK, false), code: before, reason: reasonPUKRetries, change: sentNothing, kinds: k(ErrCardTooFewTries)},
		{name: "one try of the PUK checked", ready: wrongPUKs(2), call: check(factoryPUK, false), code: before, reason: reasonPUKRetries, change: sentNothing, kinds: k(ErrCardTooFewTries)},
		{name: "a PIN that is not blocked", call: unblock(factoryPUK, testPIN, false), code: before, reason: reasonNotBlocked, change: sentNothing},

		{name: "a management key of a wrong length", call: setKey(mk[:16], hostKey), code: invalid, reason: reasonManagementKey, change: sentNothing},
		{name: "a new management key not taken", call: setKey(mk, mk), code: invalid, reason: reasonValue, change: sentNothing, kinds: k(ErrCardValue)},
		{name: "a wrong management key", call: setKey(otherKey, hostKey), code: denied, reason: reasonManagementKey, change: sentNothing, kinds: k(ErrCardWrongSecret)},
		{name: "no touch", options: pivtest.Options{ManagementKey: hostKey, ManagementKeyTouch: true}, call: makeKey("root", hostKey),
			code: before, reason: reasonManagementOrTouch, change: sentNothing, kinds: k(ErrCardNoTouch)},
		{name: "another type of management key", options: pivtest.Options{ManagementKey: bytes.Repeat([]byte{3, 4}, 16), ManagementKeyAlgorithm: pivtest.AlgAES256},
			call: setKey(otherKey, hostKey), code: before, reason: reasonManagementType, change: sentNothing},

		{name: "an undeclared purpose", call: makeKey("other", mk), code: invalid, reason: reasonPurpose, change: sentNothing},
		{name: "a slot that holds a key", ready: made, call: makeKey("root", mk), code: connect.CodeAlreadyExists, reason: reasonOccupied, change: sentNothing},
		{name: "a slot that holds an object", ready: object(pivtest.CertificateObject([]byte{1})), call: write(CardCertificateWrite{Slot: "9c", Certificate: []byte{2}}, mk),
			code: connect.CodeAlreadyExists, reason: reasonOccupied, change: sentNothing},
		{name: "no such slot", call: del("f9", []byte{1}, mk), code: invalid, reason: reasonSlot, change: sentNothing},
		{name: "no expected key", call: del("9c", nil, mk), code: invalid, reason: reasonExpectedKey, change: sentNothing},
		{name: "another key", ready: made, call: del("9c", []byte{1}, mk), code: before, reason: reasonExpectedKey, change: sentNothing},
		{name: "no key to delete", call: del("9c", []byte{1}, mk), code: connect.CodeNotFound, reason: reasonAbsent, change: sentNothing},
		{name: "no certificate to read", call: read("9c"), code: connect.CodeNotFound, reason: reasonAbsent, change: sentNothing},
		{name: "no certificate to remove", call: write(CardCertificateWrite{Slot: "9c", Remove: true}, mk), code: connect.CodeNotFound, reason: reasonAbsent, change: sentNothing},
		{name: "a certificate too large", call: write(CardCertificateWrite{Slot: "9c", Certificate: make([]byte, 3055)}, mk), code: invalid, reason: reasonCertificate, change: sentNothing},
		{name: "a certificate of another form", ready: object([]byte{0x53, 0x06, 0x70, 0x01, 0xAA, 0x71, 0x01, 0x01}), call: read("9c"),
			code: before, reason: reasonCertificate, change: sentNothing},
		{name: "a served key", ready: made, call: unaccepted("9c"), code: before, reason: reasonServed, change: sentNothing},
		{name: "no room for the certificate", call: write(CardCertificateWrite{Slot: "9c", Certificate: []byte{1}}, mk), code: before, reason: reasonCertificate, change: wasAnswered},
		{name: "a new value that the card does not take", call: check(factoryPUK, false), code: before, reason: reasonValue, change: wasAnswered, kinds: k(ErrCardValue)},
		{name: "a bad attestation", attest: attestAs{serial: 7}, call: makeKey("root", mk), code: before, reason: reasonAttestation, change: wasAnswered,
			parts: []cardv1alpha1.CardPart{partKey}},
		{name: "an attestation not given", call: makeKey("root", mk), code: gone, reason: reasonUnread, change: wasAnswered, parts: []cardv1alpha1.CardPart{partKey}},

		{name: "a full queue", driver: func(o *Options) { o.Queue = 1 }, ready: func(_ *testing.T, _ *world, _ *fakeCard, r running) {
			r.s.queue <- struct{}{}
		}, call: check(factoryPUK, false), code: connect.CodeResourceExhausted, reason: reasonBusy, change: sentNothing},
		{name: "a caller that is gone", ready: func(_ *testing.T, _ *world, _ *fakeCard, r running) {
			r.s.card <- struct{}{}
		}, call: canceled(check(factoryPUK, false)), code: connect.CodeCanceled, reason: reasonCanceled, change: sentNothing, kinds: k(context.Canceled)},
		{name: "a card that is gone", ready: func(_ *testing.T, _ *world, c *fakeCard, _ running) {
			c.dev.FailNext(usbccidtest.DirOut, usbccid.ErrGone)
		}, call: check(factoryPUK, false), code: gone, reason: reasonCard, change: sentNothing, kinds: k(ErrCardGone)},
		{name: "a reader that another holds", ready: func(t *testing.T, w *world, c *fakeCard, r running) {
			lose(t, w, c, r)
			c.dev.HoldInterface()
		}, call: check(factoryPUK, false), code: gone, reason: reasonInterfaceBusy, change: sentNothing, kinds: k(ErrCardGone)},
		{name: "an unclear answer", call: check(factoryPUK, false), code: connect.CodeInternal, reason: reasonStore, change: isUnknown,
			parts: []cardv1alpha1.CardPart{partPUKTries}, kinds: k(ErrCardOutcomeUnknown)},
		{name: "an older card", ready: made, call: nil, code: before, reason: reasonFirmware, change: wasAnswered},
	}
	// The cases whose card answers one instruction with a word, and the one whose call needs the key that was made.
	set := func(name string, ins byte, sw uint16) {
		for i := range cases {
			if cases[i].name == name {
				cases[i].word.ins, cases[i].word.sw = ins, sw
				return
			}
		}
		panic("no case " + name)
	}
	set("no room for the certificate", 0xDB, 0x6A84)
	set("a new value that the card does not take", 0x24, 0x6985)
	set("an attestation not given", 0xF9, 0x6F00)
	set("an unclear answer", 0x24, 0x6F00)
	set("an older card", 0xF6, 0x6D00)
	return cases
}

// Every refusal says the same on both paths: the code, the reason, the field, what became of the card and the tries; and the Go error is
// of the kinds that the case names, and of no other.
func TestEveryRefusalHoldsOnBothPaths(t *testing.T) {
	for _, v := range refusalCases() {
		t.Run(v.name, func(t *testing.T) {
			var got [2]facts
			for path, name := range []string{"RPC", "Go"} {
				w := newWorld(t)
				var c *fakeCard
				var wc *wordCard
				if v.word.ins != 0 {
					c, wc = w.addWordCard(v.options, v.word.ins, v.word.sw, v.word.carry)
				} else {
					c = w.addCard(v.options, v.attest)
				}
				o := cardOptions()
				if v.driver != nil {
					v.driver(&o)
				}
				r := w.run(o)
				call := v.call
				if v.ready != nil {
					v.ready(t, w, c, r)
				}
				if call == nil { // DeleteKey of the key that was made
					at := r.describe(t)
					spki := slotState(t, at, "9c").GetSpkiDer()
					call = func(ctx context.Context, c CardSetup) error {
						return c.DeleteKey(ctx, "9c", spki, factoryManagementKey)
					}
				}
				if wc != nil {
					wc.on = true
				}
				var setup CardSetup = rpcSetup{cardService{s: r.s}}
				if name == "Go" {
					setup = goSetup(t, r.s)
				}
				err := call(context.Background(), setup)
				// Give back what the case took, so that the driver can close.
				select {
				case <-r.s.card:
				default:
				}
				select {
				case <-r.s.queue:
				default:
				}
				got[path] = factsOf(t, err)
				if f := got[path]; f.code != v.code || f.reason != v.reason || f.change != v.change || !slices.Equal(f.parts, v.parts) {
					t.Errorf("%s: %+v, want %v %s %v %v", name, f, v.code, v.reason, v.change, v.parts)
				}
				if name != "Go" {
					continue
				}
				var ce *CardError
				if !errors.As(err, &ce) {
					t.Fatalf("Go: not a *CardError: %v", err)
				}
				for _, kind := range append(slices.Clone(kinds), context.Canceled) {
					if errors.Is(err, kind) != slices.Contains(v.kinds, kind) {
						t.Errorf("Go: errors.Is(%v, %v) = %t", err, kind, errors.Is(err, kind))
					}
				}
				tries := slices.Contains(v.parts, partPINTries) || slices.Contains(v.parts, partPUKTries)
				changed := len(v.parts) > 0 && slices.ContainsFunc(v.parts, func(p cardv1alpha1.CardPart) bool { return p != partPINTries && p != partPUKTries })
				if ce.Sent() != (v.change != sentNothing) || ce.MayHaveSpentTry() != tries || ce.MayHaveChanged() != changed {
					t.Errorf("Go: sent %t, a try %t, changed %t", ce.Sent(), ce.MayHaveSpentTry(), ce.MayHaveChanged())
				}
			}
			if a, b := got[0], got[1]; a.code != b.code || a.reason != b.reason || a.field != b.field || a.change != b.change ||
				a.tries != b.tries || !slices.Equal(a.parts, b.parts) {
				t.Errorf("RPC says %+v, Go says %+v", a, b)
			}
		})
	}
}

// A wrong secret comes with the tries left.
func TestTheGoErrorOfAWrongSecretSaysTheTriesLeft(t *testing.T) {
	w := newWorld(t)
	w.addCard(pivtest.Options{}, attestAs{})
	c := goSetup(t, w.run(cardOptions()).s)
	var ce *CardError
	err := c.CheckPuk(context.Background(), []byte("wrong-00"), false)
	if !errors.As(err, &ce) || !errors.Is(err, ErrCardWrongSecret) {
		t.Fatalf("%v", err)
	}
	if n, ok := ce.TriesLeft(); !ok || n != 2 {
		t.Errorf("%d %t", n, ok)
	}
}

// The calls that succeed, in Go, one after the other on one card: what each returns is the state that the next one reads.
func TestTheCallsInGo(t *testing.T) {
	w := newWorld(t)
	w.addCard(pivtest.Options{}, attestAs{})
	o := cardOptions()
	o.Card = nil
	s, err := w.start(o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CardSetup(); !errors.Is(err, ErrCardOff) {
		t.Errorf("CardSetup of a driver with the service off: %v", err)
	}
	_ = s.Close()

	var asked []string
	o = cardOptions()
	o.Card.Allow = func(_ context.Context, call CardCall) error { asked = append(asked, call.Verb); return nil }
	r := w.run(o)
	c, ctx := goSetup(t, r.s), context.Background()
	do := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	pin, puk := []byte(testPIN), []byte(testPUK)
	do(c.ChangePin(ctx, []byte(factoryPIN), pin, false))
	do(c.ChangePuk(ctx, []byte(factoryPUK), puk, false))
	do(c.CheckPuk(ctx, puk, false))
	for range 3 {
		if c.ChangePin(ctx, []byte("wrong-0"), []byte("abcdefg"), true) == nil {
			t.Fatal("a wrong PIN was taken")
		}
	}
	do(c.UnblockPin(ctx, puk, pin, false))
	do(c.SetManagementKey(ctx, factoryManagementKey, hostKey))
	d, err := c.Describe(ctx)
	do(err)
	if d.Serial != pivtest.DefaultSerial || d.PIN.Factory != CardNo || d.PIN.TriesLeft != 3 || d.PUK.TriesTotal != 3 ||
		d.ManagementKey.Touch != CardYes || d.ManagementKey.Algorithm != "AES-192" || len(d.Slots) != 24 {
		t.Errorf("%+v", d)
	}
	fc := w.bus.cards[0]
	fc.card.Touch(0)
	res, err := c.CheckManagementKey(ctx, hostKey)
	do(err)
	if res.Result != CardKeyRight {
		t.Errorf("%+v", res)
	}
	fc.card.Touch(0)
	k, err := c.MakeKey(ctx, "root", hostKey)
	do(err)
	if k.Slot != "9c" || len(k.SPKI) == 0 || k.PINPolicy != "always" || k.TouchPolicy != "always" {
		t.Errorf("%+v", k)
	}
	cert := []byte("the octets of the host")
	fc.card.Touch(0)
	do(c.WriteCertificate(ctx, CardCertificateWrite{Slot: "9c", Certificate: cert}, hostKey))
	got, err := c.ReadCertificate(ctx, "9c")
	do(err)
	if !bytes.Equal(got, cert) {
		t.Errorf("%q", got)
	}
	fc.card.Touch(0)
	do(c.DeleteKey(ctx, "9c", k.SPKI, hostKey))
	if _, err := c.ReadUnacceptedAttestation(ctx, "9c"); err == nil {
		t.Error("an attestation of an empty slot")
	}
	for _, verb := range []string{"ChangePin", "ChangePuk", "CheckPuk", "UnblockPin", "SetManagementKey", "Describe", "CheckManagementKey",
		"MakeKey", "WriteCertificate", "ReadCertificate", "DeleteKey", "ReadUnacceptedAttestation"} {
		if !slices.Contains(asked, verb) {
			t.Errorf("the rule was not asked about %s", verb)
		}
	}
	pivtest.RequireNoForbidden(t, fc.card)
}

// ReadUnacceptedAttestation in Go hands out copies: a caller that writes them changes nothing of the driver's.
func TestTheUnacceptedAttestationInGoIsACopy(t *testing.T) {
	w := newWorld(t)
	newer, err := attesttest.NewPKI(attesttest.PKIOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fc := w.addCard(pivtest.Options{}, attestAs{pki: newer})
	fc.card.PutObject(pivtest.ObjectAttestation, pivtest.CertificateObject(newer.F9.Raw))
	r := w.run(cardOptions())
	c, ctx := goSetup(t, r.s), context.Background()
	if _, err := c.MakeKey(ctx, "root", factoryManagementKey); err == nil {
		t.Fatal("an unknown issuer was taken")
	}
	u, err := c.ReadUnacceptedAttestation(ctx, "9c")
	if err != nil || u.Failure != CardFailureChain || len(u.Attestation) == 0 {
		t.Fatalf("%+v %v", u, err)
	}
	clear(u.Signer)
	if !bytes.Equal(r.s.signer, newer.F9.Raw) {
		t.Error("the caller wrote into the driver's certificate")
	}
}
