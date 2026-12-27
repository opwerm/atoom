package releaser

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"errors"

	"atoom.id/key/pinrelease"
)

// The driver does not say which keys its peers have: the host does, through PeerKeys, from the host's own source (a list it signs, a
// file of its own). The driver keeps what is the card's: the checks of the other side's signature, and of the group and the node,
// with the driver's own crypto.
//
// What the driver does not check: revocation, and that the host's list is the newest one. Both are the host's, through PeerKeys.

// PeerKeys is the host's list of the pin-release keys of the other boards, from the host's own source. The driver asks it for the node
// that signed a text of the PIN release, and checks the signature with that key itself.
//
// The reasons of the driver's refusals: an error that wraps ErrUnlisted is "peer" (the list is good and has no pin-release key for the
// node, or the host no longer takes that node); any other error is "peer_keys" (the list is missing or refused). The error text is
// logged, so it names a step and never a value. PeerKey is called by several calls at once. A host that has no list sets none and
// then releases nothing.
type PeerKeys interface {
	PeerKey(ctx context.Context, node string) (*ecdsa.PublicKey, error)
}

// ErrUnlisted is what a PeerKeys returns for a node it does not list with an EC P-384 pin-release key. The driver also refuses the
// node of its own card, an empty node and a key that is not P-384 by the same word, whatever the host answers.
var ErrUnlisted = errors.New("the node is not listed with a pin-release key")

var errNoPeers = errors.New("the host has no list of peer keys")

// peerKey asks the host for the pin-release key of a peer node, and refuses the node of this card and an empty one whatever the host
// answers. The error is ErrUnlisted for a node that is not a listed peer, and another error for a list that is missing or refused.
func (r *Releaser) peerKey(ctx context.Context, node string) (*ecdsa.PublicKey, error) {
	if r.cfg.Peers == nil {
		return nil, errNoPeers
	}
	pub, err := r.cfg.Peers.PeerKey(ctx, node)
	if err != nil {
		return nil, err
	}
	if node == "" || node == r.cfg.Node || pub == nil || pub.Curve != elliptic.P384() {
		return nil, ErrUnlisted
	}
	return pub, nil
}

// verifySigned checks an ES384 signature, ASN.1 DER, over SHA-384 of a text (RFC 7518, section 3.4).
func verifySigned(pub *ecdsa.PublicKey, text, sig []byte) bool {
	return len(sig) > 0 && ecdsa.VerifyASN1(pub, pinrelease.Digest(text), sig)
}

// logPeerRefusal writes the journal line of a refused peer: its word, and never a value.
func (r *Releaser) logPeerRefusal(method string, err error, node string) {
	if errors.Is(err, ErrUnlisted) {
		r.cfg.Log().Warn("a PIN release refused: not a listed peer", "call", method, "node", node)
		return
	}
	r.cfg.Log().Warn("a PIN release refused: the host's list of keys", "call", method, "why", err.Error())
}
