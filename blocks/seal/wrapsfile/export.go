package wrapsfile

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/internal/label"
	"atoom.id/blocks/seal/internal/marker"
	"atoom.id/blocks/seal/internal/names"
	"atoom.id/blocks/seal/internal/wrap"
	"atoom.id/common/refusal"
	"atoom.id/key/purpose"
	"atoom.id/store/export"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
)

// ExportOptions are the options of Export. Installation, and a public key for each label that a wrap names, are required.
type ExportOptions struct {
	Installation string // the block's Options.Installation
	Domain       string // the block's Options.ProvenWrapDomain; empty is its default, "atoom-wrap-v2"
	KeyPrefix    string // the block's Options.KeyPrefix; empty is its default, "seal/"
	// Keys are the public keys of the recipients and of the makers, removed ones included: the items hold labels only.
	Keys []*ecdh.PublicKey
	// Require are keys that every data key must have a wrap for, as a recovery key. They count among Keys.
	Require []*ecdh.PublicKey
	Limits  Limits
	// NoChanges states that no Erase, Rewrap or MarkCompromised, and no Import or Abort, runs until Export returns. A store with no
	// snapshot is read only with it.
	NoChanges bool
	// SkipFirstForm leaves out the wraps of the first form, which would not open after an import. The report and the file count them
	// (Report.FirstForm).
	SkipFirstForm bool
	// SkipUnreadable leaves out the items that Export cannot read whole, which the report and the file then count (Report.Unreadable); a
	// mark that the block takes for one stays in the file (Report.MarksNotWhole). Without it such items are refused (unreadable).
	SkipUnreadable bool
	// Pages reads in two passes by Query even where the store gives a snapshot: for a job that may only read, over an engine whose export
	// writes.
	Pages bool
	// TempDir is the directory of the temporary files; empty is that of os.CreateTemp. They hold wraps and the names of scopes.
	TempDir string
}

const (
	kindMark      = "mark2/"
	kindWrap      = "wrap2/"
	kindFirstForm = "wrap/"
	kindUnderRoot = "rootkey/" // data keys under the root: blobs that a line of the file cannot hold

	pageSize = 500
)

// errNoSnapshot says that the store serves no export, or none of a snapshot.
var errNoSnapshot = errors.New("wrapsfile: no snapshot")

// Export writes the file of the proven wraps and marks under the block's prefix to w. It reads the store's snapshot export where there is
// one, and else the items twice by Query (ExportOptions.NoChanges and Require). The file is written to temporary files first and checked
// by Read, under the same limits; w gets it only when it is whole. While the marker of an unfinished import is there, it refuses
// (importing). An item that it cannot read whole refuses it (unreadable), unless the options leave such items out. A store with a data key
// under the root is refused (under_root). It needs no private key and writes nothing to the store. A refusal is a *Refusal; the report is
// empty with any error.
func Export(ctx context.Context, items storev1alpha1connect.ItemServiceClient, w io.Writer, o ExportOptions) (Report, error) {
	c, err := newCollector(o)
	if err != nil {
		return Report{}, err
	}
	defer c.close()
	err = errNoSnapshot
	if !o.Pages {
		err = c.snapshot(ctx, items)
	}
	if errors.Is(err, errNoSnapshot) {
		err = c.twoPasses(ctx, items)
	}
	if err != nil {
		return Report{}, err
	}
	return c.deliver(w)
}

// spool is a temporary file that is written and then read from its start.
type spool struct {
	f *os.File
	w *bufio.Writer
}

func (s *spool) rewind() (*bufio.Reader, error) {
	if err := s.w.Flush(); err != nil {
		return nil, temporary(err)
	}
	if _, err := s.f.Seek(0, io.SeekStart); err != nil {
		return nil, temporary(err)
	}
	return bufio.NewReader(s.f), nil
}

func temporary(err error) error { return fmt.Errorf("wrapsfile: temporary file: %w", err) }

// collector takes the items of the store and writes the lines of the file. It holds labels and counters, never the items.
type collector struct {
	o      ExportOptions
	limits Limits
	known  map[string]*ecdh.PublicKey // by label, of Keys and Require
	used   map[string]bool            // the labels that a wrap names
	need   []string                   // the labels of Require

	spools       []*spool
	marks, wraps *spool
	report       Report
	octets       uint64

	current DataKey
	open    bool
	has     map[string]bool // the recipients of the data key being read
	bare    []DataKey

	unreadable []DataKey // of the items that cannot be read whole
}

func newCollector(o ExportOptions) (*collector, error) {
	if o.Domain == "" {
		o.Domain = defaultDomain
	}
	if o.KeyPrefix == "" {
		o.KeyPrefix = defaultKeyPrefix
	}
	switch {
	case o.Installation == "" || len(o.Installation) > maxInstallation || !utf8.ValidString(o.Installation):
		return nil, errors.New("wrapsfile: Installation: 1 to 1024 bytes of UTF-8")
	case len(o.Domain) > maxDomain || !utf8.ValidString(o.Domain):
		return nil, errors.New("wrapsfile: Domain: at most 64 bytes of UTF-8")
	case !names.Prefix.MatchString(o.KeyPrefix):
		return nil, errors.New("wrapsfile: KeyPrefix: printable ASCII without a space, ending with '/', at most 128 bytes")
	}
	if err := errors.Join(p384(o.Keys), p384(o.Require)); err != nil {
		return nil, err
	}
	c := &collector{o: o, limits: o.Limits.withDefaults(), known: map[string]*ecdh.PublicKey{}, used: map[string]bool{}, has: map[string]bool{}}
	for _, k := range o.Keys {
		c.known[label.Recipient(k)] = k
	}
	for _, k := range o.Require {
		c.known[label.Recipient(k)] = k
		c.need = append(c.need, label.Recipient(k))
	}
	var err error
	if c.marks, err = c.spool(); err != nil {
		c.close()
		return nil, err
	}
	if c.wraps, err = c.spool(); err != nil {
		c.close()
		return nil, err
	}
	return c, nil
}

func (c *collector) spool() (*spool, error) {
	f, err := os.CreateTemp(c.o.TempDir, "wraps-*")
	if err != nil {
		return nil, temporary(err)
	}
	s := &spool{f: f, w: bufio.NewWriter(f)}
	c.spools = append(c.spools, s)
	return s, nil
}

// close removes the temporary files.
func (c *collector) close() {
	for _, s := range c.spools {
		_ = s.f.Close()
		_ = os.Remove(s.f.Name())
	}
}

// storeError is the answer for a store call that failed: the end of the caller's context, or ReasonStore with the error of the call, nil
// where the call answered and its answer is not usable.
func storeError(ctx context.Context, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return &Refusal{Reason: ReasonStore, cause: cause}
}

// snapshot reads the items from one snapshot export. errNoSnapshot when the store gives none, before any item.
func (c *collector) snapshot(ctx context.Context, items storev1alpha1connect.ItemServiceClient) error {
	// The marker of an import is read in the same snapshot as the items.
	prefixes := [][]byte{
		marker.Key(c.o.KeyPrefix), []byte(c.o.KeyPrefix + kindUnderRoot), []byte(c.o.KeyPrefix + kindMark), []byte(c.o.KeyPrefix + kindWrap),
		[]byte(c.o.KeyPrefix + kindFirstForm),
	}
	stream, err := items.Export(ctx, connect.NewRequest(&storev1alpha1.ExportRequest{
		Prefixes: prefixes, AtLeast: storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_SNAPSHOT,
	}))
	if err != nil {
		return noSnapshot(ctx, err)
	}
	defer func() { _ = stream.Close() }()
	started := false
	var ours error // what this side answered; another error of export.Read is the store's
	_, err = export.Read(stream, func(start *storev1alpha1.ExportStart) error {
		if start.GetGuarantee() != storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_SNAPSHOT {
			ours = &Refusal{Reason: ReasonStore}
		}
		started = true
		return ours
	}, func(it *storev1alpha1.StoredItem) error {
		ours = c.add(string(it.GetItem().GetKey()), it.GetItem().GetValue())
		return ours
	})
	switch {
	case err == nil:
		return nil
	case ours != nil:
		return ours
	case !started:
		return noSnapshot(ctx, err)
	}
	return storeError(ctx, err)
}

// noSnapshot reads the error of an export that sent nothing.
func noSnapshot(ctx context.Context, err error) error {
	reason, _ := refusal.Reason(err)
	if connect.CodeOf(err) == connect.CodeUnimplemented || connect.CodeOf(err) == connect.CodeFailedPrecondition && reason == "guarantee" {
		return errNoSnapshot
	}
	return storeError(ctx, err)
}

// walk gives each item under a prefix to do, in the order of the keys, page by page at linearizable reads.
func walk(ctx context.Context, items storev1alpha1connect.ItemServiceClient, prefix string, do func(*storev1alpha1.DriverItem) error) error {
	var token []byte
	last := ""
	for {
		res, err := items.Query(ctx, connect.NewRequest(&storev1alpha1.QueryRequest{
			Prefix: []byte(prefix), PageSize: pageSize, PageToken: token, Linearizable: true,
		}))
		if err != nil {
			return storeError(ctx, err)
		}
		for _, it := range res.Msg.GetItems() {
			key := string(it.GetKey())
			if key <= last || !strings.HasPrefix(key, prefix) {
				return storeError(ctx, nil)
			}
			last = key
			if err := do(it); err != nil {
				return err
			}
		}
		next := res.Msg.GetNextPageToken()
		if len(next) == 0 {
			return nil
		}
		// A token that does not rise would give the same pages for ever.
		if string(next) <= string(token) {
			return storeError(ctx, nil)
		}
		token = next
	}
}

// seen is what the first pass keeps of an item, in a temporary file: its key, its version and the SHA-256 of its value.
type seen struct {
	key     string
	version uint64
	digest  [sha256.Size]byte
}

func writeSeen(w *bufio.Writer, it *storev1alpha1.DriverItem) error {
	sum := sha256.Sum256(it.GetValue())
	// A key of the store is at most 512 bytes and no key has an end of line: the contract takes printable ASCII alone.
	_, err := fmt.Fprintf(w, "%s %d %x\n", it.GetKey(), it.GetVersion(), sum)
	if err != nil {
		return temporary(err)
	}
	return nil
}

// readSeen reads the next item of the first pass; ok is false at the end.
func readSeen(r *bufio.Reader) (s seen, ok bool, err error) {
	line, err := r.ReadString('\n')
	if errors.Is(err, io.EOF) && line == "" {
		return s, false, nil
	}
	if err != nil {
		return s, false, temporary(err)
	}
	parts := strings.Fields(line)
	if len(parts) != 3 {
		return s, false, temporary(errors.New("a line of another form"))
	}
	s.key = parts[0]
	if s.version, err = strconv.ParseUint(parts[1], 10, 64); err != nil {
		return s, false, temporary(err)
	}
	if n, err := hex.Decode(s.digest[:], []byte(parts[2])); err != nil || n != len(s.digest) {
		return s, false, temporary(errors.New("a line of another form"))
	}
	return s, true, nil
}

// twoPasses reads the wraps and marks twice. Every item of the first pass must be in the second with the same version and value; what the
// second pass finds beside them is new, and is taken. The second pass reads the wraps and then the marks, so that a mark made before a new
// generation is seen.
func (c *collector) twoPasses(ctx context.Context, items storev1alpha1connect.ItemServiceClient) error {
	if !c.o.NoChanges || len(c.o.Require) == 0 {
		return &Refusal{Reason: ReasonExport}
	}
	kinds := []string{kindWrap, kindMark}
	first := make([]*spool, len(kinds))
	found := false // the first pass read an item
	for i, kind := range kinds {
		s, err := c.spool()
		if err != nil {
			return err
		}
		first[i] = s
		if err := walk(ctx, items, c.o.KeyPrefix+kind, func(it *storev1alpha1.DriverItem) error {
			found = true
			return writeSeen(s.w, it)
		}); err != nil {
			return err
		}
	}
	// A store in the middle of an import is no backup: the marker is looked for after the first pass and after all reads. With the statement
	// that no Import and no Abort runs, an item and then no marker says that no import is under way, and none can begin while that item is
	// there, which the second pass checks. An empty first pass says nothing of the kind: an import could begin and end before the last look,
	// and the second pass would read a part of it.
	if err := noMarker(ctx, items, c.o.KeyPrefix); err != nil {
		return err
	}
	if err := noneUnder(ctx, items, c.o.KeyPrefix+kindUnderRoot, ReasonUnderRoot); err != nil {
		return err
	}
	if !found {
		if !c.o.SkipFirstForm {
			if err := noneUnder(ctx, items, c.o.KeyPrefix+kindFirstForm, ReasonFirstForm); err != nil {
				return err
			}
		}
		return &Refusal{Reason: ReasonNothing}
	}
	for i, kind := range kinds {
		r, err := first[i].rewind()
		if err != nil {
			return err
		}
		head, more, err := readSeen(r)
		if err != nil {
			return err
		}
		if err := walk(ctx, items, c.o.KeyPrefix+kind, func(it *storev1alpha1.DriverItem) error {
			key := string(it.GetKey())
			if more && head.key < key {
				return &Refusal{Reason: ReasonChanged} // deleted
			}
			if more && head.key == key {
				if head.version != it.GetVersion() || head.digest != sha256.Sum256(it.GetValue()) {
					return &Refusal{Reason: ReasonChanged}
				}
				if head, more, err = readSeen(r); err != nil {
					return err
				}
			}
			return c.add(key, it.GetValue())
		}); err != nil {
			return err
		}
		if more {
			return &Refusal{Reason: ReasonChanged}
		}
	}
	if c.o.SkipFirstForm {
		// They are counted.
		if err := walk(ctx, items, c.o.KeyPrefix+kindFirstForm, func(*storev1alpha1.DriverItem) error {
			c.report.FirstForm++
			return nil
		}); err != nil {
			return err
		}
	} else if err := noneUnder(ctx, items, c.o.KeyPrefix+kindFirstForm, ReasonFirstForm); err != nil {
		return err
	}
	// A data key under the root may have been made while the passes ran.
	if err := noneUnder(ctx, items, c.o.KeyPrefix+kindUnderRoot, ReasonUnderRoot); err != nil {
		return err
	}
	return noMarker(ctx, items, c.o.KeyPrefix)
}

// noMarker refuses where a marker is there. It asks by Query, which is all the right that the job has.
func noMarker(ctx context.Context, items storev1alpha1connect.ItemServiceClient, prefix string) error {
	res, err := items.Query(ctx, connect.NewRequest(&storev1alpha1.QueryRequest{
		Prefix: marker.Key(prefix), PageSize: 1, Linearizable: true,
	}))
	if err != nil {
		return storeError(ctx, err)
	}
	for _, it := range res.Msg.GetItems() {
		if bytes.Equal(it.GetKey(), marker.Key(prefix)) {
			return &Refusal{Reason: ReasonImporting}
		}
	}
	return nil
}

// noneUnder refuses with reason where an item is under the prefix.
func noneUnder(ctx context.Context, items storev1alpha1connect.ItemServiceClient, prefix string, reason Reason) error {
	res, err := items.Query(ctx, connect.NewRequest(&storev1alpha1.QueryRequest{Prefix: []byte(prefix), PageSize: 1, Linearizable: true}))
	if err != nil {
		return storeError(ctx, err)
	}
	if len(res.Msg.GetItems()) > 0 || len(res.Msg.GetNextPageToken()) > 0 {
		return &Refusal{Reason: reason}
	}
	return nil
}

// add takes one item under the prefix.
func (c *collector) add(key string, value []byte) error {
	if key == string(marker.Key(c.o.KeyPrefix)) {
		return &Refusal{Reason: ReasonImporting}
	}
	// A fence item of an import stands under the marker's key. With no marker it is a left-over, and no wrap.
	if strings.HasPrefix(key, string(marker.Key(c.o.KeyPrefix))+"/") {
		return nil
	}
	rest, ok := strings.CutPrefix(key, c.o.KeyPrefix)
	if !ok {
		return &Refusal{Reason: ReasonStore}
	}
	if parts, ok := strings.CutPrefix(rest, kindMark); ok {
		return c.addMark(parts, value)
	}
	if parts, ok := strings.CutPrefix(rest, kindWrap); ok {
		return c.addWrap(parts, value)
	}
	if strings.HasPrefix(rest, kindFirstForm) {
		if !c.o.SkipFirstForm {
			return &Refusal{Reason: ReasonFirstForm}
		}
		c.report.FirstForm++
		return nil
	}
	if strings.HasPrefix(rest, kindUnderRoot) {
		return &Refusal{Reason: ReasonUnderRoot}
	}
	return &Refusal{Reason: ReasonStore} // an item that was not asked for
}

// unread notes the data key of an item that cannot be read whole, when the key of the item gave one; the caller counts the item. The items
// of a data key stand together.
func (c *collector) unread(k DataKey, ok bool) {
	if ok && len(c.unreadable) < maxNamed && (len(c.unreadable) == 0 || c.unreadable[len(c.unreadable)-1] != k) {
		c.unreadable = append(c.unreadable, k)
	}
}

// whole says whether a stored value decodes into m with no field that this release does not know.
func whole(value []byte, m proto.Message) bool {
	return proto.Unmarshal(value, m) == nil && len(m.ProtoReflect().GetUnknown()) == 0
}

// parseAddress reads the scope, purpose and generation of the parts of a key, each written in one way only, as the block reads them.
func parseAddress(parts []string) (DataKey, bool) {
	var k DataKey
	scope := parts[0]
	if scope != "-" {
		if !names.Scope.MatchString(scope) {
			return k, false
		}
		k.Scope = scope
	}
	k.Purpose = parts[1]
	if len(k.Purpose) > purpose.MaxName || !names.Name.MatchString(k.Purpose) {
		return k, false
	}
	g, err := strconv.ParseUint(parts[2], 10, 32)
	if err != nil || g == 0 || strconv.FormatUint(g, 10) != parts[2] {
		return k, false
	}
	k.Generation = uint32(g)
	return k, true
}

// filePart is the scope of a line: "-" for the installation's own, as in the key.
func filePart(scope string) string {
	if scope == "" {
		return "-"
	}
	return scope
}

func (c *collector) addMark(rest string, value []byte) error {
	parts := strings.Split(rest, "/")
	var k DataKey
	ok := len(parts) == 3
	if ok {
		k, ok = parseAddress(parts)
	}
	if !ok {
		c.report.Unreadable++
		c.unread(k, false)
		return nil
	}
	// A value that does not decode is a mark, as the block reads it: its line is kept, also where items that cannot be read are left out,
	// and it is not counted among those left out.
	m := &sealv1alpha1.GenerationMark{}
	decodes := proto.Unmarshal(value, m) == nil
	if !whole(value, m) || !m.GetCompromised() {
		c.unread(k, true)
		if decodes && !m.GetCompromised() {
			c.report.Unreadable++
			return nil
		}
		c.report.MarksNotWhole++
	}
	c.report.Marks++
	if c.report.Marks > c.limits.Marks {
		return &Refusal{Reason: ReasonLimit}
	}
	return c.line(c.marks, map[string]markBody{"mark": {Scope: filePart(k.Scope), Purpose: k.Purpose, Generation: k.Generation}})
}

func (c *collector) addWrap(rest string, value []byte) error {
	parts := strings.Split(rest, "/")
	var k DataKey
	ok := len(parts) == 4
	if ok {
		k, ok = parseAddress(parts[:3])
	}
	named := ok // the key of the item gives a data key
	w := &sealv1alpha1.DataKeyWrap{}
	ok = ok && whole(value, w) && w.GetPurpose() == k.Purpose && w.GetGeneration() == k.Generation &&
		w.GetRecipient() == parts[3] && labelPattern.MatchString(parts[3]) && labelPattern.MatchString(w.GetMaker()) &&
		len(w.GetWrappedKey()) == wrappedLen
	if ok {
		_, err := wrap.ParsePublic(w.GetEphemeralPublic())
		ok = err == nil
	}
	if !ok {
		c.report.Unreadable++
		c.unread(k, named)
		return nil
	}
	for _, name := range []string{w.GetRecipient(), w.GetMaker()} {
		if c.known[name] == nil {
			return &Refusal{Reason: ReasonUnknownLabel, Keys: []DataKey{k}}
		}
		c.used[name] = true
	}
	if len(c.used) > maxKeys {
		return &Refusal{Reason: ReasonLimit}
	}
	if !c.open || k != c.current {
		c.closeKey()
		c.current, c.open = k, true
	}
	c.has[w.GetRecipient()] = true
	c.report.Wraps++
	if c.report.Wraps > c.limits.Wraps {
		return &Refusal{Reason: ReasonLimit}
	}
	return c.line(c.wraps, map[string]wrapBody{"wrap": {
		Scope: filePart(k.Scope), Purpose: k.Purpose, Generation: k.Generation, Recipient: w.GetRecipient(), Maker: w.GetMaker(),
		Ephemeral: base64.RawURLEncoding.EncodeToString(w.GetEphemeralPublic()), Wrapped: base64.RawURLEncoding.EncodeToString(w.GetWrappedKey()),
	}})
}

// closeKey notes the data key read last when a required recipient has no wrap of it.
func (c *collector) closeKey() {
	if c.open && len(c.bare) < maxNamed && slices.ContainsFunc(c.need, func(name string) bool { return !c.has[name] }) {
		c.bare = append(c.bare, c.current)
	}
	clear(c.has)
	c.open = false
}

func (c *collector) line(s *spool, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("wrapsfile: %w", err)
	}
	c.octets += uint64(len(b)) + 1
	if c.octets > c.limits.Bytes {
		return &Refusal{Reason: ReasonLimit}
	}
	if _, err := s.w.Write(append(b, '\n')); err != nil {
		return temporary(err)
	}
	return nil
}

// deliver puts the file together, has Read check it, and copies it to w.
func (c *collector) deliver(w io.Writer) (Report, error) {
	c.closeKey()
	if notWhole := c.report.Unreadable + c.report.MarksNotWhole; notWhole > 0 && !c.o.SkipUnreadable {
		return Report{}, &Refusal{Reason: ReasonUnreadable, Keys: c.unreadable, Count: notWhole}
	}
	if c.report.Wraps == 0 {
		return Report{}, &Refusal{Reason: ReasonNothing}
	}
	if len(c.bare) > 0 {
		return Report{}, &Refusal{Reason: ReasonUncovered, Keys: c.bare}
	}
	whole, err := c.spool()
	if err != nil {
		return Report{}, err
	}
	head := header{
		Format: Format, Installation: c.o.Installation, Domain: c.o.Domain, Wraps: c.report.Wraps, Marks: c.report.Marks,
		FirstForm: c.report.FirstForm, Unreadable: c.report.Unreadable,
	}
	for _, name := range slices.Sorted(maps.Keys(c.used)) {
		head.Keys = append(head.Keys, headerKey{Label: name, Public: base64.RawURLEncoding.EncodeToString(c.known[name].Bytes())})
	}
	sum := sha256.New()
	both := io.MultiWriter(whole.w, sum)
	b, err := json.Marshal(head)
	if err != nil {
		return Report{}, fmt.Errorf("wrapsfile: %w", err)
	}
	if _, err := both.Write(append(b, '\n')); err != nil {
		return Report{}, temporary(err)
	}
	for _, s := range []*spool{c.marks, c.wraps} {
		r, err := s.rewind()
		if err != nil {
			return Report{}, err
		}
		if _, err := io.Copy(both, r); err != nil {
			return Report{}, temporary(err)
		}
	}
	c.report.Sum = hex.EncodeToString(sum.Sum(nil))
	if _, err := fmt.Fprintf(whole.w, "{\"end\":\"%s\"}\n", c.report.Sum); err != nil {
		return Report{}, temporary(err)
	}
	if err := whole.w.Flush(); err != nil {
		return Report{}, temporary(err)
	}
	if _, err := Read(whole.f, Expect{
		Installation: c.o.Installation, Domain: c.o.Domain, Recipients: slices.Collect(maps.Values(c.known)),
		Sum: c.report.Sum, Limits: c.limits, AcceptFirstForm: true, AcceptUnreadable: true,
	}); err != nil {
		return Report{}, err
	}
	if _, err := whole.f.Seek(0, io.SeekStart); err != nil {
		return Report{}, temporary(err)
	}
	if _, err := io.Copy(w, whole.f); err != nil {
		return Report{}, fmt.Errorf("wrapsfile: write: %w", err)
	}
	return c.report, nil
}
