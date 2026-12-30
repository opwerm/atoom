package keep_test

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"atoom.id/blob/copies"
	"atoom.id/largefile/keep"
)

// fileList is keep.Files in memory, as the SQL of the design has it: a mark has a rev that each change raises, and the clock of the
// database (now) measures late.
type fileList struct {
	mu       sync.Mutex
	now      time.Time
	late     time.Duration
	files    map[string]*listed
	marks    map[markKey]*row
	listings map[string]listing
	// on, when set, is called at the start of each call, outside the lock: an error is the answer of the call. A test waits in it
	// to stop a process there.
	on func(call string) error
	// permitted is called after a permit that was given.
	permitted func()
}

type listed struct {
	f        keep.File
	recorded time.Time // zero: reserved
}

type markKey struct{ store, name string }

type row struct {
	mark     copies.Mark
	look     bool
	rev      int64
	readFrom time.Time
	deleteID [16]byte
	deleteAt time.Time // zero: no delete without an answer
}

type listing struct {
	position string
	unknown  int64
}

func newFileList() *fileList {
	return &fileList{
		now: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), late: time.Hour,
		files: map[string]*listed{}, marks: map[markKey]*row{}, listings: map[string]listing{},
	}
}

var _ keep.Files = (*fileList)(nil)

func (l *fileList) add(d time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.now = l.now.Add(d)
}

// record makes a recorded file with a mark in each store, put in none of them.
func (l *fileList) record(f keep.File, stores ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.now = l.now.Add(time.Microsecond)
	l.files[f.Path] = &listed{f: f, recorded: l.now}
	for _, s := range stores {
		l.marks[markKey{s, f.Path}] = &row{}
	}
}

// reserve makes a name that is not recorded.
func (l *fileList) reserve(f keep.File) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.files[f.Path] = &listed{f: f}
}

// set writes a mark as it stands, as a test wants it.
func (l *fileList) set(store, name string, m copies.Mark) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.marks[markKey{store, name}]
	r.mark, r.readFrom = m, m.Found
	r.rev++
}

func (l *fileList) row(store, name string) row {
	l.mu.Lock()
	defer l.mu.Unlock()
	return *l.marks[markKey{store, name}]
}

// aDeleteTravels notes a delete that got no answer and may still land.
func (l *fileList) aDeleteTravels(store, name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.marks[markKey{store, name}]
	r.deleteID, r.deleteAt = [16]byte{1}, l.now
}

func (l *fileList) enter(call string) error {
	l.mu.Lock()
	on := l.on
	l.mu.Unlock()
	if on != nil {
		return on(call)
	}
	return nil
}

// kept is a file with its mark; the lock is held.
func (l *fileList) kept(store, name string) keep.Kept {
	f := l.files[name]
	k := keep.Kept{
		File:     copies.File{Name: name, Size: f.f.Size, SHA256: f.f.SHA256, Completed: f.recorded},
		Recorded: f.recorded,
	}
	if r := l.marks[markKey{store, name}]; r != nil {
		k.Mark, k.Look, k.Rev = r.mark, r.look, r.rev
		if !r.deleteAt.IsZero() {
			k.Wait = max(r.deleteAt.Add(l.late).Sub(l.now), 0)
		}
	}
	return k
}

func (l *fileList) page(store string, after keep.Cursor, limit int, want func(*row) bool, at func(*listed, *row) time.Time) []keep.Kept {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []keep.Kept
	for key, r := range l.marks {
		if key.store != store || !want(r) {
			continue
		}
		k := l.kept(store, key.name)
		k.Cursor = keep.Cursor{Time: at(l.files[key.name], r), Name: key.name}
		if c := k.Cursor.Time.Compare(after.Time); c > 0 || c == 0 && k.Name > after.Name {
			out = append(out, k)
		}
	}
	slices.SortFunc(out, func(a, b keep.Kept) int {
		return cmp.Or(a.Cursor.Time.Compare(b.Cursor.Time), cmp.Compare(a.Name, b.Name))
	})
	return out[:min(limit, len(out))]
}

func (l *fileList) Unfinished(_ context.Context, store string, after keep.Cursor, limit int) ([]keep.Kept, error) {
	if err := l.enter("Unfinished"); err != nil {
		return nil, err
	}
	return l.page(store, after, limit, func(r *row) bool { return r.mark.Put.IsZero() || r.mark.Bad || r.look },
		func(f *listed, _ *row) time.Time { return f.recorded }), nil
}

func (l *fileList) Due(_ context.Context, store string, before time.Time, after keep.Cursor, limit int) ([]keep.Kept, error) {
	if err := l.enter("Due"); err != nil {
		return nil, err
	}
	return l.page(store, after, limit, func(r *row) bool { return !r.mark.Put.IsZero() && !r.mark.Bad && !r.readFrom.After(before) },
		func(_ *listed, r *row) time.Time { return r.readFrom }), nil
}

func (l *fileList) Between(_ context.Context, store, after, last string, limit int) ([]keep.Kept, error) {
	if err := l.enter("Between"); err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var names []string
	for n := range l.files {
		if n > after && (last == "" || n <= last) {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	var out []keep.Kept
	for _, n := range names[:min(limit, len(names))] {
		out = append(out, l.kept(store, n))
	}
	return out, nil
}

func (l *fileList) File(_ context.Context, name string) (keep.File, []string, error) {
	if err := l.enter("File"); err != nil {
		return keep.File{}, nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.files[name]
	if f == nil || f.recorded.IsZero() {
		return keep.File{}, nil, keep.ErrNotRecorded
	}
	var good []string
	for key, r := range l.marks {
		if key.name == name && !r.mark.Put.IsZero() && !r.mark.Bad {
			good = append(good, key.store)
		}
	}
	return f.f, good, nil
}

func (l *fileList) Mark(_ context.Context, store, name string) (keep.Kept, error) {
	if err := l.enter("Mark"); err != nil {
		return keep.Kept{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if f := l.files[name]; f == nil || f.recorded.IsZero() || l.marks[markKey{store, name}] == nil {
		return keep.Kept{}, keep.ErrNotRecorded
	}
	return l.kept(store, name), nil
}

func (l *fileList) PutMark(_ context.Context, store, name string, m copies.Mark, rev int64) (bool, error) {
	if err := l.enter("PutMark"); err != nil {
		return false, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.marks[markKey{store, name}]
	if r == nil || r.rev != rev {
		return false, nil
	}
	// The checks of the table.
	if m.Missing && !m.Bad || m.Put.IsZero() && (m.Bad || !m.Found.IsZero()) {
		return false, errors.New("the mark breaks a check of the table")
	}
	r.mark, r.readFrom, r.look, r.rev = m, m.Found, false, r.rev+1
	if !r.deleteAt.IsZero() && !r.deleteAt.After(l.now.Add(-l.late)) {
		r.deleteAt, r.deleteID = time.Time{}, [16]byte{}
	}
	return true, nil
}

func (l *fileList) Look(_ context.Context, store, name string) error {
	if err := l.enter("Look"); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if r := l.marks[markKey{store, name}]; r != nil && !r.mark.Put.IsZero() && !r.mark.Missing && !r.look {
		r.look, r.rev = true, r.rev+1
	}
	return nil
}

func (l *fileList) Listing(_ context.Context, store string) (string, int64, error) {
	if err := l.enter("Listing"); err != nil {
		return "", 0, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	at := l.listings[store]
	return at.position, at.unknown, nil
}

func (l *fileList) SetListing(_ context.Context, store, old, position string, unknown int64) (bool, error) {
	if err := l.enter("SetListing"); err != nil {
		return false, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.listings[store].position != old {
		return false, nil
	}
	l.listings[store] = listing{position, unknown}
	return true, nil
}

func (l *fileList) Known(_ context.Context, names []string) ([]string, error) {
	if err := l.enter("Known"); err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, n := range names {
		if l.files[n] != nil {
			out = append(out, n)
		}
	}
	return out, nil
}

func (l *fileList) Permit(_ context.Context, store, name string, rev int64, id [16]byte) (bool, error) {
	if err := l.enter("Permit"); err != nil {
		return false, err
	}
	l.mu.Lock()
	r := l.marks[markKey{store, name}]
	ok := r != nil && r.rev == rev && r.mark.Bad && !r.mark.Missing && (r.deleteAt.IsZero() || !r.deleteAt.After(l.now.Add(-l.late)))
	if ok {
		r.deleteID, r.deleteAt, r.rev = id, l.now, r.rev+1
	}
	after := l.permitted
	l.mu.Unlock()
	if ok && after != nil {
		after()
	}
	return ok, nil
}

func (l *fileList) Answered(_ context.Context, store, name string, id [16]byte, deleted bool) error {
	if err := l.enter("Answered"); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if r := l.marks[markKey{store, name}]; r != nil && !r.deleteAt.IsZero() && r.deleteID == id {
		r.mark.Bad, r.mark.Missing = r.mark.Bad || deleted, r.mark.Missing || deleted
		r.deleteAt, r.deleteID, r.rev = time.Time{}, [16]byte{}, r.rev+1
	}
	return nil
}
