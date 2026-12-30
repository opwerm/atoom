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
// The directory of the file must not be writable by others: whoever can write it can remove the file or put another in its place (Open
// refuses another key, and the key is then lost to the host).
//
// The passphrase: a slice belongs to one call. Create and Open copy it and set every octet of the slice to zero at once, work on the copy
// and set the copy to zero on every path, a panic included. A host that makes two calls with one passphrase gives each call its own copy;
// a second use of a slice is refused (ErrForm). Two calls must not share a slice at the same time: that is a data race.
//
// What is not wiped: age takes a string, so the conversion and age each keep a copy of the passphrase; the HMAC inside scrypt keeps it
// in padded form; age's keys, its buffer with the private key and scrypt's table are not cleared; and the private keys that Go parses
// from the octets (in Create and Open, to check them, and in the driver) stay in memory until the collector takes them.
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
	"slices"
	"strconv"
	"syscall"
	"unicode"
	"unicode/utf8"

	"filippo.io/age"

	"atoom.id/key/purpose"
	"atoom.id/key/software"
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
	// ErrForm is a passphrase that cannot be meant: Create refuses a control character (a NUL or a line end among them), Open a slice
	// of zeros only.
	ErrForm = errors.New("lockedfile: the passphrase holds a control character or only zeros: was this slice already used?")
	// ErrNotSynced comes from Create together with the key: the file is written and whole, and the sync of its directory failed, so it
	// may not survive a power cut. The host keeps the KeyID.
	ErrNotSynced = errors.New("lockedfile: the file is written, but its directory could not be synced: it may not survive a power cut")
)

var (
	errAlgorithm = errors.New("lockedfile: the algorithm must be ES256, ES384, RS256 or ECDH-P384")
	errIrregular = errors.New("lockedfile: not a regular file")
)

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
		write = lowestLogN
	}
	if read == 0 {
		read = usualMaxLog
	}
	if write < lowestLogN || read > maxLogN || write > read {
		return 0, 0, ErrCost
	}
	return write, read, nil
}

// The seams of the tests. The two costs are lowered by the tests, where the cost is not what they test; no option reaches them.
var (
	place       = placeFile
	checkMemory = enoughMemory

	lowestLogN  = minLogN        // the lowest cost that is written or read, and the one that Create writes by default
	usualMaxLog = defaultMaxLogN // the highest cost that Open reads by default
)

// take is the call's own copy of the passphrase; the caller's slice is zero afterwards.
func take(passphrase []byte) []byte {
	own := slices.Clone(passphrase)
	clear(passphrase)
	return own
}

// Create makes a new key of the algorithm (ES256, ES384, RS256 or ECDH-P384) and writes it, locked with the passphrase, to a new file at
// path. It copies passphrase and zeroes the slice at once. The passphrase has 15 characters or more (ErrShort), in UTF-8, with no control
// character (ErrForm). The host keeps the KeyID of the key apart from the file, for Open, and clears its Octets.
//
// The file is encrypted in memory; a temporary file beside path holds only ciphertext (mode 0600, synced), is hard-linked to path, and is
// removed; then the directory is synced. A crash may leave a file ".tmp-…" of ciphertext. A file at path is never replaced (ErrExists).
// The file system must have hard links. When only the sync of the directory fails, Create returns the key AND ErrNotSynced: the file is
// there and opens, so keep the KeyID (and clear the Octets); it may not survive a power cut. With every other error there is no key, and
// no file of this call is at path, with one exception: the hard link reported an error and the name could not be looked at afterwards.
// The error then says that the file may be there; its key is lost to the caller, so a person removes it.
//
// Create does not open the file again before it succeeds: that is a second scrypt run of the same memory and time, and reading back what
// was just written shows the copy in the page cache, not the one on the disk. So a host opens the file once, with Open, before it relies
// on the key: before it publishes the public key or lets anything be signed or locked with it.
func Create(path, algorithm string, passphrase []byte, o Options) (software.Key, error) {
	passphrase = take(passphrase)
	defer clear(passphrase)
	logN, _, err := o.costs()
	if err != nil {
		return software.Key{}, err
	}
	if !known(algorithm) {
		return software.Key{}, errAlgorithm
	}
	// A slice that another call zeroed, in whole or in part, has a NUL.
	if bytes.IndexFunc(passphrase, unicode.IsControl) >= 0 {
		return software.Key{}, ErrForm
	}
	if !utf8.Valid(passphrase) || utf8.RuneCount(passphrase) < minCharacters {
		return software.Key{}, ErrShort
	}
	// Before the work; the hard link is what guarantees it.
	switch _, err := os.Lstat(path); { //nolint:gosec // the path is the host's own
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
	switch err := place(path, sealed); {
	case errors.Is(err, fs.ErrExist):
		return software.Key{}, ErrExists
	case errors.Is(err, ErrNotSynced):
		done = true
		return key, err
	case err != nil:
		return software.Key{}, err
	}
	done = true
	return key, nil
}

// Open reads the file at path with the passphrase and returns its key, which must be a key of the algorithm with the keyID that the host
// expects (ErrOtherKey): a file swapped for another is refused. The file holds no algorithm: a P-384 key opens as ES384 and as ECDH-P384.
// Open copies passphrase and zeroes the slice at once; a slice of zeros only is ErrForm. The path is a regular file, or a link to one.
// The host clears the Octets of the key.
//
// The cost of the file is read and judged before scrypt runs. A file that is not there, and an I/O error, are errors of the file system
// (errors.Is finds fs.ErrNotExist).
func Open(path, algorithm, keyID string, passphrase []byte, o Options) (software.Key, error) {
	passphrase = take(passphrase)
	defer clear(passphrase)
	_, most, err := o.costs()
	if err != nil {
		return software.Key{}, err
	}
	if !known(algorithm) {
		return software.Key{}, errAlgorithm
	}
	if len(passphrase) > 0 && bytes.Count(passphrase, []byte{0}) == len(passphrase) {
		return software.Key{}, ErrForm
	}
	raw, err := readFile(path)
	if err != nil {
		return software.Key{}, err
	}
	logN, err := cost(raw)
	if err != nil {
		return software.Key{}, err
	}
	if logN < lowestLogN || logN > most {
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
	// Without O_NONBLOCK the open of a FIFO waits for a writer.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0) //nolint:gosec // the path is the host's own
	if err != nil {
		return nil, bare(err)
	}
	defer func() { _ = f.Close() }()
	switch fi, err := f.Stat(); {
	case err != nil:
		return nil, bare(err)
	case !fi.Mode().IsRegular():
		return nil, errIrregular
	}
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
