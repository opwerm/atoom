package copies_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"atoom.id/blob/copies"
)

var errDown = errors.New("the store is away")

// fake is a store in memory, and a source too. A test reaches into it between passes.
type fake struct {
	mu    sync.Mutex
	files map[string]string
	// down makes every call fail; downAfter, when positive, lets that many Creates through and then goes down.
	down      bool
	downAfter int
	// hold, when set, makes every Create wait for it to close.
	hold                         chan struct{}
	creates, opens, lists, calls int
	page                         int // the names of one page of the listing; 0 is all
	// broken, when set, says for which names Open fails.
	broken func(name string) bool
	// silent, when set, says for which names Open gives no answer until its context ends.
	silent func(name string) bool
	stale  map[string]int64 // sizes that the listing says instead of those that are there
}

// finder is a fake that says whether it holds a name, and its size, without reading it. A question counts as an open.
type finder struct{ *fake }

func (f finder) Find(_ context.Context, name string) (copies.Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opens++
	if err := f.enter(); err != nil {
		return copies.Entry{}, err
	}
	data, ok := f.files[name]
	if !ok {
		return copies.Entry{}, copies.ErrAbsent
	}
	return copies.Entry{Name: name, Size: int64(len(data))}, nil
}

func newFake(files ...string) *fake {
	f := &fake{files: map[string]string{}}
	for i := 0; i < len(files); i += 2 {
		f.files[files[i]] = files[i+1] //nolint:gosec // the tests give pairs
	}
	return f
}

func (f *fake) enter() error {
	f.calls++
	if f.down {
		return errDown
	}
	return nil
}

func (f *fake) Open(ctx context.Context, name string) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opens++
	if f.silent != nil && f.silent(name) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err := f.enter(); err != nil {
		return nil, err
	}
	if f.broken != nil && f.broken(name) {
		return nil, errDown
	}
	data, ok := f.files[name]
	if !ok {
		return nil, copies.ErrAbsent
	}
	return io.NopCloser(bytes.NewReader([]byte(data))), nil
}

func (f *fake) Create(ctx context.Context, file copies.File, r io.Reader) error {
	name := file.Name
	if f.hold != nil {
		select {
		case <-f.hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates++
	if err := f.enter(); err != nil {
		return err
	}
	if _, ok := f.files[name]; ok {
		return copies.ErrTaken
	}
	f.files[name] = string(data)
	if f.downAfter > 0 {
		if f.downAfter--; f.downAfter == 0 {
			f.down = true
		}
	}
	return nil
}

func (f *fake) List(_ context.Context, token string) ([]copies.Entry, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists++
	if err := f.enter(); err != nil {
		return nil, "", err
	}
	var page []copies.Entry
	names := slices.AppendSeq(slices.Collect(maps.Keys(f.files)), maps.Keys(f.stale))
	slices.Sort(names)
	for _, n := range slices.Compact(names) {
		if n <= token {
			continue
		}
		if f.page > 0 && len(page) == f.page {
			return page, page[len(page)-1].Name, nil
		}
		size, ok := f.stale[n]
		if !ok {
			size = int64(len(f.files[n]))
		}
		page = append(page, copies.Entry{Name: n, Size: size})
	}
	return page, "", nil
}

func (f *fake) set(name, data string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[name] = data
}

func (f *fake) remove(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.files, name)
}

func (f *fake) has() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.files)
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
	return c.t
}

var start = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

// line is a line whose files hold what the pairs say; the i-th was completed i minutes after start.
func line(name string, pairs ...string) copies.Line {
	l := copies.Line{Name: name}
	for i := 0; i < len(pairs); i += 2 {
		l.Files = append(l.Files, copies.File{
			Name: pairs[i], Size: int64(len(pairs[i+1])), SHA256: sha256.Sum256([]byte(pairs[i+1])), //nolint:gosec // pairs
			Completed: start.Add(time.Duration(i/2) * time.Minute),
		})
	}
	return l
}

// bench is a copier over a source, a store in the house and one outside.
type bench struct {
	src, home, out *fake
	state          copies.State
	clock          *clock
	c              *copies.Copier
	kept           bool // Options.StateKept
	asks           bool // the store outside is a [finder]
	idle           time.Duration

	mu     sync.Mutex
	alerts []copies.Alert
}

func newBench(t *testing.T, files ...string) *bench {
	t.Helper()
	b := &bench{src: newFake(files...), home: newFake(), out: newFake(), state: copies.NewMemoryState(), clock: &clock{t: start.Add(time.Hour)}}
	b.open(t)
	return b
}

func (b *bench) open(t *testing.T) {
	t.Helper()
	var out copies.Store = b.out
	if b.asks {
		out = finder{b.out}
	}
	c, err := copies.New(copies.Options{
		Idle:      b.idle,
		Source:    b.src,
		State:     b.state,
		StateKept: b.kept,
		Now:       b.clock.now,
		Alert: func(a copies.Alert) {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.alerts = append(b.alerts, a)
		},
		Targets: []copies.Target{
			{Name: "home", Word: copies.Home, Store: b.home, ReadBack: time.Hour},
			{Name: "out", Word: copies.Outside, Store: out, ReadBack: 24 * time.Hour},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	b.c = c
}

// heard gives the alerts since the last call, in order of store, then as they came.
func (b *bench) heard() []copies.Alert {
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.alerts
	b.alerts = nil
	slices.SortStableFunc(a, func(x, y copies.Alert) int {
		if x.Store < y.Store {
			return -1
		}
		if x.Store > y.Store {
			return 1
		}
		return 0
	})
	return a
}

func (b *bench) copy(t *testing.T, lines ...copies.Line) {
	t.Helper()
	if err := b.c.Copy(context.Background(), lines); err != nil {
		t.Fatal(err)
	}
}

func (b *bench) report(t *testing.T, lines ...copies.Line) copies.Report {
	t.Helper()
	r, err := b.c.Report(context.Background(), lines)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// words is the files of a line that have the word, as "a b".
func (b *bench) words(t *testing.T, w copies.Word, l copies.Line) string {
	t.Helper()
	r := b.report(t, l)
	s := ""
	for _, f := range l.Files {
		if r.Has(l.Name, f.Name, w) {
			if s != "" {
				s += " "
			}
			s += f.Name
		}
	}
	return s
}

func (b *bench) entry(t *testing.T, store string, l copies.Line, name string) copies.FileReport {
	t.Helper()
	for _, f := range b.report(t, l).Files {
		if f.Store == store && f.Name == name {
			return f
		}
	}
	t.Fatalf("no entry of %s in %s", name, store)
	return copies.FileReport{}
}
