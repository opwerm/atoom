package keystore

import (
	"crypto"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"atoom.id/key/keyid"
	"atoom.id/key/purpose"
)

// ErrNoTime is a key whose age the store does not know, because the host gave it.
var ErrNoTime = errors.New("keystore: nobody said when the key was made")

// Given is one key that the host opened: the octets of its file, and which key the host expects them to be.
type Given struct {
	Octets  []byte // what the key file or the root key set file of the purpose would hold
	KeyID   string // the key_id of the key
	Version uint32 // the newest version of a root key set; 0 for every other key
}

// FromKeys is a store over keys that the host gives, with no directory: it reads and writes no file and makes no key. Every purpose of the
// declaration needs its key, and each key must be the one that the host expects, so that an older copy put back in the host's store is noticed. A
// key that is refused is a problem of a ProblemsError, as with Open. The keys are copies: the caller clears the octets.
func FromKeys(given map[string]Given, purposes *purpose.Set, log *slog.Logger) (*Store, error) {
	s := &Store{purposes: purposes, log: log, keys: map[string]crypto.Signer{}, roots: map[string]*rootSet{}}
	var problems []string
	refuse := func(name, p string) {
		text := fmt.Sprintf("key of purpose %q: %s", name, p)
		logTo(log).Warn("state refused", "problem", text)
		problems = append(problems, text)
	}
	for _, decl := range purposes.List() {
		g, ok := given[decl.Name]
		if !ok {
			refuse(decl.Name, "not given; a missing key is never made")
			continue
		}
		if decl.Algorithm == ROOT {
			r, p := parseRoot(g.Octets)
			if p == "" {
				p = expected(g, r.keyID, uint32(len(r.versions))) //nolint:gosec // at most MaxRootVersions
			}
			if p != "" {
				refuse(decl.Name, p)
				continue
			}
			s.roots[decl.Name] = r
			continue
		}
		k, p, _ := parseKey(g.Octets, decl.Algorithm)
		if p == "" {
			spki, err := marshalPublic(k)
			if err != nil {
				return nil, fmt.Errorf("keystore: marshal: %w", err)
			}
			p = expected(g, keyid.Software(spki), 0)
		}
		if p != "" {
			refuse(decl.Name, p)
			continue
		}
		s.keys[decl.Name] = k
	}
	for _, name := range slices.Sorted(maps.Keys(given)) {
		if _, ok := purposes.Lookup(name); !ok {
			// The name is the host's own word and no key, but it may be anything: it is not repeated.
			text := "a key was given for a purpose that is not declared"
			logTo(log).Warn("state refused", "problem", text)
			problems = append(problems, text)
		}
	}
	if len(problems) > 0 {
		return nil, &ProblemsError{Problems: problems}
	}
	return s, nil
}

// expected says what is wrong with a key that is not the one the host expects, or "".
func expected(g Given, id string, version uint32) string {
	switch {
	case g.KeyID == "":
		return "the host does not say which key it expects (its key_id)"
	case g.KeyID != id:
		return "another key than the host expects: its key_id differs"
	case g.Version != version:
		return fmt.Sprintf("the newest version is %d, and the host expects %d", version, g.Version)
	}
	return ""
}

// Identify is the key_id of the octets of a key of the algorithm, and the newest version of a root key set.
func Identify(algorithm string, octets []byte) (string, uint32, error) {
	switch algorithm {
	case ROOT:
		r, p := parseRoot(octets)
		if p != "" {
			return "", 0, &ProblemsError{Problems: []string{"root key set: " + p}}
		}
		for _, k := range r.versions {
			clear(k)
		}
		return r.keyID, uint32(len(r.versions)), nil //nolint:gosec // at most MaxRootVersions
	case ES384, ES256, RS256, ECDHP384:
	default:
		return "", 0, ErrAlgorithm
	}
	k, p, _ := parseKey(octets, algorithm)
	if p != "" {
		return "", 0, &ProblemsError{Problems: []string{"key: " + p}}
	}
	spki, err := marshalPublic(k)
	if err != nil {
		return "", 0, fmt.Errorf("keystore: marshal: %w", err)
	}
	return keyid.Software(spki), 0, nil
}

// Generate makes a new key of an algorithm for a host that keeps it itself, with a root key set at its version 1.
func Generate(algorithm string) (Given, error) {
	switch algorithm {
	case ROOT:
		return newRootVersion(nil)
	case ES384, ES256, RS256, ECDHP384:
	default:
		return Given{}, ErrAlgorithm
	}
	k, err := generate(algorithm)
	if err != nil {
		return Given{}, fmt.Errorf("keystore: generate: %w", err)
	}
	spki, err := marshalPublic(k)
	if err != nil {
		return Given{}, fmt.Errorf("keystore: marshal: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return Given{}, fmt.Errorf("keystore: marshal: %w", err)
	}
	return Given{Octets: der, KeyID: keyid.Software(spki)}, nil
}

// NextRoot is the root key set with one version more. The set given is the one that the host expects, as in FromKeys, and stays as it is.
func NextRoot(g Given) (Given, error) {
	r, p := parseRoot(g.Octets)
	if p != "" {
		return Given{}, &ProblemsError{Problems: []string{"root key set: " + p}}
	}
	defer func() {
		for _, k := range r.versions {
			clear(k)
		}
	}()
	if p := expected(g, r.keyID, uint32(len(r.versions))); p != "" { //nolint:gosec // at most MaxRootVersions
		return Given{}, &ProblemsError{Problems: []string{"root key set: " + p}}
	}
	return newRootVersion(r.versions)
}
