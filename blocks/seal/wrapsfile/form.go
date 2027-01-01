// Package wrapsfile writes the wraps of a seal block's store to a file, checks such a file and loads it into an empty store
// (blocks/seal/docs/wraps-file.md).
//
// The file holds the proven wraps and the marks of compromised generations. Nothing in it is opened: no call needs a private key. Read
// checks a whole file against what the host's configuration says is trusted; Export writes a file and hands it out only after Read has
// taken it; Import writes what Read takes into an empty store, under a marker item that stays until the store holds exactly that, and
// Abort takes an unfinished import back. While the marker is there, the block refuses to serve from the store.
package wrapsfile

import (
	"crypto/ecdh"
	"errors"
	"strconv"
)

// Format is the value of the header's member format.
const Format = "atoom.seal.wraps.v1"

// Reason says why a file, or an export, is refused.
type Reason string

// The reasons of Read.
const (
	ReasonFormat       Reason = "format"       // another or unknown format
	ReasonEncoding     Reason = "encoding"     // not UTF-8, not one JSON object, a member twice
	ReasonMember       Reason = "member"       // a member unknown or missing, a line of an unknown kind
	ReasonValue        Reason = "value"        // a type, a length, a pattern, base64
	ReasonLimit        Reason = "limit"        // a line, a count or the file is beyond its limit
	ReasonInstallation Reason = "installation" // not the configured installation
	ReasonDomain       Reason = "domain"       // not the configured domain
	ReasonOrder        Reason = "order"        // not sorted, or a line twice
	ReasonCount        Reason = "count"        // other counts than the header says
	ReasonCut          Reason = "cut"          // no end line, or no last end of line
	ReasonSum          Reason = "sum"          // another sum than the end line names
	ReasonTrailing     Reason = "trailing"     // octets after the end line
	ReasonExpectedSum  Reason = "expected_sum" // not the sum that the caller recorded
	ReasonLabel        Reason = "label"        // a label that is not its key's, one with no key, or a key that no wrap names
	ReasonKey          Reason = "key"          // not a point of P-384
	ReasonMaker        Reason = "maker"        // an empty maker, or one neither trusted nor revoked
	ReasonUncovered    Reason = "uncovered"    // a data key without a wrap that it needs
)

// The reasons of Export beside ReasonLimit and ReasonUncovered. With unreadable and first_form, Read refuses too: the file says that items
// of that kind were left out of it, and the caller has not accepted that.
const (
	ReasonUnreadable   Reason = "unreadable"    // there are items that cannot be read whole
	ReasonNothing      Reason = "nothing"       // no wrap to write
	ReasonFirstForm    Reason = "first_form"    // there are wraps of the first form, which would not open after an import
	ReasonUnderRoot    Reason = "under_root"    // there are data keys under the root, which this file cannot hold
	ReasonUnknownLabel Reason = "unknown_label" // a wrap names a label with no public key in the options
	ReasonExport       Reason = "export"        // no snapshot, and the options of a read in two passes are not set
	ReasonChanged      Reason = "changed"       // between the two passes something was written over or deleted
	ReasonStore        Reason = "store"         // a store call failed
)

// The reasons of Import and Abort beside ReasonNothing, ReasonSum and ReasonStore.
const (
	ReasonNotEmpty  Reason = "not_empty"  // the store holds an item under the prefix
	ReasonImporting Reason = "importing"  // Export: an import is not finished; Import, Abort: a marker that this release does not read
	ReasonOtherFile Reason = "other_file" // the marker is of the import of another file
	ReasonDiffers   Reason = "differs"    // an item is there with another value than its line
	ReasonForeign   Reason = "foreign"    // the store holds not exactly what the file gives
	ReasonFenced    Reason = "fenced"     // another Import or Abort took over, or the marker was removed
)

// The block's defaults (seal.DefaultProvenWrapDomain, seal.DefaultKeyPrefix), which a test holds them to: this package does not link
// the block.
const (
	defaultDomain    = "atoom-wrap-v2"
	defaultKeyPrefix = "seal/"
)

// maxNamed is the most data keys a refusal names.
const maxNamed = 100

// Line is one scope and purpose. An empty scope is the installation's own.
type Line struct{ Scope, Purpose string }

// DataKey is one generation of a line.
type DataKey struct {
	Scope, Purpose string
	Generation     uint32
}

// Refusal is a file, or an export, that is not taken. Its text holds no value of the file or of the store.
type Refusal struct {
	Reason Reason
	Line   int // the line of the file, from 1; 0 when no line is at fault
	// Keys are up to 100 data keys at fault, with uncovered, unknown_label and unreadable from Export (those whose item's key can be read).
	Keys []DataKey
	// Count is how many items: with unreadable, those that Export cannot read whole, or those that the file given to Read says were left
	// out; with first_form from Read, those left out; with foreign, those too many and the lines that are missing (0 when an item changed
	// under an Abort). With foreign, Keys are the data keys of those items and lines, where an item's key can be read.
	Count uint64
	cause error // with store: the error of the store call
}

// Unwrap is the error of the store call that failed, with the reason store; nil else. It is what a driver or a transport answered: the
// drivers of this repository answer a code and a fixed reason, and nothing of the engine's text. This package holds no private key and
// no data key, so no call of it sends one; what another handler or transport puts into its errors is the host's to know.
func (r *Refusal) Unwrap() error { return r.cause }

func (r *Refusal) Error() string {
	if r.Line == 0 {
		return "wrapsfile: " + string(r.Reason)
	}
	return "wrapsfile: " + string(r.Reason) + " at line " + strconv.Itoa(r.Line)
}

// The limits that a zero field of Limits takes, and those that are fixed.
const (
	DefaultMaxWraps uint64 = 10_000_000
	DefaultMaxMarks uint64 = 1_000_000
	DefaultMaxBytes uint64 = 8 << 30

	maxHeaderLine   = 128 << 10 // without its end of line
	maxLine         = 4096      // without its end of line
	maxKeys         = 256
	maxInstallation = 1024
	maxDomain       = 64

	// maxBatch is the most items that an import writes or deletes in one transaction, and so the most wraps of one data key: with the
	// condition on the fence item it is 100 writes, what the strictest driver of the port takes.
	maxBatch = 99
)

// Limits bound a file. The same limits go to Export and to Read. A zero field is its default.
type Limits struct {
	Wraps uint64
	Marks uint64
	Bytes uint64
}

func (l Limits) withDefaults() Limits {
	if l.Wraps == 0 {
		l.Wraps = DefaultMaxWraps
	}
	if l.Marks == 0 {
		l.Marks = DefaultMaxMarks
	}
	if l.Bytes == 0 {
		l.Bytes = DefaultMaxBytes
	}
	return l
}

// Skipped counts what Read, and so Import, does not take of a file.
type Skipped struct {
	Erased   uint64 // wraps and marks of an erased line
	Revoked  uint64 // wraps of a revoked maker
	Unlisted uint64 // wraps for a recipient that is not configured
	Missing  uint64 // data keys that are left with no wrap, as Expect.Missing allows
}

// Report counts what a call took.
type Report struct {
	Wraps      uint64 // Read and Export: wraps taken; Import: written by this call; Abort: deleted by this call
	Marks      uint64 // the same for marks
	WrapsThere uint64 // Import: wraps that were in the store already, from an earlier call
	MarksThere uint64 // the same for marks
	Skipped    Skipped
	// FirstForm and Unreadable count the items of the store that the export left out of the file on purpose, as the file's header says it:
	// both 0 for a whole file. An item is one wrap of one data key for one recipient, or one mark; none of them is a count of data keys.
	FirstForm  uint64 // items of the first form (under wrap/), left out with ExportOptions.SkipFirstForm
	Unreadable uint64 // items under wrap2/ and mark2/ that Export cannot read whole and did not put in the file (SkipUnreadable)
	// MarksNotWhole counts, in Export with SkipUnreadable, the marks that it cannot read whole and that are in the file all the same, as the
	// block takes them for marks. They are not left out, and the file does not count them.
	MarksNotWhole uint64
	Sum           string // the SHA-256 of the file, as its end line has it
}

func p384(keys []*ecdh.PublicKey) error {
	for _, k := range keys {
		if k == nil || k.Curve() != ecdh.P384() {
			return errors.New("wrapsfile: a public key is not a P-384 key")
		}
	}
	return nil
}

// The members of the lines, in the order written.

type headerKey struct {
	Label  string `json:"label"`
	Public string `json:"public"`
}

type header struct {
	Format       string      `json:"format"`
	Installation string      `json:"installation"`
	Domain       string      `json:"domain"`
	Keys         []headerKey `json:"keys"`
	Wraps        uint64      `json:"wraps"`
	Marks        uint64      `json:"marks"`
	FirstForm    uint64      `json:"first_form"`
	Unreadable   uint64      `json:"unreadable"`
}

type markBody struct {
	Scope      string `json:"scope"`
	Purpose    string `json:"purpose"`
	Generation uint32 `json:"generation"`
}

type wrapBody struct {
	Scope      string `json:"scope"`
	Purpose    string `json:"purpose"`
	Generation uint32 `json:"generation"`
	Recipient  string `json:"recipient"`
	Maker      string `json:"maker"`
	Ephemeral  string `json:"ephemeral"`
	Wrapped    string `json:"wrapped"`
}

// The lengths of the binary values.
const (
	pointLen   = 97
	wrappedLen = 40
)
