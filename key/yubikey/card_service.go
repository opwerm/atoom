package yubikey

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"connectrpc.com/connect"

	"atoom.id/common/codec"
	cardv1alpha1 "atoom.id/key/gen/atoom/key/card/v1alpha1"
	"atoom.id/key/gen/atoom/key/card/v1alpha1/cardv1alpha1connect"
)

// CardOptions turns on the card service (record 0066, docs/card-service.md) and says who may use it.
type CardOptions struct {
	// Allow is the host's rule: it is asked first in every call, through the handler or through CardSetup, before the fields of the call
	// are looked at and before the card, and an error refuses the call. A request that the handler does not read (not binary Protobuf,
	// compressed, too large) is refused before it. Required: there is no default. The driver logs that a call was refused and never the
	// text of the error.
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
	// Replace and Remove are those of a WriteCertificate, as they were sent; false for every other verb. With both false the call
	// writes only into a slot with no certificate object. Replace says that the caller allows an overwrite, also of a slot that turns
	// out to be empty.
	Replace, Remove bool
}

// ErrCardRule is a start with the card service on and no rule.
var ErrCardRule = errors.New("yubikey: the card service needs the host's rule (CardOptions.Allow): there is no default")

// ErrCardOff is a CardHandler or a CardSetup of a driver whose host did not turn the card service on.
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
// A Go program in the driver's own process uses CardSetup, and keeps those out of buffers that nobody wipes.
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

// cardService is the RPC handler of the card service over a Service: it decodes a request, calls cardCalls, which holds every rule, and
// encodes the answer. It decides nothing itself.
type cardService struct {
	cardv1alpha1connect.UnimplementedCardServiceHandler
	s *Service
}

func (c cardService) calls() cardCalls { return cardCalls{s: c.s, ofRequest: true} }

// reply is the answer of a call to a remote caller: the message, or the Connect error of the refusal with its details.
func reply[T any](res *T, cerr *CardError) (*connect.Response[T], error) {
	if cerr != nil {
		return nil, cerr.wire
	}
	return connect.NewResponse(res), nil
}

// Describe reads the state of the card.
func (c cardService) Describe(ctx context.Context, _ *connect.Request[cardv1alpha1.DescribeRequest]) (*connect.Response[cardv1alpha1.DescribeResponse], error) {
	return reply(c.calls().describe(ctx))
}

// ChangePin replaces the PIN. The driver then holds no PIN: the next Unlock gives the new one.
func (c cardService) ChangePin(ctx context.Context, req *connect.Request[cardv1alpha1.ChangePinRequest]) (*connect.Response[cardv1alpha1.ChangePinResponse], error) {
	m := req.Msg
	return reply(&cardv1alpha1.ChangePinResponse{}, c.calls().changePin(ctx, m.GetCurrentPin(), m.GetNewPin(), m.GetAllowLastTry()))
}

// ChangePuk replaces the PUK.
func (c cardService) ChangePuk(ctx context.Context, req *connect.Request[cardv1alpha1.ChangePukRequest]) (*connect.Response[cardv1alpha1.ChangePukResponse], error) {
	m := req.Msg
	return reply(&cardv1alpha1.ChangePukResponse{}, c.calls().changePuk(ctx, m.GetCurrentPuk(), m.GetNewPuk(), m.GetAllowLastTry()))
}

// CheckPuk proves a PUK and leaves its value as it is.
func (c cardService) CheckPuk(ctx context.Context, req *connect.Request[cardv1alpha1.CheckPukRequest]) (*connect.Response[cardv1alpha1.CheckPukResponse], error) {
	m := req.Msg
	return reply(&cardv1alpha1.CheckPukResponse{}, c.calls().checkPuk(ctx, m.GetPuk(), m.GetAllowLastTry()))
}

// UnblockPin sets a new PIN on a card whose PIN is blocked, with the PUK.
func (c cardService) UnblockPin(ctx context.Context, req *connect.Request[cardv1alpha1.UnblockPinRequest]) (*connect.Response[cardv1alpha1.UnblockPinResponse], error) {
	m := req.Msg
	return reply(&cardv1alpha1.UnblockPinResponse{}, c.calls().unblockPin(ctx, m.GetPuk(), m.GetNewPin(), m.GetAllowLastTry()))
}

// SetManagementKey replaces the management key by the host's AES-192 key, with a touch for each use. The driver keeps neither key.
func (c cardService) SetManagementKey(ctx context.Context, req *connect.Request[cardv1alpha1.SetManagementKeyRequest]) (*connect.Response[cardv1alpha1.SetManagementKeyResponse], error) {
	m := req.Msg
	return reply(&cardv1alpha1.SetManagementKeyResponse{}, c.calls().setManagementKey(ctx, m.GetCurrentKey(), m.GetNewKey()))
}

// CheckManagementKey says whether a key is the management key of the card.
func (c cardService) CheckManagementKey(ctx context.Context, req *connect.Request[cardv1alpha1.CheckManagementKeyRequest]) (*connect.Response[cardv1alpha1.CheckManagementKeyResponse], error) {
	return reply(c.calls().checkManagementKey(ctx, req.Msg.GetKey()))
}

// MakeKey makes the key of a declared purpose in its empty slot.
func (c cardService) MakeKey(ctx context.Context, req *connect.Request[cardv1alpha1.MakeKeyRequest]) (*connect.Response[cardv1alpha1.MakeKeyResponse], error) {
	return reply(c.calls().makeKeyOf(ctx, req.Msg.GetPurpose(), req.Msg.GetManagementKey()))
}

// DeleteKey deletes the key of a slot when it is the key the caller expects there.
func (c cardService) DeleteKey(ctx context.Context, req *connect.Request[cardv1alpha1.DeleteKeyRequest]) (*connect.Response[cardv1alpha1.DeleteKeyResponse], error) {
	m := req.Msg
	return reply(&cardv1alpha1.DeleteKeyResponse{}, c.calls().deleteKey(ctx, m.GetSlot(), m.GetExpectedSpkiDer(), m.GetManagementKey()))
}

// WriteCertificate writes, or removes, the certificate object of a key slot.
func (c cardService) WriteCertificate(ctx context.Context, req *connect.Request[cardv1alpha1.WriteCertificateRequest]) (*connect.Response[cardv1alpha1.WriteCertificateResponse], error) {
	m := req.Msg
	return reply(&cardv1alpha1.WriteCertificateResponse{},
		c.calls().writeCertificate(ctx, m.GetSlot(), m.GetCertificate(), m.GetReplace(), m.GetRemove(), m.GetManagementKey()))
}

// ReadCertificate returns the octets that WriteCertificate was given.
func (c cardService) ReadCertificate(ctx context.Context, req *connect.Request[cardv1alpha1.ReadCertificateRequest]) (*connect.Response[cardv1alpha1.ReadCertificateResponse], error) {
	b, cerr := c.calls().readCertificate(ctx, req.Msg.GetSlot())
	return reply(&cardv1alpha1.ReadCertificateResponse{Certificate: b}, cerr)
}

// ReadUnacceptedAttestation reads the attestation of a key that the driver does not serve.
func (c cardService) ReadUnacceptedAttestation(ctx context.Context, req *connect.Request[cardv1alpha1.ReadUnacceptedAttestationRequest]) (*connect.Response[cardv1alpha1.ReadUnacceptedAttestationResponse], error) {
	return reply(c.calls().readUnaccepted(ctx, req.Msg.GetSlot()))
}
