// Package keystore holds the keys of the software key driver in files: one PKCS#8 DER file for each
// purpose, in a state directory that only the driver's user can reach (ADR 0011, "Software keys by default").
//
// A software key can be read by anyone who can read its volume. That is the accepted risk of the local
// installation: the volume is the boundary, so the package adds no passphrase, no import and no export.
//
// The purposes are the host's: a purpose.Set that the host declared says each purpose's algorithm, and a key is P-256 for ES256, RSA-2048
// with the public exponent 65537 for RS256 and P-384 for ES384 and ECDH-P384. A ROOT purpose, which the driver serves only when its host
// turns on the lab root, has a root key set file instead of a key file (root.go).
package keystore

import (
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"atoom.id/key/purpose"
)

// The algorithms of the key-store port (keystore.proto).
const (
	ES384       = purpose.ES384    // ECDSA over P-384 with SHA-384 (RFC 7518, section 3.4)
	ES256       = purpose.ES256    // ECDSA over P-256 with SHA-256 (RFC 7518, section 3.4)
	RS256       = purpose.RS256    // RSASSA-PKCS1-v1_5 with SHA-256 over an RSA-2048 key (RFC 7518, section 3.3)
	ECDHP384    = purpose.ECDHP384 // ECDH over P-384 (NIST SP 800-56A)
	fileExt     = ".p8"            // a PKCS#8 DER private key (RFC 5208)
	tempMark    = ".tmp-"          // the prefix of a key file that is being written
	dirMode     = 0o700            // the state directory
	fileMode    = 0o600            // a key file
	modeMask    = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
	maxKeyFile  = 4096
	rsaBits     = 2048
	rsaExponent = 65537
)

// What two processes that start together on one state directory need.
const (
	// leftoverAge is how old a temporary file is before Open takes it for the leftover of a write that did not finish. A writer keeps its
	// file for the time of one write, one sync and one link, which is milliseconds; a disk that holds a sync for a minute is failing. A
	// short age matters, because the file holds a private key; and if it is ever too short, the writer finds its file gone and writes it
	// again.
	leftoverAge = time.Minute
	// writeAttempts is how often a key is written again when its temporary file is gone before the link.
	writeAttempts = 3
	// dirWait and dirPoll: how long Open waits for the maker of a new state directory to give it its mode.
	dirWait = 2 * time.Second
	dirPoll = 10 * time.Millisecond
)

// The calls on the file system that the tests replace.
var (
	linkFile   = os.Link
	renameFile = os.Rename
	syncState  = syncDir
)

// curveOf is the curve of the key of an algorithm.
func curveOf(algorithm string) elliptic.Curve {
	if algorithm == ES256 {
		return elliptic.P256()
	}
	return elliptic.P384()
}

// ProblemsError is a state directory or a key file that the driver refuses. Each problem names what it is about, the state directory
// or the key file of a purpose, and what is wrong with it: never a path and never a byte of a key. A host may show the problems to
// people or send them on as they are; the paths are in the log, one line for each problem (#68).
type ProblemsError struct{ Problems []string }

func (e *ProblemsError) Error() string { return "state refused: " + strings.Join(e.Problems, "; ") }

// Sentinel errors of the key operations.
var (
	ErrAbsent    = errors.New("keystore: no key for the purpose")
	ErrAlgorithm = errors.New("keystore: the key has another algorithm")
	ErrPeer      = errors.New("keystore: the peer public key is not a P-384 point")
	ErrDigest    = errors.New("keystore: the digest has the wrong length for the algorithm")
	// ErrLostRace is an Ensure that lost the race to place the key file of its purpose: another writer (a second process on the same
	// state directory) placed it after Open, and the store cannot take that file. A file with a key of another kind is ErrAlgorithm
	// as well; any other file that Open would refuse is ErrLostRace alone. A lost race to a file that Open accepts is no error.
	ErrLostRace = errors.New("keystore: another writer placed the key file of the purpose first")
)

// problem is one thing that the driver refuses: the path, for the log, and the text without the path, for the error.
type problem struct{ path, text string }

// logTo is the logger of the store: the host's, or slog.Default() read now when the host gave none.
func logTo(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.Default()
}

// withoutPath is err without the path that an *fs.PathError adds to it, or the two that an *os.LinkError (a link, a rename) does;
// errors.Is still sees the cause.
func withoutPath(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return le.Err
	}
	return err
}

// keyFile is the subject of a problem of the key file of a purpose.
func keyFile(name string) string { return fmt.Sprintf("key file of purpose %q", name) }

// Store is the set of keys of one state directory, or of keys that the host gave (FromKeys). It is safe for concurrent use by one process.
type Store struct {
	dir      string // empty when the keys came from the host
	purposes *purpose.Set
	log      *slog.Logger // nil means slog.Default(), read at each line
	mu       sync.Mutex
	keys     map[string]crypto.Signer // an *ecdsa.PrivateKey or, for an RS256 purpose, an *rsa.PrivateKey
	roots    map[string]*rootSet      // the root key set of each ROOT purpose that has one (root.go); read at Open, never written after
}

// Check verifies the state directory and the key files in it against the host's purposes, and returns the keys it read. It writes
// nothing. A directory or file that is not owned by this process's user, or that is not mode 0700 (directory) or 0600 (file), is a
// problem, and so is a key file of a purpose the host did not declare, or whose key is not of the algorithm the host declared. A
// problem names the state directory or the purpose of a key file and never a path; each one is also a line of the log (log, or
// slog.Default() when it is nil) with the path.
func Check(dir string, purposes *purpose.Set, log *slog.Logger) (map[string]crypto.Signer, []string) {
	keys, found := check(dir, purposes)
	if len(found) == 0 {
		return keys, nil
	}
	texts := make([]string, 0, len(found))
	for _, p := range found {
		logTo(log).Warn("state refused", "path", p.path, "problem", p.text)
		texts = append(texts, p.text)
	}
	return nil, texts
}

func check(dir string, purposes *purpose.Set) (map[string]crypto.Signer, []problem) {
	keys, _, problems := checkAll(dir, purposes)
	return keys, problems
}

// checkAll is check, with the root key sets of the ROOT purposes (root.go) as well.
func checkAll(dir string, purposes *purpose.Set) (map[string]crypto.Signer, map[string]*rootSet, []problem) {
	if p := checkDir(dir); p != "" {
		return nil, nil, []problem{{dir, "state directory: " + p}}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, []problem{{dir, "state directory: cannot be listed"}}
	}
	var problems []problem
	keys := make(map[string]crypto.Signer)
	roots := make(map[string]*rootSet)
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if strings.HasPrefix(e.Name(), tempMark) {
			continue // a write that did not finish; Open removes it
		}
		if name, isRoot := strings.CutSuffix(e.Name(), rootExt); isRoot {
			r, p := checkRootFile(path, name, purposes)
			if p != "" {
				problems = append(problems, problem{path, p})
				continue
			}
			roots[name] = r
			continue
		}
		name, isKey := strings.CutSuffix(e.Name(), fileExt)
		if !isKey {
			problems = append(problems, problem{path, "a file in the state directory: not a key file"})
			continue
		}
		decl, ok := purposes.Lookup(name)
		if !ok {
			problems = append(problems, problem{path, "a key file in the state directory: not the file of a declared purpose"})
			continue
		}
		if decl.Algorithm == ROOT {
			problems = append(problems, problem{path, keyFile(name) + ": the purpose is a ROOT purpose, whose key is a root key set file, never a key file"})
			continue
		}
		k, p, _ := readKey(path, decl.Algorithm)
		if p != "" {
			problems = append(problems, problem{path, keyFile(name) + ": " + p})
			continue
		}
		keys[name] = k
	}
	if len(problems) > 0 {
		return nil, nil, problems
	}
	return keys, roots, nil
}

// Open creates the state directory when it is absent (its parent must exist), loads the keys and removes the leftovers of an
// unfinished write: the temporary files older than leftoverAge. A younger one may be the file that another process is writing now. It
// refuses a directory or a file that Check refuses. Processes may open one directory at the same time, also an empty or absent one. The
// store writes its lines to log, or to slog.Default() read at each line when log is nil. No error it returns names a path: the paths are
// in the log.
//
// A directory that holds a key is synced: another process may have linked that key and not yet synced it, and this one is about to give
// it out. Where the directory cannot be synced, as on a file system that is read-only, the store opens all the same and says so in the
// log.
func Open(dir string, purposes *purpose.Set, log *slog.Logger) (*Store, error) {
	if err := makeDir(dir, log); err != nil {
		return nil, err
	}
	keys, roots, found := checkAll(dir, purposes)
	if len(found) > 0 {
		texts := make([]string, 0, len(found))
		for _, p := range found {
			logTo(log).Warn("state refused", "path", p.path, "problem", p.text)
			texts = append(texts, p.text)
		}
		return nil, &ProblemsError{Problems: texts}
	}
	removeLeftovers(dir)
	if len(keys)+len(roots) > 0 {
		if err := syncState(dir); err != nil {
			logTo(log).Warn("state directory cannot be synced: a key that another process made a moment ago may not survive a power cut",
				"path", dir, "error", err.Error())
		}
	}
	return &Store{dir: dir, purposes: purposes, log: log, keys: keys, roots: roots}, nil
}

// removeLeftovers removes the temporary files of the state directory that are older than leftoverAge by their modification time and the
// clock of this process. A file dated in the future, which a clock that was set back makes, is kept until the clock has passed its time
// by leftoverAge: its age is not known.
func removeLeftovers(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), tempMark) {
			continue
		}
		if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > leftoverAge {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// makeDir creates the state directory, mode 0700, when it is absent (its parent must exist). A directory that another process made
// meanwhile is no error: the caller checks it as any other. The error names no path; the log has it.
func makeDir(dir string, log *slog.Logger) error {
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		switch err := os.Mkdir(dir, dirMode); {
		case err == nil:
			if err := os.Chmod(dir, dirMode); err != nil { // the umask may have narrowed it
				logTo(log).Error("state directory cannot be given its mode", "path", dir, "error", err.Error())
				return fmt.Errorf("keystore: the state directory cannot be given its mode: %w", withoutPath(err))
			}
			return nil
		case !errors.Is(err, fs.ErrExist):
			logTo(log).Error("state directory cannot be created", "path", dir, "error", err.Error())
			return fmt.Errorf("keystore: the state directory cannot be created: %w", withoutPath(err))
		}
	}
	for end := time.Now().Add(dirWait); beingMade(dir) && time.Now().Before(end); {
		time.Sleep(dirPoll)
	}
	return nil
}

// beingMade says whether dir looks like a state directory between the Mkdir and the Chmod of another process: a directory of this user,
// with less than the mode 0700 (a umask that takes bits of the owner; a set-group-ID bit comes from the parent), and empty or not to be
// listed. Nothing is changed here: a directory that stays so is refused.
func beingMade(dir string) bool {
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() || !ownedByMe(fi) {
		return false
	}
	if mode := fi.Mode() & modeMask; mode == dirMode || mode&^(dirMode|fs.ModeSetgid) != 0 {
		return false
	}
	entries, err := os.ReadDir(dir)
	return err != nil || len(entries) == 0
}

// Present returns the purposes that have a key, sorted.
func (s *Store) Present() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.keys)+len(s.roots))
	for p := range s.keys {
		out = append(out, p)
	}
	for p := range s.roots {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

// Ensure returns the public key of the purpose, SPKI in DER, and makes the key when it is absent. The algorithm
// must be the one of the purpose; an existing key is never replaced.
//
// A key file that another writer placed after Open (a second process on the same state directory) makes the link of the new key fail.
// That is a lost race and not a fault: the key exists now, so Ensure reads that file with the checks of Open and returns its key with
// created false, as for a key it already held. A file there that Open would refuse is ErrLostRace: with ErrAlgorithm as well when its
// key is of another kind than the purpose's (the key is never replaced). The error names the purpose; the path is in the log.
func (s *Store) Ensure(name, algorithm string) (spki []byte, created bool, err error) {
	decl, ok := s.purposes.Lookup(name)
	if !ok || algorithm != decl.Algorithm || algorithm == ROOT {
		// A root is never made here: its key set is made by AddRootVersion, by the person who runs the lab.
		return nil, false, ErrAlgorithm
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if k, ok := s.keys[name]; ok {
		spki, err = marshalPublic(k)
		return spki, false, err
	}
	if s.dir == "" {
		return nil, false, ErrAbsent // the keys came from the host (FromKeys), and only the host makes one
	}
	k, err := generate(decl.Algorithm)
	if err != nil {
		return nil, false, fmt.Errorf("keystore: generate: %w", err)
	}
	if err := s.write(name, k); err != nil {
		path := filepath.Join(s.dir, name+fileExt)
		if !errors.Is(err, fs.ErrExist) {
			logTo(s.log).Error("key file cannot be written", "purpose", name, "path", path, "error", err.Error())
			return nil, false, err
		}
		// Another writer made the key first: take its key, never replace it. It may not have synced the directory yet, and this process
		// is about to give the key out.
		if err := syncState(s.dir); err != nil {
			logTo(s.log).Error("state directory cannot be synced", "path", s.dir, "error", err.Error())
			return nil, false, err
		}
		theirs, p, wrongKind := readKey(path, decl.Algorithm)
		if p != "" {
			logTo(s.log).Warn("key file of another writer refused", "purpose", name, "path", path, "problem", p)
		}
		switch {
		case wrongKind:
			return nil, false, fmt.Errorf("%w: %w: %s: %s", ErrLostRace, ErrAlgorithm, keyFile(name), p)
		case p != "":
			return nil, false, fmt.Errorf("%w: %s: %s", ErrLostRace, keyFile(name), p)
		}
		s.keys[name] = theirs
		spki, err = marshalPublic(theirs)
		return spki, false, err
	}
	s.keys[name] = k
	spki, err = marshalPublic(k)
	return spki, true, err
}

// CreatedAt is when the key of the purpose was made: the time of its file, which is written once and never replaced. Nobody knows it of
// a key that the host gave (ErrNoTime).
func (s *Store) CreatedAt(name string) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.keys[name]; !ok {
		return time.Time{}, ErrAbsent
	}
	if s.dir == "" {
		return time.Time{}, ErrNoTime
	}
	fi, err := os.Stat(filepath.Join(s.dir, name+fileExt))
	if err != nil {
		return time.Time{}, fmt.Errorf("keystore: stat %s: %w", name, withoutPath(err))
	}
	return fi.ModTime(), nil
}

// write puts the key in a temporary file made with O_EXCL, syncs it, links it to its name (which fails when the
// name is taken, so a key is never replaced), and syncs the directory. A temporary file that is gone before the link, because another
// process took it for a leftover, is written again.
func (s *Store) write(name string, k crypto.Signer) error {
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return fmt.Errorf("keystore: marshal: %w", err)
	}
	defer clear(der)
	written, err := writeAndPlace(s.dir, der, filepath.Join(s.dir, name+fileExt), linkFile)
	switch {
	case err == nil:
		return syncState(s.dir)
	case !written:
		return err
	}
	return fmt.Errorf("keystore: place the key file of purpose %q: %w", name, withoutPath(err))
}

// writeAndPlace writes data to a temporary file of the state directory, gives it its name with place (a link or a rename) and removes
// the temporary name. A temporary file that is gone before that, because another process took it for a leftover, is written again. It
// says whether the data was written; an error is then the error of place, which holds the paths.
func writeAndPlace(dir string, data []byte, final string, place func(oldpath, newpath string) error) (bool, error) {
	for attempt := 1; ; attempt++ {
		tmp, err := writeTemp(dir, data)
		if err != nil {
			return false, err
		}
		err = place(tmp, final)
		_ = os.Remove(tmp)
		if !errors.Is(err, fs.ErrNotExist) || attempt == writeAttempts {
			return true, err
		}
	}
}

// writeTemp writes data to a new temporary file of the state directory, made with O_EXCL and mode 0600, and syncs it. The caller places
// it and removes the name it returns.
func writeTemp(dir string, data []byte) (string, error) {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", err
	}
	tmp := filepath.Join(dir, tempMark+hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode) //nolint:gosec // a path in the state directory
	if err != nil {
		return "", fmt.Errorf("keystore: create a temporary file: %w", withoutPath(err))
	}
	fail := func(err error) (string, error) {
		_ = f.Close()
		_ = os.Remove(tmp)
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		return fail(fmt.Errorf("keystore: write a temporary file: %w", withoutPath(err)))
	}
	if err := f.Chmod(fileMode); err != nil { // the umask cannot widen a mode, but be exact
		return fail(fmt.Errorf("keystore: give a temporary file its mode: %w", withoutPath(err)))
	}
	if err := f.Sync(); err != nil {
		return fail(fmt.Errorf("keystore: sync a temporary file: %w", withoutPath(err)))
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("keystore: close a temporary file: %w", withoutPath(err))
	}
	return tmp, nil
}

// syncDir syncs the state directory, after a name in it was placed.
func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // the state directory
	if err != nil {
		return fmt.Errorf("keystore: open the state directory: %w", withoutPath(err))
	}
	defer func() { _ = d.Close() }()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("keystore: sync the state directory: %w", withoutPath(err))
	}
	return nil
}

// PublicKey returns the public key of the purpose, SPKI in DER, or ErrAbsent.
func (s *Store) PublicKey(name string) ([]byte, error) {
	k, err := s.get(name)
	if err != nil {
		return nil, err
	}
	return marshalPublic(k)
}

// Sign signs a digest with the ES384 key of the purpose (a SHA-384 digest, 48 octets) or its ES256 key (a SHA-256
// digest, 32 octets), and returns the ASN.1 DER signature (RFC 7518, section 3.4 shows the JOSE form; the DER form
// is what the port carries, and key/signature converts it). The RS256 key signs a SHA-256 digest and returns the RSASSA-PKCS1-v1_5 signature (RFC
// 8017, section 8.2.1), 256 octets, which has no DER form. The nonce of an ECDSA signature comes from crypto/rand.
func (s *Store) Sign(name string, digest []byte) ([]byte, error) {
	k, err := s.get(name)
	if err != nil {
		return nil, err
	}
	decl, _ := s.purposes.Lookup(name)
	want := purpose.DigestLen(decl.Algorithm)
	if want == 0 {
		return nil, ErrAlgorithm
	}
	if len(digest) != want {
		return nil, ErrDigest
	}
	// An ECDSA signature is deterministic (RFC 6979, which crypto/ecdsa does when the reader is nil): the nonce is derived from the key
	// and the digest, so no signature depends on the quality of a random source, and the same digest gives the same bytes. That is a
	// property of this driver and not of the port (KMS and the card sign with their own nonces), so nothing may compare the bytes of a
	// signature: a test verifies it. The signature is as ecdsa makes it, with no low-S normalisation. The RSA signature of PKCS#1 v1.5
	// is deterministic by its construction.
	if _, ok := k.(*rsa.PrivateKey); ok {
		sig, err := k.Sign(rand.Reader, digest, crypto.SHA256)
		if err != nil {
			return nil, fmt.Errorf("keystore: sign: %w", err)
		}
		return sig, nil
	}
	hash := crypto.SHA384
	if decl.Algorithm == ES256 {
		hash = crypto.SHA256
	}
	sig, err := k.Sign(nil, digest, hash)
	if err != nil {
		return nil, fmt.Errorf("keystore: sign: %w", err)
	}
	return sig, nil
}

// Ecdh returns the raw shared secret of the ECDH-P384 key of the purpose and a peer public key, an uncompressed
// SEC1 point (SEC 1, section 2.3.3). crypto/ecdh checks that the point is on the curve.
func (s *Store) Ecdh(name string, peer []byte) ([]byte, error) {
	k, err := s.get(name)
	if err != nil {
		return nil, err
	}
	if decl, _ := s.purposes.Lookup(name); decl.Algorithm != ECDHP384 {
		return nil, ErrAlgorithm
	}
	pub, err := ecdh.P384().NewPublicKey(peer)
	if err != nil {
		return nil, ErrPeer
	}
	ek, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, ErrAlgorithm
	}
	priv, err := ek.ECDH()
	if err != nil {
		return nil, fmt.Errorf("keystore: ecdh key: %w", err)
	}
	secret, err := priv.ECDH(pub)
	if err != nil {
		return nil, ErrPeer
	}
	return secret, nil
}

func (s *Store) get(name string) (crypto.Signer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.keys[name]
	if !ok {
		return nil, ErrAbsent
	}
	return k, nil
}

func marshalPublic(k crypto.Signer) ([]byte, error) {
	return x509.MarshalPKIXPublicKey(k.Public())
}

// generate makes the key of an algorithm: a P-256 key for ES256, an RSA-2048 key (the public exponent is 65537, as
// crypto/rsa fixes it) for RS256, a P-384 key for the others.
func generate(algorithm string) (crypto.Signer, error) {
	if algorithm == RS256 {
		return rsa.GenerateKey(rand.Reader, rsaBits)
	}
	return ecdsa.GenerateKey(curveOf(algorithm), rand.Reader)
}

// checkDir returns the problem of the state directory, without its path, or "".
func checkDir(dir string) string {
	fi, err := os.Lstat(dir)
	switch {
	case err != nil:
		return "cannot be read"
	case !fi.IsDir():
		return "not a directory"
	case fi.Mode()&modeMask != dirMode:
		return fmt.Sprintf("mode %04o, want %04o", uint32(fi.Mode()&modeMask), dirMode)
	case !ownedByMe(fi):
		return "not owned by the user of this process"
	}
	return ""
}

// readKey reads and parses one key file, after it checks the file. It returns the problem, without the path, or "", and whether the
// problem is a key of another kind than the purpose's. A key of
// another kind than the purpose's is refused, never replaced: a key that an earlier declaration made as a
// P-384 key for a purpose that is now ES256 must be removed by the person, because a new key changes the verifier key of everything it
// signed. The RS256 key must be RSA-2048 with the exponent 65537, the only RSA key the port knows.
func readKey(path, algorithm string) (crypto.Signer, string, bool) {
	der, p := readChecked(path, maxKeyFile) // a P-384 key is about 185 bytes, an RSA-2048 key about 1220
	if p != "" {
		return nil, p, false
	}
	defer clear(der)
	return parseKey(der, algorithm)
}

// parseKey reads the key of the bytes of a key file, and returns what readKey does. The caller clears the bytes.
func parseKey(der []byte, algorithm string) (crypto.Signer, string, bool) {
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, "not a PKCS#8 private key", false
	}
	if algorithm == RS256 {
		k, ok := parsed.(*rsa.PrivateKey)
		if !ok || k.N.BitLen() != rsaBits || k.E != rsaExponent {
			return nil, "not an RSA-2048 key with the exponent 65537; the purpose needs one, and a key is never re-made in place", true
		}
		return k, "", false
	}
	curve := curveOf(algorithm)
	k, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || k.Curve != curve {
		return nil, fmt.Sprintf("not a %s key; the purpose needs one, and a key is never re-made in place", curve.Params().Name), true
	}
	return k, "", false
}

// readChecked reads a file of the state directory after it checks it: not a symbolic link, a regular file, mode 0600 and owned by the user
// of this process. It reads at most limit bytes (a key file) and returns the problem, without the path, or "". The caller clears the bytes.
func readChecked(path string, limit int64) ([]byte, string) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0) //nolint:gosec // a path in the state directory
	if err != nil {
		return nil, "cannot be opened"
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	switch {
	case err != nil:
		return nil, "cannot be read"
	case !fi.Mode().IsRegular():
		return nil, "not a regular file"
	case fi.Mode()&modeMask != fileMode:
		return nil, fmt.Sprintf("mode %04o, want %04o", uint32(fi.Mode()&modeMask), fileMode)
	case !ownedByMe(fi):
		return nil, "not owned by the user of this process"
	}
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		clear(data)
		return nil, "cannot be read"
	}
	return data, ""
}

func ownedByMe(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
