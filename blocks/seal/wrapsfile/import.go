package wrapsfile

// The import of a file into an empty store (blocks/seal/docs/wraps-file.md, "Import").
//
// One item, the marker, stands under the prefix from before the store is looked at until the store holds exactly what the file gives.
// Beside it stands the fence item of the run that wrote the marker last, <prefix>import/<run>: each write of the marker makes a new one and
// deletes the one before, and the removal of the marker deletes it, all in one transaction. Its name is never used again. Every other
// transaction holds the condition that the fence item of this call is there, so a later call takes an earlier one over, and a late call of
// an import that is gone writes nothing. The marker's own version would not do: it starts at 1 again when an item is made anew.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/blocks/seal/internal/marker"
	"atoom.id/blocks/seal/internal/names"
	"atoom.id/common/refusal"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
)

// markerFormat is the value of the member format of the marker.
const markerFormat = "atoom.seal.import.v1"

// ImportOptions are the options of Import.
type ImportOptions struct {
	KeyPrefix string // the block's Options.KeyPrefix; empty is its default, "seal/"
	// InstancesStopped states that every instance of the block that uses this store is stopped, and stays so until the import ends.
	// Import refuses without it: an instance that has used the store before does not look for the marker, and a release before the
	// marker never does.
	InstancesStopped bool
}

// Marker is an import that is not finished.
type Marker struct {
	File    string // the sum of the file
	Wraps   uint64 // the wraps that the import gives the store
	Marks   uint64
	Checked bool // the store was found empty, so what is under the prefix is of the import
}

// markerValue is the value of the marker item.
type markerValue struct {
	Format  string `json:"format"`
	File    string `json:"file"`
	Run     string `json:"run"` // drawn by each call that writes the marker
	Wraps   uint64 `json:"wraps"`
	Marks   uint64 `json:"marks"`
	Checked bool   `json:"checked"`
}

// StateOptions are the options of State.
type StateOptions struct {
	KeyPrefix string // the block's Options.KeyPrefix; empty is its default, "seal/"
}

// State returns the unfinished import under the prefix, nil when there is none. A marker that this release does not read is answered as
// an empty Marker. It is what a host that wants to refuse its start calls.
func State(ctx context.Context, items storev1alpha1connect.ItemServiceClient, o StateOptions) (*Marker, error) {
	im, err := newImporter(items, o.KeyPrefix)
	if err != nil {
		return nil, err
	}
	v, found, err := im.marker(ctx)
	if err != nil || !found {
		return nil, err
	}
	return &Marker{File: v.File, Wraps: v.Wraps, Marks: v.Marks, Checked: v.Checked}, nil
}

// Import writes what f gives into the store under the prefix, which must be empty, or goes on with an import of the same file that did
// not finish. Marks are written first, then wraps, the wraps of one data key in one transaction; at the end the store is compared with the
// file, and only then the marker is removed. With any error but not_empty the marker stays, once it is there: call again with the same
// file, or Abort. It opens nothing and needs no private key. Nothing is written that Read did not check, also when the file changes under
// it (the refusal sum). A refusal is a *Refusal; the report is empty with any error.
func Import(ctx context.Context, items storev1alpha1connect.ItemServiceClient, f *File, o ImportOptions) (Report, error) {
	if !o.InstancesStopped {
		return Report{}, errors.New("wrapsfile: Import: InstancesStopped is not stated")
	}
	im, err := newImporter(items, o.KeyPrefix)
	if err != nil {
		return Report{}, err
	}
	if f == nil || f.r == nil {
		return Report{}, errors.New("wrapsfile: the file is not one that Read returned")
	}
	if f.Report.Wraps == 0 {
		return Report{}, &Refusal{Reason: ReasonNothing}
	}
	if err := im.begin(ctx, f); err != nil {
		return Report{}, err
	}
	report := Report{Skipped: f.Report.Skipped, FirstForm: f.Report.FirstForm, Unreadable: f.Report.Unreadable, Sum: f.Report.Sum}
	w := &writer{im: im, report: &report}
	err = f.again(func(e entry) error {
		if !e.taken {
			return nil
		}
		return w.add(ctx, e)
	})
	if err == nil {
		err = w.end(ctx)
	}
	if err == nil {
		err = im.compare(ctx, f)
	}
	if err == nil {
		err = im.remove(ctx)
	}
	if err != nil {
		return Report{}, err
	}
	return report, nil
}

// AbortOptions are the options of Abort.
type AbortOptions struct {
	KeyPrefix string // the block's Options.KeyPrefix; empty is its default, "seal/"
}

// Abort takes back an unfinished import of the file f. Where the store was never found empty, it removes the marker only. Else it deletes
// the items that equal a line of the file, whatever f's expectations would take of it, and the marker last. Another item under the prefix
// stays, with the marker, and the answer is foreign: a person looks. With no marker there is nothing to do. The report counts what was
// deleted.
func Abort(ctx context.Context, items storev1alpha1connect.ItemServiceClient, f *File, o AbortOptions) (Report, error) {
	im, err := newImporter(items, o.KeyPrefix)
	if err != nil {
		return Report{}, err
	}
	if f == nil || f.r == nil {
		return Report{}, errors.New("wrapsfile: the file is not one that Read returned")
	}
	v, found, err := im.marker(ctx)
	if err != nil {
		return Report{}, err
	}
	report := Report{Sum: f.Report.Sum}
	switch {
	case !found:
		return report, nil
	case v.Format != markerFormat:
		return Report{}, &Refusal{Reason: ReasonImporting}
	case v.File != f.Report.Sum:
		return Report{}, &Refusal{Reason: ReasonOtherFile}
	}
	im.value = v
	if v.Checked {
		// A new fence item stops a call that is still writing.
		if err := im.replace(ctx, v); err != nil {
			return Report{}, err
		}
		if err := im.deleteLines(ctx, f, &report); err != nil {
			return Report{}, err
		}
	}
	if err := im.remove(ctx); err != nil {
		return Report{}, err
	}
	return report, nil
}

// importer holds what Import and Abort know of the store: the prefix and the marker as this call last wrote or read it. Its run names the
// fence item of the call.
type importer struct {
	items  storev1alpha1connect.ItemServiceClient
	prefix string
	value  markerValue
}

func newImporter(items storev1alpha1connect.ItemServiceClient, prefix string) (*importer, error) {
	if prefix == "" {
		prefix = defaultKeyPrefix
	}
	if !names.Prefix.MatchString(prefix) {
		return nil, errors.New("wrapsfile: KeyPrefix: printable ASCII without a space, ending with '/', at most 128 bytes")
	}
	return &importer{items: items, prefix: prefix}, nil
}

// conflict says whether a Transact was refused by a condition, so that nothing of it was applied.
func conflict(err error) bool {
	reason, ok := refusal.Reason(err)
	return ok && reason == "version" && connect.CodeOf(err) == connect.CodeAborted
}

// get reads an item at a linearizable read.
func (im *importer) get(ctx context.Context, key []byte) (*storev1alpha1.DriverItem, bool, error) {
	res, err := im.items.Get(ctx, connect.NewRequest(&storev1alpha1.ItemGetRequest{Key: key, Linearizable: true}))
	if err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			return nil, false, nil
		}
		return nil, false, storeError(ctx, err)
	}
	return res.Msg.GetItem(), true, nil
}

// marker reads the marker. A value that does not decode is answered as an empty one, whose format is not ours.
func (im *importer) marker(ctx context.Context) (v markerValue, found bool, err error) {
	it, found, err := im.get(ctx, marker.Key(im.prefix))
	if err != nil || !found {
		return v, false, err
	}
	dec := json.NewDecoder(bytes.NewReader(it.GetValue()))
	dec.DisallowUnknownFields()
	if dec.Decode(&v) != nil || v.Format != markerFormat {
		v = markerValue{}
	}
	return v, true, nil
}

// fences is what the keys of the fence items begin with.
func (im *importer) fences() string { return string(marker.Key(im.prefix)) + "/" }

// fence is the key of the fence item of a run.
func (im *importer) fence(run string) []byte { return []byte(im.fences() + run) }

// fenced is the condition of every transaction but the first write of a marker: the fence item of this call is there. It is written once
// and never written over, so its version is 1.
func (im *importer) fenced() *storev1alpha1.Condition {
	return &storev1alpha1.Condition{Key: im.fence(im.value.Run), Expect: &storev1alpha1.Condition_Version{Version: 1}}
}

// transact applies one transaction. A condition that did not hold is the refusal fenced.
func (im *importer) transact(ctx context.Context, req *storev1alpha1.TransactRequest) error {
	_, err := im.items.Transact(ctx, connect.NewRequest(req))
	switch {
	case err == nil:
		return nil
	case conflict(err):
		return &Refusal{Reason: ReasonFenced}
	}
	return storeError(ctx, err)
}

// put writes the marker with a new run and the fence item of that run, under a condition, and in the place of a fence item before.
func (im *importer) put(ctx context.Context, v markerValue, c *storev1alpha1.Condition, before ...*storev1alpha1.Delete) error {
	v.Run = rand.Text()
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	err = im.transact(ctx, &storev1alpha1.TransactRequest{
		Conditions: []*storev1alpha1.Condition{c},
		Puts:       []*storev1alpha1.Put{{Key: marker.Key(im.prefix), Value: b}, {Key: im.fence(v.Run), Value: []byte{1}}},
		Deletes:    before,
	})
	if err == nil {
		im.value = v
	}
	return err
}

// create writes the marker where there is none.
func (im *importer) create(ctx context.Context, v markerValue) error {
	return im.put(ctx, v, &storev1alpha1.Condition{Key: marker.Key(im.prefix), Expect: &storev1alpha1.Condition_Absent{Absent: true}})
}

// replace writes the marker again, if it is still as this call has it, which makes this call the one that writes.
func (im *importer) replace(ctx context.Context, v markerValue) error {
	return im.put(ctx, v, im.fenced(), &storev1alpha1.Delete{Key: im.fence(im.value.Run)})
}

// remove deletes the marker and its fence item, if they are still as this call has them.
func (im *importer) remove(ctx context.Context) error {
	c := im.fenced()
	return im.transact(ctx, &storev1alpha1.TransactRequest{
		Conditions: []*storev1alpha1.Condition{c},
		Deletes:    []*storev1alpha1.Delete{{Key: marker.Key(im.prefix)}, {Key: c.GetKey()}},
	})
}

// begin makes the marker, or takes the one of the same file over, and holds the store to be empty before anything else is written. The
// marker comes first and the look second, so that no key comes in between.
func (im *importer) begin(ctx context.Context, f *File) error {
	value := markerValue{Format: markerFormat, File: f.Report.Sum, Wraps: f.Report.Wraps, Marks: f.Report.Marks}
	err := im.create(ctx, value)
	var r *Refusal
	if errors.As(err, &r) && r.Reason == ReasonFenced {
		v, found, err := im.marker(ctx)
		switch {
		case err != nil:
			return err
		case !found:
			return r // it went between the two calls: another one is at work
		case v.Format != markerFormat:
			return &Refusal{Reason: ReasonImporting}
		case v.File != f.Report.Sum:
			return &Refusal{Reason: ReasonOtherFile}
		}
		im.value = v
	} else if err != nil {
		return err
	}
	if !im.value.Checked {
		if err := im.look(ctx); err != nil {
			return err
		}
	}
	value.Checked = true
	return im.replace(ctx, value)
}

// look holds the store to have nothing under the prefix but the marker and fence items; else it removes the marker, and the answer is
// not_empty. A fence item that is not this call's is left over from a marker that somebody removed by hand: it is deleted, so that no call
// of its run writes any more.
func (im *importer) look(ctx context.Context) error {
	own := string(im.fence(im.value.Run))
	for {
		l := &lister{im: im, fences: true}
		var left []*storev1alpha1.Delete
		for {
			it, found, err := l.next(ctx)
			if err != nil {
				return err
			}
			if !found {
				break
			}
			key := string(it.GetKey())
			if !strings.HasPrefix(key, im.fences()) {
				if err := im.remove(ctx); err != nil {
					return err
				}
				return &Refusal{Reason: ReasonNotEmpty}
			}
			if key != own && len(left) < maxBatch {
				left = append(left, &storev1alpha1.Delete{Key: it.GetKey()})
			}
		}
		if len(left) == 0 {
			return nil
		}
		if err := im.transact(ctx, &storev1alpha1.TransactRequest{Conditions: []*storev1alpha1.Condition{im.fenced()}, Deletes: left}); err != nil {
			return err
		}
	}
}

// lister gives the items under the prefix but the marker, one at a time, in the order of the keys. The fence items are the import's own and
// are left out unless fences is set. Deletes between its pages do not move it.
type lister struct {
	im     *importer
	fences bool
	page   []*storev1alpha1.DriverItem
	token  []byte
	last   string
	ended  bool
}

func (im *importer) list() *lister { return &lister{im: im} }

func (l *lister) next(ctx context.Context) (*storev1alpha1.DriverItem, bool, error) {
	for {
		for len(l.page) > 0 {
			it := l.page[0]
			l.page = l.page[1:]
			key := string(it.GetKey())
			if key <= l.last || !strings.HasPrefix(key, l.im.prefix) {
				return nil, false, storeError(ctx, nil)
			}
			l.last = key
			if !bytes.Equal(it.GetKey(), marker.Key(l.im.prefix)) && (l.fences || !strings.HasPrefix(key, l.im.fences())) {
				return it, true, nil
			}
		}
		if l.ended {
			return nil, false, nil
		}
		res, err := l.im.items.Query(ctx, connect.NewRequest(&storev1alpha1.QueryRequest{
			Prefix: []byte(l.im.prefix), PageSize: pageSize, PageToken: l.token, Linearizable: true,
		}))
		if err != nil {
			return nil, false, storeError(ctx, err)
		}
		next := res.Msg.GetNextPageToken()
		// A token that does not rise would give the same pages for ever.
		if len(next) > 0 && string(next) <= string(l.token) {
			return nil, false, storeError(ctx, nil)
		}
		l.page, l.token, l.ended = res.Msg.GetItems(), next, len(next) == 0
	}
}

// same says whether a stored value is the one of a line.
func same(stored []byte, line proto.Message) bool {
	m := line.ProtoReflect().New().Interface()
	return proto.Unmarshal(stored, m) == nil && proto.Equal(m, line)
}

// pending is a line that waits for its transaction.
type pending struct {
	entry
	key string
}

// writer gathers the lines into transactions. The wraps of one data key stay together.
type writer struct {
	im           *importer
	report       *Report
	batch, group []pending
	before       string // the last key of the transaction before this one, from where its keys are looked up
}

func (w *writer) add(ctx context.Context, e entry) error {
	if len(w.group) > 0 && (e.mark || w.group[0].mark || w.group[0].data != e.data) {
		if err := w.close(ctx); err != nil {
			return err
		}
	}
	w.group = append(w.group, pending{entry: e, key: w.im.prefix + e.rest})
	return nil
}

// close moves the group into the batch, which is written first when the group does not fit.
func (w *writer) close(ctx context.Context) error {
	if len(w.batch)+len(w.group) > maxBatch {
		if err := w.write(ctx); err != nil {
			return err
		}
	}
	w.batch = append(w.batch, w.group...)
	w.group = w.group[:0]
	return nil
}

func (w *writer) end(ctx context.Context) error {
	if err := w.close(ctx); err != nil {
		return err
	}
	return w.write(ctx)
}

// tries is how often a transaction that a condition refused is sent again while nothing in the store explains it.
const tries = 3

// write puts the batch in one transaction, each item only where there is none. Items that are there with the value of their line are left
// out and the rest is sent again.
func (w *writer) write(ctx context.Context) error {
	if len(w.batch) == 0 {
		return nil
	}
	last := w.batch[len(w.batch)-1].key
	idle := 0
	for len(w.batch) > 0 {
		req := &storev1alpha1.TransactRequest{Conditions: []*storev1alpha1.Condition{w.im.fenced()}}
		for _, p := range w.batch {
			v, err := proto.Marshal(p.value)
			if err != nil {
				return err
			}
			req.Conditions = append(req.Conditions, &storev1alpha1.Condition{Key: []byte(p.key), Expect: &storev1alpha1.Condition_Absent{Absent: true}})
			req.Puts = append(req.Puts, &storev1alpha1.Put{Key: []byte(p.key), Value: v})
		}
		_, err := w.im.items.Transact(ctx, connect.NewRequest(req))
		if err == nil {
			for _, p := range w.batch {
				if p.mark {
					w.report.Marks++
				} else {
					w.report.Wraps++
				}
			}
			break
		}
		refusedBy := err
		if !conflict(err) {
			return storeError(ctx, err)
		}
		if err := w.im.held(ctx); err != nil {
			return err
		}
		removed, err := w.drop(ctx)
		if err != nil {
			return err
		}
		if removed == 0 {
			if idle++; idle == tries {
				return storeError(ctx, refusedBy)
			}
		}
	}
	w.before, w.batch = last, w.batch[:0]
	return nil
}

// held is nil while the fence item of this call is there.
func (im *importer) held(ctx context.Context) error {
	_, found, err := im.get(ctx, im.fence(im.value.Run))
	if err != nil {
		return err
	}
	if !found {
		return &Refusal{Reason: ReasonFenced}
	}
	return nil
}

// drop takes out of the batch what the store holds as its line has it, and refuses another value. The keys of a batch stand together, so
// one Query finds them; what lies beyond its page is read by itself.
func (w *writer) drop(ctx context.Context) (int, error) {
	res, err := w.im.items.Query(ctx, connect.NewRequest(&storev1alpha1.QueryRequest{
		Prefix: []byte(w.im.prefix), PageSize: pageSize, PageToken: []byte(w.before), Linearizable: true,
	}))
	if err != nil {
		return 0, storeError(ctx, err)
	}
	found := map[string][]byte{}
	upTo := ""
	for _, it := range res.Msg.GetItems() {
		upTo = string(it.GetKey())
		found[upTo] = it.GetValue()
	}
	whole := len(res.Msg.GetNextPageToken()) == 0
	left := w.batch[:0]
	removed := 0
	for _, p := range w.batch {
		value, there := found[p.key]
		if !there && !whole && p.key > upTo {
			it, ok, err := w.im.get(ctx, []byte(p.key))
			if err != nil {
				return 0, err
			}
			value, there = it.GetValue(), ok
		}
		switch {
		case !there:
			left = append(left, p)
		case !same(value, p.value):
			return 0, &Refusal{Reason: ReasonDiffers, Line: p.line}
		default:
			removed++
			if p.mark {
				w.report.MarksThere++
			} else {
				w.report.WrapsThere++
			}
		}
	}
	w.batch = left
	return removed, nil
}

// strays gathers what the store and the file do not have in common: how many, and up to maxNamed data keys. It goes into a refusal's
// members, never into its text, so that a person who looks has where to start.
type strays struct {
	keys  []DataKey
	count uint64
}

func (s *strays) add(k DataKey, ok bool) {
	s.count++
	if ok && len(s.keys) < maxNamed && (len(s.keys) == 0 || s.keys[len(s.keys)-1] != k) {
		s.keys = append(s.keys, k)
	}
}

// item adds an item of the store, with its data key when its key is that of a wrap or a mark.
func (s *strays) item(prefix string, key []byte) {
	parts := strings.Split(strings.TrimPrefix(string(key), prefix), "/")
	var k DataKey
	ok := len(parts) >= 4 && slices.Contains([]string{kindWrap, kindMark, kindFirstForm}, parts[0]+"/")
	if ok {
		k, ok = parseAddress(parts[1:4])
	}
	s.add(k, ok)
}

func (s *strays) refusal() error {
	if s.count == 0 {
		return nil
	}
	return &Refusal{Reason: ReasonForeign, Keys: s.keys, Count: s.count}
}

// compare holds the store to exactly what the file gives: every line that is taken, with its value, and nothing else under the prefix.
func (im *importer) compare(ctx context.Context, f *File) error {
	l := im.list()
	var other strays
	it, found, err := l.next(ctx)
	if err != nil {
		return err
	}
	err = f.again(func(e entry) error {
		if !e.taken {
			return nil
		}
		key := im.prefix + e.rest
		for found && string(it.GetKey()) < key {
			other.item(im.prefix, it.GetKey())
			if it, found, err = l.next(ctx); err != nil {
				return err
			}
		}
		if !found || string(it.GetKey()) != key {
			other.add(e.data, true)
			return nil
		}
		if !same(it.GetValue(), e.value) {
			return &Refusal{Reason: ReasonDiffers, Line: e.line}
		}
		it, found, err = l.next(ctx)
		return err
	})
	if err != nil {
		return err
	}
	for found {
		other.item(im.prefix, it.GetKey())
		if it, found, err = l.next(ctx); err != nil {
			return err
		}
	}
	return other.refusal()
}

// deleteLines deletes the items that equal a line of the file, each at the version it was read at. It answers foreign when another item
// is under the prefix.
func (im *importer) deleteLines(ctx context.Context, f *File, report *Report) error {
	l := im.list()
	var other strays
	var batch []*storev1alpha1.DriverItem
	var marks, wraps uint64 // of the batch
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		req := &storev1alpha1.TransactRequest{Conditions: []*storev1alpha1.Condition{im.fenced()}}
		for _, it := range batch {
			req.Conditions = append(req.Conditions, &storev1alpha1.Condition{Key: it.GetKey(), Expect: &storev1alpha1.Condition_Version{Version: it.GetVersion()}})
			req.Deletes = append(req.Deletes, &storev1alpha1.Delete{Key: it.GetKey()})
		}
		if _, err := im.items.Transact(ctx, connect.NewRequest(req)); err != nil {
			if !conflict(err) {
				return storeError(ctx, err)
			}
			if err := im.held(ctx); err != nil {
				return err
			}
			return &Refusal{Reason: ReasonForeign} // an item changed after it was read
		}
		report.Marks += marks
		report.Wraps += wraps
		batch, marks, wraps = batch[:0], 0, 0
		return nil
	}
	it, found, err := l.next(ctx)
	if err != nil {
		return err
	}
	err = f.again(func(e entry) error {
		key := im.prefix + e.rest
		for found && string(it.GetKey()) <= key {
			switch {
			case string(it.GetKey()) == key && same(it.GetValue(), e.value):
				batch = append(batch, it)
				if e.mark {
					marks++
				} else {
					wraps++
				}
				if len(batch) == maxBatch {
					if err := flush(); err != nil {
						return err
					}
				}
			default:
				other.item(im.prefix, it.GetKey())
			}
			if it, found, err = l.next(ctx); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := flush(); err != nil {
		return err
	}
	for found {
		other.item(im.prefix, it.GetKey())
		if it, found, err = l.next(ctx); err != nil {
			return err
		}
	}
	return other.refusal()
}
