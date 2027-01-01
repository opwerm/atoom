package wrapsfile

import (
	"bufio"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"regexp"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/internal/label"
	"atoom.id/blocks/seal/internal/names"
	"atoom.id/blocks/seal/internal/wrap"
	"atoom.id/key/purpose"
	"atoom.id/strictjson"
)

// Expect is what the host's reviewed configuration says of a file. Nothing of it is taken from the file.
type Expect struct {
	Installation string // the block's Options.Installation
	Domain       string // the block's Options.ProvenWrapDomain; empty is its default, "atoom-wrap-v2"
	// Recipients are the wrapping keys that wraps are taken for; their makers are trusted.
	Recipients []*ecdh.PublicKey
	// FormerMakers are further keys whose wraps are trusted, and that no wrap is taken for unless they are recipients too.
	FormerMakers []*ecdh.PublicKey
	// RevokedKeys are keys whose wraps are skipped, whatever else lists them.
	RevokedKeys []*ecdh.PublicKey
	Erased      []Line // lines that are skipped in every generation, with their marks
	// Missing are data keys that may be left without a wrap for any recipient: the rest of the file is then taken, and Skipped.Missing
	// counts them. Any other such data key still refuses the file (uncovered).
	Missing []DataKey
	Sum     string // the sum recorded at the export, in hex; empty compares nothing
	// AcceptFirstForm takes a file that says that items of the first form were left out of it (Report.FirstForm); without it such a file
	// is refused (first_form). AcceptUnreadable does the same for items that could not be read whole (Report.Unreadable, unreadable). The
	// two are apart: a store with wraps of the first form is a routine, an item that cannot be read is damage.
	AcceptFirstForm  bool
	AcceptUnreadable bool
	Limits           Limits
}

// File is a file that Read has taken. It keeps the reader it was read from, which Import and Abort read again: it stays open and is not
// used by anything else meanwhile, and a File is used by one call at a time.
type File struct {
	Installation string
	Domain       string
	Report       Report // what an import would take, what is skipped, and the sum

	r      io.ReadSeeker
	expect Expect
	sums   [][sha256.Size]byte // of the chunks, for the later passes
}

// entry is a line of a mark or a wrap, as the item it stands for.
type entry struct {
	line  int
	rest  string        // the key of the item, without its prefix
	value proto.Message // a GenerationMark or a DataKeyWrap
	data  DataKey       // the data key of the line
	mark  bool
	taken bool // an import writes it: it is not erased, revoked or for a recipient that is not configured
}

var labelPattern = regexp.MustCompile(`^[a-z2-7]{52}$`)

// reading is the state of one pass over a file. It holds keys and counters, never the lines.
type reading struct {
	br     *bufio.Reader
	hash   hash.Hash
	limits Limits
	line   int
	octets uint64

	keys    map[string]bool // the labels of the header's keys, each true once a wrap names it
	trusted map[string]bool
	listed  map[string]bool
	revoked map[string]bool
	erased  map[Line]bool
	missing map[DataKey]bool

	wraps, marks uint64 // lines of each kind
	lastMark     string // the store key of the last mark, without prefix and form
	lastWrap     string

	// The data key whose wraps are being read: they stand together.
	current DataKey
	open    bool
	covered bool
	bare    []DataKey // the data keys with no wrap that is taken, up to maxNamed

	// The data key of the last wrap line, whatever is done with it, and the lines of it.
	last      DataKey
	lastLines int

	emit   func(entry) error // nil when only the check is wanted
	report Report
}

// Read reads a whole file from its start and checks it. It needs no private key and no store, and opens no wrap. It holds keys and
// counters, not the file. A file that is not taken is a *Refusal; another error is a failed read, or options that are no options.
func Read(r io.ReadSeeker, x Expect) (*File, error) {
	if x.Domain == "" {
		x.Domain = defaultDomain
	}
	if x.Installation == "" {
		return nil, errors.New("wrapsfile: no installation is expected")
	}
	for _, keys := range [][]*ecdh.PublicKey{x.Recipients, x.FormerMakers, x.RevokedKeys} {
		if err := p384(keys); err != nil {
			return nil, err
		}
	}
	// A line or a data key that no line of a file can have would silently match nothing.
	for _, l := range x.Erased {
		if !possible(l.Scope, l.Purpose) {
			return nil, errors.New("wrapsfile: Erased: a scope or a purpose that no line has (the installation's own scope is the empty one)")
		}
	}
	for _, k := range x.Missing {
		if !possible(k.Scope, k.Purpose) || k.Generation == 0 {
			return nil, errors.New("wrapsfile: Missing: a data key that no line has (the installation's own scope is the empty one)")
		}
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("wrapsfile: read: %w", err)
	}
	rec := newRecorder(r)
	report, err := scan(rec, x, nil)
	if err != nil {
		return nil, err
	}
	return &File{Installation: x.Installation, Domain: x.Domain, Report: report, r: r, expect: x, sums: rec.done()}, nil
}

// possible says whether a line of a file can name the scope and purpose, as a caller writes them.
func possible(scope, lineOf string) bool {
	return (scope == "" || scope != "-" && names.Scope.MatchString(scope)) && len(lineOf) <= purpose.MaxName && names.Name.MatchString(lineOf)
}

// again reads the file once more, checks it as Read did, and gives each line of a mark or a wrap to emit. No line is given from a part of
// the file that is not the one that Read checked.
func (f *File) again(emit func(entry) error) error {
	if f == nil || f.r == nil {
		return errors.New("wrapsfile: the file is not one that Read returned")
	}
	if _, err := f.r.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("wrapsfile: read: %w", err)
	}
	x := f.expect
	x.Sum = f.Report.Sum
	_, err := scan(&verified{r: f.r, sums: f.sums, buf: make([]byte, chunkLen)}, x, emit)
	return err
}

// scan is one pass over a file, from where r stands.
func scan(r io.Reader, x Expect, emit func(entry) error) (Report, error) {
	st := &reading{
		br: bufio.NewReaderSize(r, maxHeaderLine+1), hash: sha256.New(), limits: x.Limits.withDefaults(), emit: emit,
		keys: map[string]bool{}, trusted: map[string]bool{}, listed: map[string]bool{}, revoked: map[string]bool{}, erased: map[Line]bool{},
		missing: map[DataKey]bool{},
	}
	for _, k := range x.Missing {
		st.missing[k] = true
	}
	for _, k := range x.Recipients {
		st.listed[label.Recipient(k)] = true
		st.trusted[label.Recipient(k)] = true
	}
	for _, k := range x.FormerMakers {
		st.trusted[label.Recipient(k)] = true
	}
	for _, k := range x.RevokedKeys {
		st.revoked[label.Recipient(k)] = true
	}
	for _, l := range x.Erased {
		st.erased[l] = true
	}
	head, err := st.header(x)
	if err != nil {
		return Report{}, err
	}
	sum, err := st.body(head)
	if err != nil {
		return Report{}, err
	}
	if x.Sum != "" && !strings.EqualFold(x.Sum, sum) {
		return Report{}, st.refuse(ReasonExpectedSum)
	}
	if head.Unreadable > 0 && !x.AcceptUnreadable {
		return Report{}, &Refusal{Reason: ReasonUnreadable, Count: head.Unreadable}
	}
	if head.FirstForm > 0 && !x.AcceptFirstForm {
		return Report{}, &Refusal{Reason: ReasonFirstForm, Count: head.FirstForm}
	}
	st.closeKey()
	if len(st.bare) > 0 {
		return Report{}, &Refusal{Reason: ReasonUncovered, Keys: st.bare}
	}
	st.report.FirstForm, st.report.Unreadable = head.FirstForm, head.Unreadable
	st.report.Sum = sum
	return st.report, nil
}

func (st *reading) refuse(reason Reason) error { return &Refusal{Reason: reason, Line: st.line} }

// next reads a line with its end of line. The slice is good until the next call.
func (st *reading) next(most int) ([]byte, error) {
	st.line++
	b, err := st.br.ReadSlice('\n')
	switch {
	case errors.Is(err, errFileChanged):
		return nil, errFileChanged
	case errors.Is(err, bufio.ErrBufferFull):
		return nil, st.refuse(ReasonLimit)
	case errors.Is(err, io.EOF):
		return nil, st.refuse(ReasonCut)
	case err != nil:
		return nil, fmt.Errorf("wrapsfile: read: %w", err)
	}
	st.octets += uint64(len(b))
	if len(b)-1 > most || st.octets > st.limits.Bytes {
		return nil, st.refuse(ReasonLimit)
	}
	return b, nil
}

func (st *reading) object(line []byte) (*strictjson.Object, error) {
	o, ok := strictjson.ParseObject(line)
	if !ok {
		return nil, st.refuse(ReasonEncoding)
	}
	return o, nil
}

func (st *reading) str(o *strictjson.Object, name string) (string, error) {
	s, ok := o.Str(name)
	if !ok {
		return "", st.refuse(ReasonValue)
	}
	return s, nil
}

// number is a member that is a plain integer, 0 to most.
func (st *reading) number(o *strictjson.Object, name string, most uint64) (uint64, error) {
	s, ok := o.Num(name)
	if !ok {
		return 0, st.refuse(ReasonValue)
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || n > most {
		return 0, st.refuse(ReasonValue)
	}
	return n, nil
}

func (st *reading) binary(o *strictjson.Object, name string, length int) ([]byte, error) {
	s, err := st.str(o, name)
	if err != nil {
		return nil, err
	}
	enc := base64.RawURLEncoding.Strict()
	if len(s) != enc.EncodedLen(length) {
		return nil, st.refuse(ReasonValue)
	}
	b, err := enc.DecodeString(s)
	if err != nil || len(b) != length {
		return nil, st.refuse(ReasonValue)
	}
	return b, nil
}

func (st *reading) header(x Expect) (header, error) {
	var head header
	line, err := st.next(maxHeaderLine)
	if err != nil {
		return head, err
	}
	st.hash.Write(line)
	o, err := st.object(line)
	if err != nil {
		return head, err
	}
	// The format comes first: another format has other members.
	if _, ok := o.Get("format"); !ok {
		return head, st.refuse(ReasonMember)
	}
	format, err := st.str(o, "format")
	if err != nil {
		return head, err
	}
	if format != Format {
		return head, st.refuse(ReasonFormat)
	}
	if !o.Exactly("format", "installation", "domain", "keys", "wraps", "marks", "first_form", "unreadable") {
		return head, st.refuse(ReasonMember)
	}
	if head.Installation, err = st.str(o, "installation"); err != nil {
		return head, err
	}
	if head.Installation == "" || len(head.Installation) > maxInstallation {
		return head, st.refuse(ReasonValue)
	}
	if head.Installation != x.Installation {
		return head, st.refuse(ReasonInstallation)
	}
	if head.Domain, err = st.str(o, "domain"); err != nil {
		return head, err
	}
	if head.Domain == "" || len(head.Domain) > maxDomain {
		return head, st.refuse(ReasonValue)
	}
	if head.Domain != x.Domain {
		return head, st.refuse(ReasonDomain)
	}
	if err := st.headerKeys(o); err != nil {
		return head, err
	}
	const any64 = ^uint64(0)
	if head.Wraps, err = st.number(o, "wraps", any64); err != nil {
		return head, err
	}
	if head.Marks, err = st.number(o, "marks", any64); err != nil {
		return head, err
	}
	if head.FirstForm, err = st.number(o, "first_form", any64); err != nil {
		return head, err
	}
	if head.Unreadable, err = st.number(o, "unreadable", any64); err != nil {
		return head, err
	}
	if head.Wraps > st.limits.Wraps || head.Marks > st.limits.Marks {
		return head, st.refuse(ReasonLimit)
	}
	return head, nil
}

func (st *reading) headerKeys(o *strictjson.Object) error {
	keys, ok := o.Arr("keys")
	if !ok {
		return st.refuse(ReasonValue)
	}
	if len(keys) > maxKeys {
		return st.refuse(ReasonLimit)
	}
	last := "" // the labels rise strictly, so none stands twice
	for _, v := range keys {
		k, ok := v.(*strictjson.Object)
		if !ok {
			return st.refuse(ReasonValue)
		}
		if !k.Exactly("label", "public") {
			return st.refuse(ReasonMember)
		}
		name, err := st.str(k, "label")
		if err != nil {
			return err
		}
		if !labelPattern.MatchString(name) {
			return st.refuse(ReasonValue)
		}
		if name <= last {
			return st.refuse(ReasonOrder)
		}
		last = name
		point, err := st.binary(k, "public", pointLen)
		if err != nil {
			return err
		}
		pub, err := wrap.ParsePublic(point)
		if err != nil {
			return st.refuse(ReasonKey)
		}
		if label.Recipient(pub) != name {
			return st.refuse(ReasonLabel)
		}
		st.keys[name] = false // no wrap has named it yet
	}
	return nil
}

// body reads the lines after the header, and returns the sum of the end line once it holds.
func (st *reading) body(head header) (string, error) {
	for {
		line, err := st.next(maxLine)
		if err != nil {
			return "", err
		}
		o, err := st.object(line)
		if err != nil {
			return "", err
		}
		if len(o.Keys) != 1 {
			return "", st.refuse(ReasonMember)
		}
		kind := o.Keys[0]
		if kind == "end" {
			return st.end(head, o)
		}
		if kind != "mark" && kind != "wrap" {
			return "", st.refuse(ReasonMember)
		}
		st.hash.Write(line)
		body, ok := o.Values[0].(*strictjson.Object)
		if !ok {
			return "", st.refuse(ReasonValue)
		}
		if kind == "mark" {
			err = st.mark(body)
		} else {
			err = st.wrap(body)
		}
		if err != nil {
			return "", err
		}
	}
}

func (st *reading) end(head header, o *strictjson.Object) (string, error) {
	named, ok := o.Values[0].(string)
	if !ok || len(named) != 2*sha256.Size || strings.ToLower(named) != named {
		return "", st.refuse(ReasonValue)
	}
	if _, err := hex.DecodeString(named); err != nil {
		return "", st.refuse(ReasonValue)
	}
	if named != hex.EncodeToString(st.hash.Sum(nil)) {
		return "", st.refuse(ReasonSum)
	}
	if st.wraps != head.Wraps || st.marks != head.Marks {
		return "", st.refuse(ReasonCount)
	}
	for _, named := range st.keys {
		if !named {
			return "", &Refusal{Reason: ReasonLabel, Line: 1} // a key that no wrap names
		}
	}
	switch _, err := st.br.ReadByte(); {
	case err == nil:
		return "", st.refuse(ReasonTrailing)
	case errors.Is(err, errFileChanged):
		return "", errFileChanged
	case !errors.Is(err, io.EOF):
		return "", fmt.Errorf("wrapsfile: read: %w", err)
	}
	return named, nil
}

// address reads the scope, purpose and generation of a line, and returns them with the store key they stand for, without its prefix.
func (st *reading) address(o *strictjson.Object) (DataKey, string, error) {
	var k DataKey
	scope, err := st.str(o, "scope")
	if err != nil {
		return k, "", err
	}
	if k.Purpose, err = st.str(o, "purpose"); err != nil {
		return k, "", err
	}
	if scope != "-" {
		if !names.Scope.MatchString(scope) {
			return k, "", st.refuse(ReasonValue)
		}
		k.Scope = scope
	}
	if len(k.Purpose) > purpose.MaxName || !names.Name.MatchString(k.Purpose) {
		return k, "", st.refuse(ReasonValue)
	}
	n, err := st.number(o, "generation", 1<<32-1)
	if err != nil {
		return k, "", err
	}
	if n == 0 {
		return k, "", st.refuse(ReasonValue)
	}
	k.Generation = uint32(n) //nolint:gosec // number holds it to 32 bits
	return k, scope + "/" + k.Purpose + "/" + strconv.FormatUint(n, 10), nil
}

func (st *reading) mark(o *strictjson.Object) error {
	if !o.Exactly("scope", "purpose", "generation") {
		return st.refuse(ReasonMember)
	}
	k, key, err := st.address(o)
	if err != nil {
		return err
	}
	// Marks stand before the wraps.
	if st.wraps > 0 || key <= st.lastMark {
		return st.refuse(ReasonOrder)
	}
	st.lastMark = key
	st.marks++
	if st.marks > st.limits.Marks {
		return st.refuse(ReasonLimit)
	}
	erased := st.erased[Line{k.Scope, k.Purpose}]
	if erased {
		st.report.Skipped.Erased++
	} else {
		st.report.Marks++
	}
	if st.emit == nil {
		return nil
	}
	return st.emit(entry{line: st.line, rest: kindMark + key, value: &sealv1alpha1.GenerationMark{Compromised: true}, data: k, mark: true, taken: !erased})
}

func (st *reading) wrap(o *strictjson.Object) error {
	if !o.Exactly("scope", "purpose", "generation", "recipient", "maker", "ephemeral", "wrapped") {
		return st.refuse(ReasonMember)
	}
	k, key, err := st.address(o)
	if err != nil {
		return err
	}
	recipient, err := st.str(o, "recipient")
	if err != nil {
		return err
	}
	maker, err := st.str(o, "maker")
	if err != nil {
		return err
	}
	if maker == "" {
		return st.refuse(ReasonMaker)
	}
	if !labelPattern.MatchString(recipient) || !labelPattern.MatchString(maker) {
		return st.refuse(ReasonValue)
	}
	ephemeral, err := st.binary(o, "ephemeral", pointLen)
	if err != nil {
		return err
	}
	if _, err := wrap.ParsePublic(ephemeral); err != nil {
		return st.refuse(ReasonKey)
	}
	wrapped, err := st.binary(o, "wrapped", wrappedLen)
	if err != nil {
		return err
	}
	key += "/" + recipient
	if key <= st.lastWrap {
		return st.refuse(ReasonOrder)
	}
	st.lastWrap = key
	st.wraps++
	if st.wraps > st.limits.Wraps {
		return st.refuse(ReasonLimit)
	}
	for _, name := range []string{recipient, maker} {
		if _, ok := st.keys[name]; !ok {
			return st.refuse(ReasonLabel)
		}
		st.keys[name] = true
	}
	if !st.trusted[maker] && !st.revoked[maker] {
		return st.refuse(ReasonMaker)
	}
	// An import writes the wraps of one data key in one transaction.
	if k != st.last {
		st.last, st.lastLines = k, 0
	}
	if st.lastLines++; st.lastLines > maxBatch {
		return st.refuse(ReasonLimit)
	}
	e := entry{line: st.line, rest: kindWrap + key, data: k}
	if st.emit != nil {
		e.value = &sealv1alpha1.DataKeyWrap{
			Purpose: k.Purpose, Generation: k.Generation, Recipient: recipient, Maker: maker, EphemeralPublic: ephemeral, WrappedKey: wrapped,
		}
	}
	if st.erased[Line{k.Scope, k.Purpose}] {
		st.report.Skipped.Erased++
		return st.give(e)
	}
	if !st.open || k != st.current {
		st.closeKey()
		st.current, st.open, st.covered = k, true, false
	}
	switch {
	case st.revoked[maker]:
		st.report.Skipped.Revoked++
	case !st.listed[recipient] || st.revoked[recipient]:
		st.report.Skipped.Unlisted++
	default:
		st.report.Wraps++
		st.covered = true
		e.taken = true
	}
	return st.give(e)
}

func (st *reading) give(e entry) error {
	if st.emit == nil {
		return nil
	}
	return st.emit(e)
}

// closeKey notes the data key read last when none of its wraps is taken.
func (st *reading) closeKey() {
	switch {
	case !st.open || st.covered:
	case st.missing[st.current]:
		st.report.Skipped.Missing++
	case len(st.bare) < maxNamed:
		st.bare = append(st.bare, st.current)
	}
	st.open = false
}
