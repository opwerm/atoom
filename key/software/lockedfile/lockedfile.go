// Package lockedfile keeps one software key in a file that only a passphrase opens (record 0102).
//
// The file is a binary age file (https://age-encryption.org/v1) with one scrypt stanza and nothing else; its content is the PKCS#8 private
// key in DER, the octets of software.Key.Octets. The plain age command opens it, and writes the private key in the open to where its user
// sends it. A file is made once and never changed or replaced: a new key is a new file.
//
// Create and Open return a software.Key for software.Options.Keys, and the host clears its Octets afterwards. The package does not harden
// the process: a host calls atoom.id/common/harden first (record 0049).
//
// What it does not protect against: whoever has a copy of the file can guess at the passphrase for ever, with no lock-out and no delay,
// and only the passphrase and the scrypt cost stand in the way. Nor does it protect against whoever can read the memory of the running
// process. It is a software key, and the rules of record 0049 for anchor purposes stay.
//
// The passphrase: Create and Open set every octet of the slice they were given to zero before they return, on every path, a panic
// included. A host that opens two files with one passphrase gives each call a copy. Go and age keep copies that nobody wipes: age takes a
// string, the conversion and age each copy it, the HMAC inside scrypt keeps it in padded form, and age's keys, its buffer with the private
// key and scrypt's table are not cleared.
//
// Neither call can be cancelled, so neither takes a context: scrypt cannot be stopped once it runs.
package lockedfile

import (
	"bytes"
	"crypto/x509"
	"encoding/asn1"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strconv"
	"unicode/utf8"

	"filippo.io/age"

	"atoom.id/key/purpose"
	"atoom.id/key/software"
	"atoom.id/key/software/internal/keystore"
)

// The refusals. errors.Is finds each. No text holds a path, a passphrase or an octet of a key.
var (
	// ErrPassphrase is a file that the passphrase does not open. age cannot tell a wrong passphrase from a changed salt, cost or stanza.
	ErrPassphrase = errors.New("lockedfile: wrong passphrase, or a changed salt, cost or stanza")
	// ErrDamaged is a file that is not a file of this package, or that was changed.
	ErrDamaged = errors.New("lockedfile: the file is damaged or is not a locked key file")
	// ErrExists is a name that is taken. What is there stays as it is.
	ErrExists = errors.New("lockedfile: the file is there already")
	// ErrCost is a scrypt cost out of bounds: of the file, or of the Options.
	ErrCost = errors.New("lockedfile: the scrypt cost is out of bounds")
	// ErrOtherKey is a file that holds another key than the one expected, or a key of another algorithm.
	ErrOtherKey = errors.New("lockedfile: the file holds another key than the one expected")
	// ErrShort is a passphrase that Create does not take: under 15 characters, or not UTF-8.
	ErrShort = errors.New("lockedfile: the passphrase needs 15 characters or more, in UTF-8")
	// ErrMemory is a process that locks its memory and whose lock limit leaves no room for scrypt. It is checked before scrypt runs. It is
	// no promise: other goroutines and programs may use memory meanwhile.
	ErrMemory = errors.New("lockedfile: the memory lock limit leaves no room for the scrypt step")
)

var errAlgorithm = errors.New("lockedfile: the algorithm must be ES256, ES384, RS256 or ECDH-P384")

const (
	minLogN        = 18 // 256 MiB, which age itself writes
	defaultMaxLogN = 19 // 512 MiB
	maxLogN        = 22 // 4 GiB, the most that plain age accepts
	minCharacters  = 15
	maxFile        = 4 << 10 // an RSA-2048 key, the largest, makes a file under 2 KiB
)

// Options are the scrypt costs. A cost of n takes 2^n * 1024 octets of memory for one call.
type Options struct {
	// LogN is the cost that Create writes, from 18 to 22; 0 means 18.
	LogN int
	// MaxLogN is the highest cost that Open reads, from 18 to 22; 0 means 19. LogN is not above it.
	MaxLogN int
}

func (o Options) costs() (write, read int, err error) {
	write, read = o.LogN, o.MaxLogN
	if write == 0 {
		write = minLogN
	}
	if read == 0 {
		read = defaultMaxLogN
	}
	if write < minLogN || read > maxLogN || write > read {
		return 0, 0, ErrCost
	}
	return write, read, nil
}

// The seams of the tests.
var (
	place       = keystore.PlaceFile
	checkMemory = enoughMemory
)

// Create makes a new key of the algorithm (ES256, ES384, RS256 or ECDH-P384) and writes it, locked with the passphrase, to a new file at
// path. It zeroes passphrase before it returns, on every path. The host keeps the KeyID of the key apart from the file, for Open, and
// clears its Octets.
//
// The file is encrypted in memory; a temporary file beside path holds only ciphertext (mode 0600, synced), is hard-linked to path, and is
// removed; then the directory is synced. A crash may leave a file ".tmp-…" of ciphertext. A file at path is never replaced (ErrExists).
// When the sync of the directory fails, Create fails and the file may be there.
//
// Create does not open the file again before it succeeds: that is a second scrypt run of the same memory and time, and reading back what
// was just written shows the copy in the page cache, not the one on the disk. So a host opens the file once, with Open, before it relies
// on the key: before it publishes the public key or lets anything be signed or locked with it.
func Create(path, algorithm string, passphrase []byte, o Options) (software.Key, error) {
	defer clear(passphrase)
	logN, _, err := o.costs()
	if err != nil {
		return software.Key{}, err
	}
	if !known(algorithm) {
		return software.Key{}, errAlgorithm
	}
	if !utf8.Valid(passphrase) || utf8.RuneCount(passphrase) < minCharacters {
		return software.Key{}, ErrShort
	}
	// Before the work; the hard link is what guarantees it.
	switch _, err := os.Lstat(path); {
	case err == nil:
		return software.Key{}, ErrExists
	case !errors.Is(err, fs.ErrNotExist):
		return software.Key{}, bare(err)
	}
	if err := checkMemory(logN); err != nil {
		return software.Key{}, err
	}
	key, err := software.NewKey(algorithm)
	if err != nil {
		return software.Key{}, fmt.Errorf("lockedfile: %w", err)
	}
	done := false
	defer func() {
		if !done {
			clear(key.Octets)
		}
	}()
	sealed, err := seal(key.Octets, passphrase, logN)
	if err != nil {
		return software.Key{}, err
	}
	if err := place(path, sealed); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return software.Key{}, ErrExists
		}
		return software.Key{}, bare(err)
	}
	done = true
	return key, nil
}

// Open reads the file at path with the passphrase and returns its key, which must be a key of the algorithm with the keyID that the host
// expects (ErrOtherKey): a file swapped for another is refused. The file holds no algorithm: a P-384 key opens as ES384 and as ECDH-P384.
// Open zeroes passphrase before it returns, on every path. The host clears the Octets of the key.
//
// The cost of the file is read and judged before scrypt runs. A file that is not there, and an I/O error, are errors of the file system
// (errors.Is finds fs.ErrNotExist).
func Open(path, algorithm, keyID string, passphrase []byte, o Options) (software.Key, error) {
	defer clear(passphrase)
	_, most, err := o.costs()
	if err != nil {
		return software.Key{}, err
	}
	if !known(algorithm) {
		return software.Key{}, errAlgorithm
	}
	raw, err := readFile(path)
	if err != nil {
		return software.Key{}, err
	}
	logN, err := cost(raw)
	if err != nil {
		return software.Key{}, err
	}
	if logN < minLogN || logN > most {
		return software.Key{}, ErrCost
	}
	if err := checkMemory(logN); err != nil {
		return software.Key{}, err
	}
	// The room of a whole file, so that no growing buffer leaves copies of the key behind.
	content := make([]byte, maxFile)
	defer clear(content)
	n, err := unseal(content, raw, passphrase, most)
	if err != nil {
		return software.Key{}, err
	}
	der := content[:n]
	if !onePKCS8(der) {
		return software.Key{}, ErrDamaged
	}
	got, _, err := software.Identify(algorithm, der)
	if err != nil || got != keyID {
		return software.Key{}, ErrOtherKey
	}
	return software.Key{Octets: bytes.Clone(der), KeyID: got}, nil
}

// known leaves out ROOT: a passphrase is not the sealing that a root key set needs (record 0102).
func known(algorithm string) bool {
	switch algorithm {
	case purpose.ES256, purpose.ES384, purpose.RS256, purpose.ECDHP384:
		return true
	}
	return false
}

func seal(content, passphrase []byte, logN int) ([]byte, error) {
	r, err := age.NewScryptRecipient(string(passphrase))
	if err != nil {
		return nil, fmt.Errorf("lockedfile: %w", err)
	}
	r.SetWorkFactor(logN)
	var out bytes.Buffer
	w, err := age.Encrypt(&out, r)
	if err != nil {
		return nil, fmt.Errorf("lockedfile: encrypt: %w", err)
	}
	if _, err := w.Write(content); err != nil {
		return nil, fmt.Errorf("lockedfile: encrypt: %w", err)
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("lockedfile: encrypt: %w", err)
	}
	return out.Bytes(), nil
}

// unseal decrypts raw into content and returns how many octets it holds. No error of age is passed on: its text may quote the file.
func unseal(content, raw, passphrase []byte, most int) (int, error) {
	id, err := age.NewScryptIdentity(string(passphrase))
	if err != nil {
		return 0, ErrPassphrase // the passphrase is empty
	}
	id.SetMaxWorkFactor(most)
	r, err := age.Decrypt(bytes.NewReader(raw), id)
	if err != nil {
		var none *age.NoIdentityMatchError
		if errors.As(err, &none) {
			return 0, ErrPassphrase
		}
		return 0, ErrDamaged
	}
	// Not io.ReadFull: it cannot tell a short content from a cut file.
	n := 0
	for n < len(content) {
		m, err := r.Read(content[n:])
		n += m
		if errors.Is(err, io.EOF) {
			return n, nil
		}
		if err != nil {
			return 0, ErrDamaged
		}
	}
	return 0, ErrDamaged
}

var digits = regexp.MustCompile(`^[1-9][0-9]?$`)

// cost reads the header of an age file, derives nothing, and returns the cost of its one scrypt stanza.
func cost(raw []byte) (int, error) {
	var h header
	// The probe opens nothing, so this always fails; h says what it saw.
	_, _ = age.Decrypt(bytes.NewReader(raw), &h)
	if !h.ok {
		return 0, ErrDamaged
	}
	return h.logN, nil
}

type header struct {
	ok   bool
	logN int
}

func (h *header) Unwrap(s []*age.Stanza) ([]byte, error) {
	if len(s) == 1 && s[0].Type == "scrypt" && len(s[0].Args) == 2 && digits.MatchString(s[0].Args[1]) {
		if n, err := strconv.Atoi(s[0].Args[1]); err == nil {
			h.ok, h.logN = true, n
		}
	}
	return nil, age.ErrIncorrectIdentity
}

// onePKCS8 says whether der is one PKCS#8 private key and nothing after it, which x509 alone does not check.
func onePKCS8(der []byte) bool {
	var v asn1.RawValue
	if rest, err := asn1.Unmarshal(der, &v); err != nil || len(rest) != 0 {
		return false
	}
	_, err := x509.ParsePKCS8PrivateKey(der)
	return err == nil
}

func readFile(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // the path is the host's own
	if err != nil {
		return nil, bare(err)
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return nil, bare(err)
	}
	if len(raw) > maxFile {
		return nil, ErrDamaged
	}
	return raw, nil
}

// bare takes the path out of an error of the file system; errors.Is still sees the cause.
func bare(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	return fmt.Errorf("lockedfile: %w", err)
}
