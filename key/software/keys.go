package software

import (
	"errors"
	"fmt"

	"atoom.id/key/purpose"
	"atoom.id/key/software/internal/keystore"
)

// Key is one key in the hands of the host, for Options.Keys: a host that keeps its keys sealed opens them at its start and gives them here,
// so that no key lies readable on a disk. NewKey makes one.
//
// The host seals Octets and keeps KeyID, and RootVersion for a root, in its settings, apart from the sealed octets. The driver refuses a key that is not the
// one these name, so an older sealed key that somebody put back is noticed. Printed, a Key shows its KeyID alone.
type Key struct {
	// Octets is the secret: a PKCS#8 private key in DER, or a root key set. They are what the file of a state directory holds.
	Octets []byte `json:"-"`
	// KeyID is the key_id that the port returns with this key. Not secret. Required.
	KeyID string
	// RootVersion is the newest version of a root key set. It is 0 for every other key.
	RootVersion uint32
}

// Format prints the KeyID, whatever the verb is.
func (k Key) Format(f fmt.State, _ rune) { _, _ = fmt.Fprintf(f, "key %q", k.KeyID) }

// NewKey makes a new key of an algorithm of the port: ES256, ES384, RS256, ECDH-P384, or ROOT for a root key set with its version 1. It
// writes nothing. Making a key is a step of its own for the host, never a part of a start: a start that finds no key stops.
func NewKey(algorithm string) (Key, error) {
	g, err := keystore.Generate(algorithm)
	return Key{Octets: g.Octets, KeyID: g.KeyID, RootVersion: g.Version}, err
}

// NextRootVersion is a root key set with one version more, as a new Key; root stays as it is. The KeyID is the same. The new version makes the new blobs from
// the next start with the new set, and blobs of the older versions keep opening.
func NextRootVersion(root Key) (Key, error) {
	g, err := keystore.NextRoot(keystore.Given{Octets: root.Octets, KeyID: root.KeyID, Version: root.RootVersion})
	return Key{Octets: g.Octets, KeyID: g.KeyID, RootVersion: g.Version}, err
}

// Identify says what the octets of a key are, without a driver: the key_id of a key of the algorithm (ES256, ES384, RS256, ECDH-P384
// or ROOT), and for a root its newest version. It is what a host that opens its keys checks them with, and the Identify of
// atoom.id/key/sealed. The octets stay as they are. The error names a word and never a byte of the key.
func Identify(algorithm string, octets []byte) (keyID string, rootVersion uint32, err error) {
	return keystore.Identify(algorithm, octets)
}

// oneSource refuses options that name a state directory, or the lab root in it, beside keys of the host, and options that name neither: a host whose keys did
// not open must not get a driver.
func (o Options) oneSource() error {
	if o.Keys == nil && o.StateDir == "" {
		return errors.New("software: neither Keys nor StateDir")
	}
	if o.Keys != nil && (o.StateDir != "" || o.LabRoot) {
		return errors.New("software: either Keys or StateDir (with LabRoot, which is a file in it), not both")
	}
	return nil
}

func given(keys map[string]Key) map[string]keystore.Given {
	out := make(map[string]keystore.Given, len(keys))
	for name, k := range keys {
		out[name] = keystore.Given{Octets: k.Octets, KeyID: k.KeyID, Version: k.RootVersion}
	}
	return out
}

func hasRoot(set *purpose.Set) bool {
	for _, d := range set.List() {
		if d.Algorithm == purpose.ROOT {
			return true
		}
	}
	return false
}
