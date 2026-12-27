package yubikeypiv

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

// peerKey asks the host for the pin-release key of a peer node, and refuses the node of this card and an empty one whatever the host
// answers. The error is ErrUnlisted for a node that is not a listed peer, and another error for a list that is missing or refused.
func (s *Service) peerKey(ctx context.Context, node string) (*ecdsa.PublicKey, error) {
	if s.peers == nil {
		return nil, errNoPeers
	}
	pub, err := s.peers.PeerKey(ctx, node)
	if err != nil {
		return nil, err
	}
	if node == "" || node == s.node || pub == nil || pub.Curve != elliptic.P384() {
		return nil, ErrUnlisted
	}
	return pub, nil
}

var errNoPeers = errors.New("the host has no list of peer keys")

// verifySigned checks an ES384 signature, ASN.1 DER, over SHA-384 of a text (RFC 7518, section 3.4).
func verifySigned(pub *ecdsa.PublicKey, text, sig []byte) bool {
	return len(sig) > 0 && ecdsa.VerifyASN1(pub, pinrelease.Digest(text), sig)
}

// logPeerRefusal writes the journal line of a refused peer: its word, and never a value.
func (s *Service) logPeerRefusal(method string, err error, node string) {
	if errors.Is(err, ErrUnlisted) {
		s.log().Warn("a PIN release refused: not a listed peer", "call", method, "node", node)
		return
	}
	s.log().Warn("a PIN release refused: the host's list of keys", "call", method, "why", err.Error())
}
