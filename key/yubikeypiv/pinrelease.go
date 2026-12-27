package yubikeypiv

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/codec"
	"atoom.id/common/refusal"
	pinreleasev1alpha1 "atoom.id/key/gen/atoom/key/pinrelease/v1alpha1"
	"atoom.id/key/gen/atoom/key/pinrelease/v1alpha1/pinreleasev1alpha1connect"
	"atoom.id/key/pinrelease"
)

// The PIN release between boards, the service atoom.key.pinrelease.v1alpha1 (record 0080). The PIN never leaves this process: an
// unlocked driver seals the PIN it holds to a request (Seal), and a locked driver makes a one-time key and the text of its own
// request (Begin), opens the answer with the key, then gives the PIN to its card once (Finish), as the admin socket's Unlock does.
//
// The caller (the carrier) only carries texts; the driver makes the checks that a compromised carrier must not be able to skip, with
// its own crypto. It seals only to a request signed by the pin-release key that its host names for another node of its own group
// (Options.PeerKeys), and only when its host allows it (Options.Allow), and it opens only an answer signed likewise for the request
// it began itself. The pin-release key, slot 87, signs without the PIN, so the driver signs with it only the texts it writes itself,
// from its own configuration: the request in Begin and the answer in Seal; Sign refuses its purpose. So a carrier can neither have
// the PIN sealed to a key of its own nor spend the card's PIN tries with an answer that no listed peer card's driver wrote, and a
// released PIN that the card refused stops the release until a person unlocks the board (refused.go). What the driver cannot see
// stays the host's: revocation (PeerKeys), and the age and the reuse of a request id (Allow).

// The reasons of the refusals of the PIN release, besides those of the key port that the card gives. The contract's list also has
// "no_pin", for a driver that holds no PIN to give; this driver says "locked".
const (
	reasonUnlocked   = "unlocked"     // the driver holds a PIN already: nothing to release to it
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
)

// The method names of the PIN release in the journal.
const (
	methodBegin  = "PinRelease.Begin"
	methodSeal   = "PinRelease.Seal"
	methodFinish = "PinRelease.Finish"
)

// ReleaseRequest is what Options.Allow is asked about: what the driver read from a request text whose signature it has verified.
type ReleaseRequest struct {
	Node  string    // the node that asks, not this one
	ID    string    // the request id, a UUIDv7
	Time  time.Time // the time that the id carries, by the clock of whoever made the id
	Group string    // the group of the request, which is the driver's own (Options.Boundary)
}

// ErrNoAllow is a driver whose host gives it the peers' keys and no rule of its own: it does not start.
var ErrNoAllow = errors.New("yubikeypiv: the PIN release is on (PeerKeys) and the host sets no Allow")

// oneTime is the one-time key of the request in flight and the text the driver wrote for it. The caller holds mu.
type oneTime struct {
	key  *ecdh.PrivateKey
	id   string
	text []byte
}

// release is the PIN release service of the driver, apart from its key service, so that a host can serve the two apart.
type release struct{ s *Service }

var _ pinreleasev1alpha1connect.PinReleaseServiceHandler = release{}

// ReleaseHandler returns the Connect handler of the PIN release service, to mount for the carrier alone. It is not part of Handler.
func (s *Service) ReleaseHandler(opts ...connect.HandlerOption) (string, http.Handler) {
	return pinreleasev1alpha1connect.NewPinReleaseServiceHandler(release{s: s}, codec.HandlerOptions(opts...)...)
}

// Begin makes the one-time key of a request and the request's text, in place of any earlier ones. The caller gives the id, or the
// driver makes it, and the driver writes its own group and node into the text and keeps it: Finish takes an answer for this text
// only. A driver that holds the PIN refuses: there is nothing to release to it.
func (r release) Begin(ctx context.Context, req *connect.Request[pinreleasev1alpha1.BeginRequest]) (*connect.Response[pinreleasev1alpha1.BeginResponse], error) {
	s := r.s
	id := req.Msg.GetRequestId()
	if id != "" {
		if _, err := pinrelease.UUIDv7Time(id); err != nil {
			return nil, s.refuse(ctx, methodBegin, connect.CodeInvalidArgument, reasonRequest, "request_id")
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pin.held() {
		// A carrier asks an unlocked driver again and again, because nothing tells it when the driver is locked again (a restart, a
		// card that went away), and this refusal is the answer that means all is well. It is a debug line, not a warning: the answer
		// to the caller is the same, and it is no audit fact.
		return nil, s.refuseAt(ctx, slog.LevelDebug, methodBegin, connect.CodeFailedPrecondition, reasonUnlocked, "")
	}
	// A released PIN was refused: no answer would be tried, so no request is made for a peer to seal one to.
	if s.refused.set {
		return nil, s.refuse(ctx, methodBegin, connect.CodeFailedPrecondition, reasonPINRefused, "")
	}
	if id == "" {
		var err error
		if id, err = pinrelease.NewID(time.Now()); err != nil {
			return nil, s.internalRefusal(ctx, methodBegin)
		}
	}
	k, err := ecdh.P384().GenerateKey(rand.Reader)
	if err != nil {
		return nil, s.internalRefusal(ctx, methodBegin)
	}
	text, err := s.domains.RequestText(pinrelease.Request{Boundary: s.boundary, Node: s.node, ID: id, Ephemeral: k.PublicKey().Bytes()})
	if err != nil {
		return nil, s.refuse(ctx, methodBegin, connect.CodeFailedPrecondition, reasonRequest, "")
	}
	sig, cerr := s.signPinText(ctx, methodBegin, text)
	if cerr != nil {
		return nil, cerr
	}
	s.oneTime = &oneTime{key: k, id: id, text: text}
	return connect.NewResponse(&pinreleasev1alpha1.BeginResponse{EphemeralPublic: k.PublicKey().Bytes(), RequestText: text, RequestSignatureDer: sig}), nil
}

// signPinText signs a text the driver wrote with the pin-release key, slot 87, which needs no PIN. The caller holds mu.
func (s *Service) signPinText(ctx context.Context, method string, text []byte) ([]byte, *connect.Error) {
	k, ok := s.keys[pinrelease.PurposePinRelease]
	if !ok {
		return nil, s.refuse(ctx, method, connect.CodeNotFound, reasonAbsent, "")
	}
	digest := pinrelease.Digest(text)
	sig, err := s.card.Sign(k.slot, k.pub, k.spec.PIN, s.pinSource, digest)
	if err != nil {
		return nil, s.failed(ctx, method, err)
	}
	if !ecdsa.VerifyASN1(k.pub, digest, sig) {
		s.log().Error("the card's pin-release signature does not verify with its public key")
		return nil, s.internalRefusal(ctx, method)
	}
	return sig, nil
}

// Seal seals the PIN this driver holds to the one-time key of a request, after it verified the request itself (a request of this
// group from another node, signed with the pin-release key that the host names for that node) and the host allowed it. The text it
// verifies is the one it seals to, byte for byte, and the one-time key is the one inside it. It writes the answer itself, as this
// node of this group, and signs it with the pin-release key. A group has one PIN, so the PIN that this card took is the PIN of the
// requesting card.
func (r release) Seal(ctx context.Context, req *connect.Request[pinreleasev1alpha1.SealRequest]) (*connect.Response[pinreleasev1alpha1.SealResponse], error) {
	s := r.s
	text := req.Msg.GetRequestText()
	in, err := s.domains.ParseRequest(text)
	if err != nil {
		return nil, s.refuse(ctx, methodSeal, connect.CodeInvalidArgument, reasonRequest, "request_text")
	}
	s.mu.Lock()
	held := s.pin.held()
	s.mu.Unlock()
	if !held {
		return nil, s.refuse(ctx, methodSeal, connect.CodeFailedPrecondition, reasonLocked, "")
	}
	if cerr := s.verifyPeer(ctx, methodSeal, in.Boundary, in.Node, text, req.Msg.GetRequestSignatureDer(), "request_signature_der"); cerr != nil {
		return nil, cerr
	}
	if cerr := s.allowRelease(ctx, in); cerr != nil {
		return nil, cerr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pin, ok := s.pin.get()
	if !ok {
		return nil, s.refuse(ctx, methodSeal, connect.CodeFailedPrecondition, reasonLocked, "")
	}
	defer clear(pin)
	pub, sealed, err := s.domains.Seal(pin, text)
	if err != nil {
		return nil, s.internalRefusal(ctx, methodSeal)
	}
	at, err := s.domains.AnswerText(pinrelease.Answer{
		Boundary: s.boundary, Releaser: s.node, Requester: in.Node, ID: in.ID, RequestSHA384: pinrelease.Digest(text),
		Ephemeral: pub, Sealed: sealed,
	})
	if err != nil {
		return nil, s.internalRefusal(ctx, methodSeal)
	}
	sig, cerr := s.signPinText(ctx, methodSeal, at)
	if cerr != nil {
		return nil, cerr
	}
	s.log().Info("sealed the PIN to a verified request of a peer", "node", in.Node, "request", in.ID)
	return connect.NewResponse(&pinreleasev1alpha1.SealResponse{AnswerText: at, AnswerSignatureDer: sig}), nil
}

// allowRelease asks the host about a request whose signature is verified. Anything but a plain yes refuses.
func (s *Service) allowRelease(ctx context.Context, in pinrelease.Request) *connect.Error {
	at, err := pinrelease.UUIDv7Time(in.ID)
	if err != nil {
		return s.refuse(ctx, methodSeal, connect.CodeInvalidArgument, reasonRequest, "request_text")
	}
	if s.allow == nil {
		return s.refuse(ctx, methodSeal, connect.CodeFailedPrecondition, reasonNotAllowed, "")
	}
	if err := s.allow(ctx, ReleaseRequest{Node: in.Node, ID: in.ID, Time: at, Group: in.Boundary}); err != nil {
		s.log().Warn("a PIN release refused: not allowed by the host", "call", methodSeal, "node", in.Node, "request", in.ID, "why", err.Error())
		return s.refuse(ctx, methodSeal, connect.CodeFailedPrecondition, reasonNotAllowed, "")
	}
	return nil
}

// Finish takes a signed answer to the request this driver began, verifies it, opens it with the one-time key and gives the PIN to
// the card once. It verifies before it opens: an answer of this group from another node to this node's request in flight (its id
// and the SHA-384 of the text the driver wrote), and the answer's signature with the pin-release key that the host names for the
// releasing node. An answer that fails is no PIN attempt and leaves the one-time key in place; one that verifies uses the key once,
// whatever follows.
func (r release) Finish(ctx context.Context, req *connect.Request[pinreleasev1alpha1.FinishRequest]) (*connect.Response[pinreleasev1alpha1.FinishResponse], error) {
	s := r.s
	at := req.Msg.GetAnswerText()
	a, err := s.domains.ParseAnswer(at)
	if err != nil {
		return nil, s.refuse(ctx, methodFinish, connect.CodeInvalidArgument, reasonAnswer, "answer_text")
	}
	s.mu.Lock()
	if s.pin.held() {
		s.mu.Unlock()
		return nil, s.refuse(ctx, methodFinish, connect.CodeFailedPrecondition, reasonUnlocked, "")
	}
	if s.refused.set {
		s.mu.Unlock()
		return nil, s.refuse(ctx, methodFinish, connect.CodeFailedPrecondition, reasonPINRefused, "")
	}
	ot := s.oneTime
	s.mu.Unlock()
	if ot == nil {
		return nil, s.refuse(ctx, methodFinish, connect.CodeFailedPrecondition, reasonOneTimeKey, "")
	}
	if a.Requester != s.node || a.ID != ot.id || !bytes.Equal(a.RequestSHA384, pinrelease.Digest(ot.text)) {
		return nil, s.refuse(ctx, methodFinish, connect.CodeFailedPrecondition, reasonAnswer, "answer_text")
	}
	if cerr := s.verifyPeer(ctx, methodFinish, a.Boundary, a.Releaser, at, req.Msg.GetAnswerSignatureDer(), "answer_signature_der"); cerr != nil {
		return nil, cerr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pin.held() {
		return nil, s.refuse(ctx, methodFinish, connect.CodeFailedPrecondition, reasonUnlocked, "")
	}
	if s.refused.set {
		return nil, s.refuse(ctx, methodFinish, connect.CodeFailedPrecondition, reasonPINRefused, "")
	}
	if s.oneTime != ot {
		// A new request replaced this one while the answer was verified: the answer is for a key that is gone.
		return nil, s.refuse(ctx, methodFinish, connect.CodeFailedPrecondition, reasonOneTimeKey, "")
	}
	s.oneTime = nil // used once, whatever follows
	pin, err := s.domains.Open(ot.key, ot.text, a.Ephemeral, a.Sealed)
	if err != nil {
		if errors.Is(err, pinrelease.ErrFormat) {
			return nil, s.refuse(ctx, methodFinish, connect.CodeInvalidArgument, reasonSealed, "answer_text")
		}
		return nil, s.refuse(ctx, methodFinish, connect.CodeFailedPrecondition, reasonSealed, "answer_text")
	}
	defer clear(pin)
	if cerr := s.unlockHeld(ctx, methodFinish, pin); cerr != nil {
		// The card refused the PIN, or is blocked: no released PIN is tried again, after a restart neither, until a
		// person unlocks the board.
		if reason, _ := refusal.Reason(cerr); (reason == reasonPIN && cerr.Code() == connect.CodePermissionDenied) || reason == reasonBlocked {
			if err := s.refused.mark(); err != nil {
				// Fail closed: the stop holds in this process, and the driver exits rather than go on with a stop that a
				// restart would forget.
				s.log().Error("the PIN release stop cannot be saved: the driver exits", "error", err.Error())
				s.exit(err)
			}
		}
		return nil, cerr
	}
	s.log().Info("unlocked by a peer's PIN release: the driver holds the PIN in locked memory", "releaser", a.Releaser, "request", a.ID)
	return connect.NewResponse(&pinreleasev1alpha1.FinishResponse{}), nil
}

// verifyPeer is the check of the other side of a PIN release, with the driver's own crypto: the group, a node that is not this one
// and whose pin-release key the host (PeerKeys) names, and an ES384 signature over the text by that key. It logs a refusal by its
// word and names, never a value.
func (s *Service) verifyPeer(ctx context.Context, method string, boundary, node string, text, sig []byte, sigField string) *connect.Error {
	if boundary != s.boundary {
		s.log().Warn("a PIN release of another group refused", "call", method)
		return s.refuse(ctx, method, connect.CodeFailedPrecondition, reasonBoundary, "")
	}
	pub, err := s.peerKey(ctx, node)
	if err != nil {
		s.logPeerRefusal(method, err, node)
		if errors.Is(err, ErrUnlisted) {
			return s.refuse(ctx, method, connect.CodeFailedPrecondition, reasonUnlisted, "")
		}
		return s.refuse(ctx, method, connect.CodeFailedPrecondition, reasonPeerKeys, "")
	}
	if !verifySigned(pub, text, sig) {
		s.log().Warn("a PIN release refused: the signature", "call", method, "node", node)
		return s.refuse(ctx, method, connect.CodeFailedPrecondition, reasonSignature, sigField)
	}
	return nil
}

// internalRefusal is an internal failure of a PIN release call, logged without a value.
func (s *Service) internalRefusal(ctx context.Context, method string) *connect.Error {
	return s.refuse(ctx, method, connect.CodeInternal, reasonStore, "")
}
