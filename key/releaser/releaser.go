// Package releaser is the PIN release of a card driver: the service atoom.key.pinrelease.v1alpha1.PinReleaseService (records 0080 and
// 0084), its checks and their order, its refusal words, the one open request and the stop after a refused PIN. Every card driver serves
// the release with it, so that there is one set of rules. The texts and the seal are those of key/pinrelease.
//
// The PIN never leaves the driver's process: an unlocked driver seals the PIN it holds to a request (Seal), and a locked driver makes a
// one-time key and the text of its own request (Begin), opens the answer with the key, then gives the PIN to its card once (Finish), as
// its unlock service does.
//
// The caller (the carrier) only carries texts; the driver makes the checks that a compromised carrier must not be able to skip, with
// its own crypto. It seals only to a request signed by the pin-release key that its host names for another node of its own group
// (PeerKeys), and only when its host allows it (Allow), and it opens only an answer signed likewise for the request it began itself.
// The pin-release key signs without the PIN, so the driver signs with it only the texts written here, from the driver's own
// configuration: the request in Begin and the answer in Seal; its key port refuses the purpose. So a carrier can neither have the PIN
// sealed to a key of its own nor spend the card's PIN tries with an answer that no listed peer card's driver wrote, and a released PIN
// that the card refused stops the release until a person unlocks the board (stop.go). What the driver cannot see stays the host's:
// revocation (PeerKeys), and whether a request was answered before (Allow).
//
// The driver keeps the card. This package reaches it through Card, one locked step at a time, and holds no PIN of its own: it sees one
// only inside Locked.WithPIN, and an opened one only long enough to give it to Locked.TryPIN.
package releaser

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha512"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/codec"
	pinreleasev1alpha1 "atoom.id/key/gen/atoom/key/pinrelease/v1alpha1"
	"atoom.id/key/gen/atoom/key/pinrelease/v1alpha1/pinreleasev1alpha1connect"
	"atoom.id/key/pinrelease"
)

// Card is what a card driver gives the release.
type Card interface {
	// Lock takes the driver's card for one step of a call. Until the step's Release, no other call talks to the card, changes or
	// drops the held PIN, or calls Releaser.Drop or Releaser.Unlocked. The error is the driver's refusal (busy, canceled, closed).
	Lock(ctx context.Context, method string) (Locked, *connect.Error)
}

// Locked is the driver's card, taken for one step.
type Locked interface {
	// PINHeld says that the driver holds a PIN, of any kind: there is nothing to release to it.
	PINHeld() bool
	// CanRelease says that the driver holds a PIN that may be released to another board now.
	CanRelease() bool
	// WithPIN runs use with that PIN and wipes the copy when use returns; use does not keep it. False, and use is not run, when the
	// driver holds no PIN that may be released.
	WithPIN(use func(pin []byte)) bool
	// Sign signs a text with the pin-release key: ES384 over SHA-384 of the text, ASN.1 DER. It needs no PIN, and the signature is
	// verified with the key's public key before it is returned. The error is the driver's refusal.
	Sign(ctx context.Context, method string, text []byte) ([]byte, *connect.Error)
	// TryPIN gives a released PIN to the card once, by the rules of the driver's unlock, and holds it when the card takes it. The
	// error is the driver's refusal. stop says that the card refused the PIN, is blocked, or may have counted a try: no released PIN
	// is tried again until a person unlocks the board. The caller wipes pin.
	TryPIN(ctx context.Context, method string, pin []byte) (stop bool, cerr *connect.Error)
	// Release gives the card back.
	Release()
}

// ReleaseRequest is what Allow is asked about: what the driver read from a request text whose signature it has verified.
type ReleaseRequest struct {
	Node  string    // the node that asks, not this one
	ID    string    // the request id, a UUIDv7
	Time  time.Time // the time that the id carries, by the clock of the driver that made the request
	Group string    // the group of the request, which is the driver's own
	// RequestSHA384 is SHA-384 of the request text that the driver verified, the text it seals to when allowed.
	RequestSHA384 [sha512.Size384]byte
}

// ErrNoAllow is a driver whose host gives it the peers' keys and no rule of its own: it does not start.
var ErrNoAllow = errors.New("releaser: the PIN release is on (PeerKeys) and the host sets no Allow")

// Config is what a card driver configures the release with.
type Config struct {
	// Card is the driver's card.
	Card Card
	// Group and Node name the board, as the texts carry them.
	Group, Node string
	// Domains are the first fields of the texts (key/pinrelease).
	Domains pinrelease.Domains
	// Peers names the keys of the other boards. With one, the release is on and Allow is required; none refuses every Seal and Finish.
	Peers PeerKeys
	// Allow is the host's last word on a release: it runs in Seal after the signature of the request is verified and before the PIN
	// is sealed, and an error seals nothing (reason "refused"). Here the host judges the age of the request and whether it was
	// answered before. A carrier may ask to Seal the same text again, after a failed write of its own: the request then has the same
	// ID and the same RequestSHA384, and a host can allow it, while the same ID with another digest is another text and a replay of
	// the id. The error text is logged, so it names a step and never a value. It is called by several calls at once.
	Allow func(ctx context.Context, r ReleaseRequest) error
	// StateDir keeps the stop that a refused released PIN leaves, so that a restart does not try another. Empty: in memory only.
	StateDir string
	// StoppedWarning is the journal line when a stop is found at the start; empty for a plain one.
	StoppedWarning string
	// Now is the driver's clock, for the id of a request; nil means time.Now.
	Now func() time.Time
	// Log is the driver's logger, read at each line.
	Log func() *slog.Logger
	// Refuse writes the driver's journal line of a refusal at the level, with its caller, and returns the refusal.
	Refuse func(ctx context.Context, level slog.Level, method string, code connect.Code, reason, field string) *connect.Error
	// Fail is called, with the card locked, when the stop cannot be saved: the driver ends, so that no restart forgets it unseen.
	Fail func(error)
}

// The reasons of the refusals made here; the contract lists them per call. The driver's own come from the card (Locked.Sign,
// Locked.TryPIN). The contract also has "no_pin", for a driver that holds no PIN to give; a card driver says "locked".
const (
	reasonUnlocked   = "unlocked"     // the driver holds a PIN already: nothing to release to it
	reasonLocked     = "locked"       // the driver holds no PIN to give
	reasonOneTimeKey = "one_time_key" // no request is open: there is no one-time key
	reasonSealed     = "sealed"       // the sealed PIN does not open
	reasonRequest    = "request_text" // the request text is not of the format, or not this node's
	reasonPeerKeys   = "peer_keys"    // the host's own list of keys is missing or refused
	reasonBoundary   = "boundary"     // the request or answer is of another group (the word is the name in the signed text)
	reasonUnlisted   = "peer"         // the other node is this one, or the host lists no pin-release key for it
	reasonSignature  = "signature"    // the signature does not verify with the peer's pin-release key
	reasonAnswer     = "answer_text"  // the answer is not of the format, or not for the request in flight
	reasonPINRefused = "pin_refused"  // the card refused a released PIN before: a person unlocks the board
	reasonNotAllowed = "refused"      // the host's Allow said no
	reasonStore      = "store"        // an internal failure
)

// The method names of the PIN release in the journal.
const (
	methodBegin  = "PinRelease.Begin"
	methodSeal   = "PinRelease.Seal"
	methodFinish = "PinRelease.Finish"
)

// oneTime is the one-time key of the request in flight and the text the driver wrote for it. The card is locked when it is read or
// written.
type oneTime struct {
	key  *ecdh.PrivateKey
	id   string
	text []byte
}

// Releaser is the PIN release of one driver.
type Releaser struct {
	cfg Config
	// Read and written with the card locked.
	open *oneTime
	stop stop
}

// New checks the configuration and reads the stop of the state directory. A state directory that cannot be written stops the start.
func New(cfg Config) (*Releaser, error) {
	if err := cfg.Domains.Check(); err != nil {
		return nil, err
	}
	if cfg.Peers != nil && cfg.Allow == nil {
		return nil, ErrNoAllow
	}
	if cfg.Card == nil || cfg.Log == nil || cfg.Refuse == nil || cfg.Fail == nil {
		return nil, errors.New("releaser: the card, the logger, the refusal and the end of the driver are required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.StoppedWarning == "" {
		cfg.StoppedWarning = "a released PIN was refused by the card before: no PIN release until a person unlocks the board"
	}
	r := &Releaser{cfg: cfg, stop: stop{dir: cfg.StateDir}}
	if err := r.stop.restore(cfg.Log(), cfg.StoppedWarning); err != nil {
		return nil, err
	}
	return r, nil
}

// Handler returns the Connect handler of the PIN release service, to mount for the carrier alone.
func (r *Releaser) Handler(opts ...connect.HandlerOption) (string, http.Handler) {
	return pinreleasev1alpha1connect.NewPinReleaseServiceHandler(service{r: r}, codec.HandlerOptions(opts...)...)
}

// Unlocked says that a person unlocked the board: a released PIN that the card refused before no longer stops the release. The caller
// holds the card.
func (r *Releaser) Unlocked() { r.stop.clear(r.cfg.Log()) }

// Drop forgets the open request: the card is gone, or the driver is closing. The caller holds the card.
func (r *Releaser) Drop() { r.open = nil }

// refuse is a refusal at the level of a warning.
func (r *Releaser) refuse(ctx context.Context, method string, code connect.Code, reason, field string) *connect.Error {
	return r.cfg.Refuse(ctx, slog.LevelWarn, method, code, reason, field)
}

// internalRefusal is an internal failure of a PIN release call, logged without a value.
func (r *Releaser) internalRefusal(ctx context.Context, method string) *connect.Error {
	return r.refuse(ctx, method, connect.CodeInternal, reasonStore, "")
}

// service is the RPC form of the Releaser.
type service struct{ r *Releaser }

var _ pinreleasev1alpha1connect.PinReleaseServiceHandler = service{}

// Begin makes the one-time key of a request and the request's text, in place of any earlier ones. The driver makes the id, with its
// own clock, writes its own group and node into the text and keeps it: Finish takes an answer for this text only. A driver that
// holds a PIN refuses: there is nothing to release to it.
func (s service) Begin(ctx context.Context, _ *connect.Request[pinreleasev1alpha1.BeginRequest]) (*connect.Response[pinreleasev1alpha1.BeginResponse], error) {
	r := s.r
	c, cerr := r.cfg.Card.Lock(ctx, methodBegin)
	if cerr != nil {
		return nil, cerr
	}
	defer c.Release()
	if c.PINHeld() {
		// A carrier asks an unlocked driver again and again, because nothing tells it when the driver is locked again (a restart, a
		// card that went away), and this refusal is the answer that means all is well. It is a debug line, not a warning: the answer
		// to the caller is the same, and it is no audit fact.
		return nil, r.cfg.Refuse(ctx, slog.LevelDebug, methodBegin, connect.CodeFailedPrecondition, reasonUnlocked, "")
	}
	// A released PIN was refused: no answer would be tried, so no request is made for a peer to seal one to.
	if r.stop.set {
		return nil, r.refuse(ctx, methodBegin, connect.CodeFailedPrecondition, reasonPINRefused, "")
	}
	id, err := pinrelease.NewID(r.cfg.Now())
	if err != nil {
		return nil, r.internalRefusal(ctx, methodBegin)
	}
	k, err := ecdh.P384().GenerateKey(rand.Reader)
	if err != nil {
		return nil, r.internalRefusal(ctx, methodBegin)
	}
	text, err := r.cfg.Domains.RequestText(pinrelease.Request{Boundary: r.cfg.Group, Node: r.cfg.Node, ID: id, Ephemeral: k.PublicKey().Bytes()})
	if err != nil {
		return nil, r.refuse(ctx, methodBegin, connect.CodeFailedPrecondition, reasonRequest, "")
	}
	sig, cerr := c.Sign(ctx, methodBegin, text)
	if cerr != nil {
		return nil, cerr
	}
	r.open = &oneTime{key: k, id: id, text: text}
	return connect.NewResponse(&pinreleasev1alpha1.BeginResponse{EphemeralPublic: k.PublicKey().Bytes(), RequestText: text, RequestSignatureDer: sig}), nil
}

// Seal seals the PIN this driver holds to the one-time key of a request, after it verified the request itself (a request of this
// group from another node, signed with the pin-release key that the host names for that node) and the host allowed it. The text it
// verifies is the one it seals to, byte for byte, and the one-time key is the one inside it. It writes the answer itself, as this
// node of this group, and signs it with the pin-release key. A group has one PIN, so the PIN that this card took is the PIN of the
// requesting card. A PIN that is dropped while the request is checked is not sealed.
func (s service) Seal(ctx context.Context, req *connect.Request[pinreleasev1alpha1.SealRequest]) (*connect.Response[pinreleasev1alpha1.SealResponse], error) {
	r := s.r
	text := req.Msg.GetRequestText()
	in, err := r.cfg.Domains.ParseRequest(text)
	if err != nil {
		return nil, r.refuse(ctx, methodSeal, connect.CodeInvalidArgument, reasonRequest, "request_text")
	}
	c, cerr := r.cfg.Card.Lock(ctx, methodSeal)
	if cerr != nil {
		return nil, cerr
	}
	can := c.CanRelease()
	c.Release()
	if !can {
		return nil, r.refuse(ctx, methodSeal, connect.CodeFailedPrecondition, reasonLocked, "")
	}
	if cerr := r.verifyPeer(ctx, methodSeal, in.Boundary, in.Node, text, req.Msg.GetRequestSignatureDer(), "request_signature_der"); cerr != nil {
		return nil, cerr
	}
	if cerr := r.allow(ctx, in, text); cerr != nil {
		return nil, cerr
	}
	c, cerr = r.cfg.Card.Lock(ctx, methodSeal)
	if cerr != nil {
		return nil, cerr
	}
	defer c.Release()
	var pub, sealed []byte
	if !c.WithPIN(func(pin []byte) { pub, sealed, err = r.cfg.Domains.Seal(pin, text) }) {
		return nil, r.refuse(ctx, methodSeal, connect.CodeFailedPrecondition, reasonLocked, "")
	}
	if err != nil {
		return nil, r.internalRefusal(ctx, methodSeal)
	}
	at, err := r.cfg.Domains.AnswerText(pinrelease.Answer{
		Boundary: r.cfg.Group, Releaser: r.cfg.Node, Requester: in.Node, ID: in.ID, RequestSHA384: pinrelease.Digest(text),
		Ephemeral: pub, Sealed: sealed,
	})
	if err != nil {
		return nil, r.internalRefusal(ctx, methodSeal)
	}
	sig, cerr := c.Sign(ctx, methodSeal, at)
	if cerr != nil {
		return nil, cerr
	}
	r.cfg.Log().Info("sealed the PIN to a verified request of a peer", "node", in.Node, "request", in.ID)
	return connect.NewResponse(&pinreleasev1alpha1.SealResponse{AnswerText: at, AnswerSignatureDer: sig}), nil
}

// allow asks the host about a request whose signature is verified. Anything but a plain yes refuses.
func (r *Releaser) allow(ctx context.Context, in pinrelease.Request, text []byte) *connect.Error {
	at, err := pinrelease.UUIDv7Time(in.ID)
	if err != nil {
		return r.refuse(ctx, methodSeal, connect.CodeInvalidArgument, reasonRequest, "request_text")
	}
	if r.cfg.Allow == nil {
		return r.refuse(ctx, methodSeal, connect.CodeFailedPrecondition, reasonNotAllowed, "")
	}
	ask := ReleaseRequest{Node: in.Node, ID: in.ID, Time: at, Group: in.Boundary, RequestSHA384: sha512.Sum384(text)}
	if err := r.cfg.Allow(ctx, ask); err != nil {
		r.cfg.Log().Warn("a PIN release refused: not allowed by the host", "call", methodSeal, "node", in.Node, "request", in.ID, "why", err.Error())
		return r.refuse(ctx, methodSeal, connect.CodeFailedPrecondition, reasonNotAllowed, "")
	}
	return nil
}

// Finish takes a signed answer to the request this driver began, verifies it, opens it with the one-time key and gives the PIN to
// the card once. It verifies before it opens: an answer of this group from another node to this node's request in flight (its id
// and the SHA-384 of the text the driver wrote), and the answer's signature with the pin-release key that the host names for the
// releasing node. An answer that fails is no PIN attempt and leaves the one-time key in place; one that verifies uses the key once,
// whatever follows.
func (s service) Finish(ctx context.Context, req *connect.Request[pinreleasev1alpha1.FinishRequest]) (*connect.Response[pinreleasev1alpha1.FinishResponse], error) {
	r := s.r
	at := req.Msg.GetAnswerText()
	a, err := r.cfg.Domains.ParseAnswer(at)
	if err != nil {
		return nil, r.refuse(ctx, methodFinish, connect.CodeInvalidArgument, reasonAnswer, "answer_text")
	}
	c, cerr := r.cfg.Card.Lock(ctx, methodFinish)
	if cerr != nil {
		return nil, cerr
	}
	held, stopped, ot := c.PINHeld(), r.stop.set, r.open
	c.Release()
	switch {
	case held:
		return nil, r.refuse(ctx, methodFinish, connect.CodeFailedPrecondition, reasonUnlocked, "")
	case stopped:
		return nil, r.refuse(ctx, methodFinish, connect.CodeFailedPrecondition, reasonPINRefused, "")
	case ot == nil:
		return nil, r.refuse(ctx, methodFinish, connect.CodeFailedPrecondition, reasonOneTimeKey, "")
	}
	if a.Requester != r.cfg.Node || a.ID != ot.id || !bytes.Equal(a.RequestSHA384, pinrelease.Digest(ot.text)) {
		return nil, r.refuse(ctx, methodFinish, connect.CodeFailedPrecondition, reasonAnswer, "answer_text")
	}
	if cerr := r.verifyPeer(ctx, methodFinish, a.Boundary, a.Releaser, at, req.Msg.GetAnswerSignatureDer(), "answer_signature_der"); cerr != nil {
		return nil, cerr
	}
	c, cerr = r.cfg.Card.Lock(ctx, methodFinish)
	if cerr != nil {
		return nil, cerr
	}
	defer c.Release()
	if c.PINHeld() {
		return nil, r.refuse(ctx, methodFinish, connect.CodeFailedPrecondition, reasonUnlocked, "")
	}
	if r.stop.set {
		return nil, r.refuse(ctx, methodFinish, connect.CodeFailedPrecondition, reasonPINRefused, "")
	}
	if r.open != ot {
		// A new request replaced this one, or it was dropped, while the answer was verified: the answer is for a key that is gone.
		return nil, r.refuse(ctx, methodFinish, connect.CodeFailedPrecondition, reasonOneTimeKey, "")
	}
	r.open = nil // used once, whatever follows
	pin, err := r.cfg.Domains.Open(ot.key, ot.text, a.Ephemeral, a.Sealed)
	if err != nil {
		if errors.Is(err, pinrelease.ErrFormat) {
			return nil, r.refuse(ctx, methodFinish, connect.CodeInvalidArgument, reasonSealed, "answer_text")
		}
		return nil, r.refuse(ctx, methodFinish, connect.CodeFailedPrecondition, reasonSealed, "answer_text")
	}
	defer clear(pin)
	stop, cerr := c.TryPIN(ctx, methodFinish, pin)
	if stop {
		// The card refused the PIN, or is blocked: no released PIN is tried again, after a restart neither, until a
		// person unlocks the board.
		if err := r.stop.mark(); err != nil {
			// Fail closed: the stop holds in this process, and the driver exits rather than go on with a stop that a
			// restart would forget.
			r.cfg.Log().Error("the PIN release stop cannot be saved: the driver exits", "error", err.Error())
			r.cfg.Fail(err)
		}
	}
	if cerr != nil {
		return nil, cerr
	}
	r.cfg.Log().Info("unlocked by a peer's PIN release: the driver holds the PIN in locked memory", "releaser", a.Releaser, "request", a.ID)
	return connect.NewResponse(&pinreleasev1alpha1.FinishResponse{}), nil
}

// verifyPeer is the check of the other side of a PIN release, with the driver's own crypto: the group, a node that is not this one
// and whose pin-release key the host (PeerKeys) names, and an ES384 signature over the text by that key. It logs a refusal by its
// word and names, never a value.
func (r *Releaser) verifyPeer(ctx context.Context, method string, group, node string, text, sig []byte, sigField string) *connect.Error {
	if group != r.cfg.Group {
		r.cfg.Log().Warn("a PIN release of another group refused", "call", method)
		return r.refuse(ctx, method, connect.CodeFailedPrecondition, reasonBoundary, "")
	}
	pub, err := r.peerKey(ctx, node)
	if err != nil {
		r.logPeerRefusal(method, err, node)
		if errors.Is(err, ErrUnlisted) {
			return r.refuse(ctx, method, connect.CodeFailedPrecondition, reasonUnlisted, "")
		}
		return r.refuse(ctx, method, connect.CodeFailedPrecondition, reasonPeerKeys, "")
	}
	if !verifySigned(pub, text, sig) {
		r.cfg.Log().Warn("a PIN release refused: the signature", "call", method, "node", node)
		return r.refuse(ctx, method, connect.CodeFailedPrecondition, reasonSignature, sigField)
	}
	return nil
}
