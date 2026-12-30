package keep

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"atoom.id/blob/copies"
	"atoom.id/largefile"
)

const (
	// atOnce is how many files one round of [Keeper.Copy] or [Keeper.ReadBack] takes.
	atOnce = 100
	// between is how many files [Keeper.FindGone] asks the host for at once.
	between = 1000
)

// KeeperOptions are what a [Keeper] needs.
type KeeperOptions struct {
	// Name is the store's name in the host's list of files. Required.
	Name string
	// Client is the driver of the store. Required.
	Client largefile.Client
	// Delete is the delete service of the store, which only [Keeper.Replace] uses; nil when the store has none.
	Delete largefile.DeleteClient
	// From are the other stores that a missing file is copied from, nearest first.
	From []Copy
	// Word is where a file is safe when this store has it: [copies.Home] or [copies.Outside].
	Word copies.Word
	// ReadBack is how old the last reading of a copy may get before [Keeper.ReadBack] reads it again; 0 never reads it.
	ReadBack time.Duration
	// Files is the host's list of files and marks. Required.
	Files Files
	// Idle is the longest that a call about one file may go on with no byte moving; 0 is five minutes, and 30 seconds for a store
	// of From that is read. From the Commit of an upload in pieces on, the call has 1 s more for each 10 MiB of the file, since
	// the store may read all of it then.
	Idle time.Duration
	// BytesPerSecond is the largest speed of the store; 0 is none. It is one limit, as of [Limit], for everything that goes to the
	// store and comes from it: what Copy sends, what Copy, ReadBack and Replace read, and the upload of Replace. A listing and the
	// question for one name are not slowed. What [Limit] says of the driver's times holds here too.
	BytesPerSecond int64
	// Now is the clock of the dates of the marks; nil means time.Now.
	Now func() time.Time
	// Alert is told of each alert; nil drops them. It may be called from several goroutines, and does not call the Keeper's work.
	Alert func(Alert)
}

// Alert is an alert of blob/copies about a file of one store, or with a Count about the store.
type Alert struct {
	copies.Alert
	// Count is, for [copies.Unknown], how many names of the store the host does not know, found by one whole listing; else 0.
	Count int64
}

// Keeper is the work on one store: it copies what is missing, reads back, looks for what is gone, and replaces a bad copy. It starts
// no timer of its own: the host calls its methods, again and again, and pausing the store is not calling them. It is safe for use
// from several goroutines, and no call waits for the file of another. Several processes may run it for one store: [Kept.Rev] decides
// what counts. Where the next round goes on in the list is kept in memory, so after a restart it starts from the front.
type Keeper struct {
	o     KeeperOptions
	store copies.Store
	// pace is the one limit of the store's speed; nil for none.
	pace *pace

	// at guards the places of the rounds. It is never held while a store or the list is asked.
	at            sync.Mutex
	copyAt, dueAt Cursor
	// tokens are those of its own uploads in pieces.
	tokens memoryTokens
	// noPieces says that the store refused an upload in pieces by a rule ([PiecesRefused]).
	noPieces atomic.Bool
}

// writeTime is the longest that writing what is known may take. Such a write goes on after the caller has given up, so it needs an
// end of its own.
const writeTime = 10 * time.Second

// writing is ctx for such a write.
func writing(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), writeTime)
}

// work is what the copier is given of one call, and what came out of it.
type work struct {
	files   map[string]Kept // as read before the store was asked: the rev of each decides whether a finding counts
	look    bool            // a mark is given also for a file that has none, so that its copy is read
	quiet   bool            // a bad copy is known already: no alert
	dry     bool            // the finding is taken and not written
	file    File            // the record of the one file that is sent
	sources []Copy          // the stores that it may be sent from
	failed  []string        // those of them that gave wrong bytes or none
	wrote   *copies.Mark    // the last finding that was written
	old     map[string]bool // the names whose finding was old: it is dropped, with its alerts
	alerts  []copies.Alert
	unknown int64
}

func newWork(files ...Kept) *work {
	w := &work{files: map[string]Kept{}, old: map[string]bool{}}
	for _, f := range files {
		w.files[f.Name] = f
	}
	return w
}

// NewKeeper checks the options.
func NewKeeper(o KeeperOptions) (*Keeper, error) {
	switch {
	case o.Name == "" || o.Client == nil || o.Files == nil:
		return nil, errors.New("keep: a name, a client and the list of files are required")
	case o.ReadBack < 0 || o.Idle < 0:
		return nil, errors.New("keep: a negative time")
	case o.BytesPerSecond < 0:
		return nil, errors.New("keep: a negative speed")
	}
	o.From = slices.Clone(o.From)
	seen := map[string]bool{o.Name: true}
	for _, c := range o.From {
		if c.Name == "" || c.Client == nil || seen[c.Name] {
			return nil, errors.New("keep: each store to copy from has a client and a name of its own")
		}
		seen[c.Name] = true
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Alert == nil {
		o.Alert = func(Alert) {}
	}
	p := paceOf(o.BytesPerSecond)
	k := &Keeper{o: o, store: limitTo(Store(o.Client), p), pace: p}
	if _, err := k.copier(newWork()); err != nil {
		return nil, err
	}
	return k, nil
}

// copier is the copier of one call, over w. Each call has its own, with its own state, source and alerts: a copier lets one call at a
// time work on a store, and a Replace must not wait for the reading of another file. They share the store, and so its speed.
func (k *Keeper) copier(w *work) (*copies.Copier, error) {
	target, idle := k.store, k.o.Idle
	if len(w.file.Pieces) > 1 {
		// A file with pieces can go in pieces, and at its Commit no byte moves while the store reads it. The store of parted
		// ends what stands still before that after the idle time.
		target = limitTo(parted{store{k.o.Client}, k, w.file}, k.pace)
		idle = commitTime(k.stall(), w.file.Size)
	}
	c, err := copies.New(copies.Options{
		Source: source{k, w}, State: marks{k, w}, StateKept: true, Alert: w.hear, Idle: idle, Now: k.o.Now,
		Targets: []copies.Target{{Name: k.o.Name, Word: k.o.Word, Store: target, ReadBack: k.o.ReadBack}},
	})
	if err != nil {
		return nil, fmt.Errorf("keep: %w", err)
	}
	return c, nil
}

func (k *Keeper) stall() time.Duration {
	if k.o.Idle > 0 {
		return k.o.Idle
	}
	return defaultStall
}

// Copy makes one round over files that have no good copy in the store, and reads the copies that somebody asked to look at. A file
// that is missing is copied from a store of From whose mark is good. When there is none, the store is asked for the name: a copy that
// is there is read and marked, and one that is not waits for [Keeper.Replace]. So does a bad copy. When the store holds other bytes
// under the name and does not take the copy, those are read once against the record and marked, so that they come to Replace too.
//
// Each round says [copies.BadCopy] again for the bad copies that it passes, one whose delete is waited for included, and for a
// missing one that no other store gives: a process may end between writing such a finding and saying it.
//
// One round takes 100 files, and the next goes on behind them, so files that stay unfinished hold up nothing: with n of them a new
// file is reached after at most n/100+1 rounds. After the last one the rounds start from the front again.
func (k *Keeper) Copy(ctx context.Context) error {
	return k.round(ctx, &k.copyAt, func(after Cursor) ([]Kept, error) {
		return k.o.Files.Unfinished(ctx, k.o.Name, after, atOnce)
	}, k.copyOne)
}

// ReadBack reads again up to 100 copies that are due, and says of each what it found. A round goes on where the last one ended, so
// copies that cannot be read hold up nothing.
func (k *Keeper) ReadBack(ctx context.Context) error {
	if k.o.ReadBack == 0 {
		return nil
	}
	before := k.o.Now().Add(-k.o.ReadBack)
	return k.round(ctx, &k.dueAt, func(after Cursor) ([]Kept, error) {
		return k.o.Files.Due(ctx, k.o.Name, before, after, atOnce)
	}, func(ctx context.Context, f Kept) error {
		_, err := k.look(ctx, f, false)
		return err
	})
}

// round takes one page of a list behind a cursor, and moves the cursor.
func (k *Keeper) round(ctx context.Context, cursor *Cursor, list func(after Cursor) ([]Kept, error), one func(context.Context, Kept) error) error {
	k.at.Lock()
	after := *cursor
	k.at.Unlock()
	page, err := list(after)
	if err != nil {
		return fmt.Errorf("keep: store %q: %w", k.o.Name, err)
	}
	var errs []error
	for _, f := range page {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if err := one(ctx, f); err != nil {
			errs = append(errs, fmt.Errorf("keep: store %q: %w", k.o.Name, err))
		}
		after = f.Cursor
		k.at.Lock()
		*cursor = after
		k.at.Unlock()
	}
	if len(page) < atOnce {
		k.at.Lock()
		*cursor = Cursor{}
		k.at.Unlock()
	}
	return errors.Join(errs...)
}

// sayBad says again that the copy of a file is bad or gone. A process may end between writing such a finding and saying it, so,
// as in blob/copies, each round that passes one says it.
func (k *Keeper) sayBad(f Kept) {
	k.o.Alert(Alert{Alert: copies.Alert{Kind: copies.BadCopy, Store: k.o.Name, Line: f.Name, File: f.Name}})
}

func (k *Keeper) copyOne(ctx context.Context, f Kept) error {
	if f.Wait > 0 {
		if f.Mark.Bad {
			k.sayBad(f)
		}
		return nil // a delete may still land: nothing is added
	}
	if !f.Mark.Put.IsZero() && !f.Mark.Missing {
		if !f.Look {
			k.sayBad(f) // for Replace
			return nil
		}
		_, err := k.look(ctx, f, false)
		return err
	}
	file, good, err := k.o.Files.File(ctx, f.Name)
	if err != nil {
		return err
	}
	var sources []Copy
	for _, c := range k.o.From {
		if slices.Contains(good, c.Name) {
			sources = append(sources, c)
		}
	}
	if len(sources) > 0 {
		return k.send(ctx, f, file, sources)
	}
	there, err := k.there(ctx, f.Name)
	switch {
	case err != nil:
		return err
	case !there:
		if f.Mark.Missing {
			k.sayBad(f)
		}
		return nil
	}
	// Also a mark that says gone: what is there is read.
	_, err = k.look(ctx, f, false)
	return err
}

// there asks the store for one name, without reading it.
func (k *Keeper) there(ctx context.Context, name string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, k.stall())
	defer cancel()
	f, ok := k.store.(copies.Finder)
	if !ok {
		return false, errors.New("keep: the store cannot say what it holds")
	}
	_, err := f.Find(ctx, name)
	switch {
	case errors.Is(err, copies.ErrAbsent):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}

// line is the line of one file, named as the file.
func line(f Kept) copies.Line { return copies.Line{Name: f.Name, Files: []copies.File{f.File}} }

// send copies one file from another store, checked by the copier.
func (k *Keeper) send(ctx context.Context, f Kept, file File, sources []Copy) error {
	w := newWork(f)
	w.file, w.sources = file, sources
	err := k.do(w, func(c *copies.Copier) error { return c.CopyStore(ctx, k.o.Name, []copies.Line{line(f)}) })
	switch {
	case slices.ContainsFunc(w.alerts, func(a copies.Alert) bool { return a.Kind == copies.Differs }):
		// The store holds other bytes under the name. That another store has a good copy says nothing against them: they are read
		// once, against the record, and marked, so that the copy comes to Replace.
		_, lerr := k.look(ctx, f, false)
		err = errors.Join(err, lerr)
	case f.Mark.Missing && w.wrote == nil && !w.old[f.Name]:
		// Nothing was brought, and nothing else changed the mark: what was missing is still so.
		k.sayBad(f)
	}
	// A store that was marked good and did not give the file is looked at soon, so that it is not asked in every round.
	for _, store := range w.failed {
		err = errors.Join(err, k.o.Files.Look(ctx, store, f.Name))
	}
	return err
}

// look reads the copy of one file, also of one that has no mark, and writes what it finds. found is nil when the mark was changed
// meanwhile: the finding is old. No answer of the store is an error, and changes nothing.
func (k *Keeper) look(ctx context.Context, f Kept, quiet bool) (found *copies.Mark, err error) {
	w := newWork(f)
	w.look, w.quiet = true, quiet
	err = k.do(w, func(c *copies.Copier) error { return c.LookAgain(ctx, k.o.Name, line(f), f.Name) })
	return w.wrote, err
}

// readAgain reads the copy of one file as look does, and writes nothing: the rev of the mark stays as it was before.
func (k *Keeper) readAgain(ctx context.Context, f Kept) (found *copies.Mark, err error) {
	w := newWork(f)
	w.look, w.quiet, w.dry = true, true, true
	err = k.do(w, func(c *copies.Copier) error { return c.LookAgain(ctx, k.o.Name, line(f), f.Name) })
	return w.wrote, err
}

// do runs a copier over w, and tells the host of the alerts whose finding counted.
func (k *Keeper) do(w *work, run func(*copies.Copier) error) error {
	c, err := k.copier(w)
	if err != nil {
		return err
	}
	err = run(c)
	for _, a := range w.alerts {
		if !w.old[a.File] && (!w.quiet || a.Kind != copies.BadCopy) {
			k.o.Alert(Alert{Alert: a})
		}
	}
	return err
}

// hear takes the alerts of the copier. The unknown names of a listing are counted, not said one by one.
func (w *work) hear(a copies.Alert) {
	if a.Kind == copies.Unknown {
		w.unknown++
		return
	}
	w.alerts = append(w.alerts, a)
}

// marks is the copier's state: the marks of the files in the work, one line a file.
type marks struct {
	k *Keeper
	w *work
}

var _ copies.State = marks{}

func (s marks) Get(_ context.Context, _, name string) ([]copies.Mark, error) {
	f, ok := s.w.files[name]
	switch {
	case !ok:
		return nil, nil
	case !f.Mark.Put.IsZero():
		m := f.Mark
		m.Name = name
		return []copies.Mark{m}, nil
	case s.w.look:
		return []copies.Mark{{Name: name, Put: s.k.o.Now()}}, nil
	}
	return nil, nil
}

func (s marks) Put(ctx context.Context, store, name string, found []copies.Mark) error {
	w := s.w
	f, ok := w.files[name]
	if !ok || len(found) != 1 {
		return errors.New("keep: a finding about a file that was not read")
	}
	m := found[0]
	// A copy that is there again is a new one for a listing that began before.
	if f.Mark.Missing && !m.Missing {
		m.Put = s.k.o.Now()
	}
	if w.dry {
		w.wrote = &m
		return nil
	}
	wctx, cancel := writing(ctx)
	defer cancel()
	ok, err := s.k.o.Files.PutMark(wctx, store, name, m, f.Rev)
	switch {
	case err != nil:
		return err
	case !ok:
		w.old[name] = true
	default:
		w.wrote = &m
	}
	return nil
}

func (marks) Forget(context.Context, string, string) error { return nil }

// source reads the file in the work from the stores that have a good copy, nearest first, each piece checked.
type source struct {
	k *Keeper
	w *work
}

func (s source) Open(ctx context.Context, _ string) (io.ReadCloser, error) {
	w := s.w
	r := Reader{Stores: w.sources, Idle: s.k.o.Idle, Failed: func(f Failure) {
		if f.Fault != Unreachable && !slices.Contains(w.failed, f.Store) {
			w.failed = append(w.failed, f.Store)
		}
	}}
	return r.Open(ctx, w.file, 0, 0)
}

// FindGone looks for copies that are gone or have another size, without reading them: one page of the store's listing, from where
// the last call of any process ended. Names that the host does not know are counted on the way, and at the end of a listing one
// alert says how many there were; [Keeper.Unknown] names them. [copies.ErrMuchGone] says that the call stopped early: the next one
// goes on behind the copies that it found gone. One call asks [Files.Between] at most 10 times, so a page of few names over very
// many files takes several calls.
//
// A name whose question fails does not hold up the listing: the position moves, the error is returned, and the next listing asks for
// that name again. Also a call that stops because the store fails for name after name (100 failed questions, or 3 with no answer
// within the idle time) moves the position to where it came.
//
// Of processes that read one page, the one that moves the position counts it and says the alert. A listing of one page leaves the
// position where it was, so two processes can both raise the alert about unknown names.
func (k *Keeper) FindGone(ctx context.Context) error {
	at, unknown, err := k.o.Files.Listing(ctx, k.o.Name)
	if err != nil {
		return fmt.Errorf("keep: store %q: %w", k.o.Name, err)
	}
	w := newWork()
	var next string
	err = k.do(w, func(c *copies.Copier) (err error) {
		next, err = c.FindGone(ctx, k.o.Name, at, func(ctx context.Context, after, last string) ([]copies.Line, error) {
			files, err := k.o.Files.Between(ctx, k.o.Name, after, last, between)
			if err != nil {
				return nil, err
			}
			lines := make([]copies.Line, len(files))
			for i, f := range files {
				w.files[f.Name], lines[i] = f, line(f)
			}
			return lines, nil
		})
		return err
	})
	var failed error
	if err != nil {
		failed = fmt.Errorf("keep: %w", err)
		// The call came no further. An error beside a new position is about single names, and the listing moves on; at its start and
		// end both positions are "", and then what is written below says nothing that was not known.
		if at != "" && next == at {
			return failed
		}
	}
	total := unknown + w.unknown
	keep := total
	if next == "" {
		keep = 0
	}
	ok, err := k.o.Files.SetListing(ctx, k.o.Name, at, next, keep)
	if err != nil {
		return errors.Join(failed, fmt.Errorf("keep: store %q: %w", k.o.Name, err))
	}
	// Who did not move the position read a page that another one counts.
	if ok && next == "" && total > 0 {
		k.o.Alert(Alert{Alert: copies.Alert{Kind: copies.Unknown, Store: k.o.Name}, Count: total})
	}
	return failed
}

// Unknown walks the whole listing of the store and calls each with every entry that the host does not know, in the order of the
// names. Each page is asked about when it came, so what was recorded meanwhile is not among them. An error of each ends the walk.
// It changes nothing.
func (k *Keeper) Unknown(ctx context.Context, each func(copies.Entry) error) error {
	for token := ""; ; {
		lctx, cancel := context.WithTimeout(ctx, k.stall())
		page, next, err := k.store.List(lctx, token)
		cancel()
		if err != nil {
			return fmt.Errorf("keep: store %q: %w", k.o.Name, err)
		}
		names := make([]string, len(page))
		for i, e := range page {
			names[i] = e.Name
		}
		known, err := k.o.Files.Known(ctx, names)
		if err != nil {
			return fmt.Errorf("keep: store %q: %w", k.o.Name, err)
		}
		have := make(map[string]bool, len(known))
		for _, n := range known {
			have[n] = true
		}
		for _, e := range page {
			if !have[e.Name] {
				if err := each(e); err != nil {
					return err
				}
			}
		}
		switch next {
		case "":
			return nil
		case token:
			return fmt.Errorf("keep: store %q answered the same page token twice", k.o.Name)
		}
		token = next
	}
}
