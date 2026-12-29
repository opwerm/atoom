// Package copies copies a log of files that never change between stores, in order, and says how safe each file is (record 0089). The
// Go module is atoom.id/blob/copies. It opens no address and starts no timer: the host calls it, and says when.
//
// The host gives the lines (a log is a line), the files of each in the order in which they were completed, with name, size and
// SHA-256, the stores with the word each makes, and the place where the state is kept. The library then:
//
//   - copies each line in order to each store ([Copier.Copy]). A file has a store's word only when every earlier file of its line
//     has it. A file that cannot be copied holds up its line in that store, and nothing else.
//   - checks the source against the size and the hash before it sends, and a copy when it reads it back.
//   - takes "it is there already" for no answer: it reads what is there, unless the store compares by itself (the receiver).
//   - reads copies back ([Copier.ReadBack]), takes a word back from a copy that is damaged or gone, and looks again when the host
//     asks ([Copier.LookAgain]).
//   - finds what is gone from a store by its listing, without reading ([Copier.FindGone]).
//   - reports the words and their dates, and the age of the oldest file that is not yet outside ([Copier.Report]).
//   - adds, and never deletes or replaces.
package copies

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"
)

// Word says where a file is safe. The first word of record 0089, "written", is the host's own: it is where the file came to be.
type Word string

// The words that stores make.
const (
	Home    Word = "home"    // on the disks in the house
	Outside Word = "outside" // in the store outside
)

// File is one file of a line, as the host knows it from the moment it was completed.
type File struct {
	Name      string    // its path, the same in the source and in every store
	Size      int64     // of the bytes as they are stored
	SHA256    [32]byte  // of those bytes
	Completed time.Time // when it was completed; the age of a file that is not yet outside counts from it
}

// Line is a log: its files in the order in which they were completed. The host gives all of them each time, and adds at the end.
type Line struct {
	Name  string // names the line in the state, the report and the alerts
	Files []File
}

// Source is where a file is read from. [Source.Open] is called for each file and each try, so a host that has a good copy in
// another store may choose it there.
type Source interface {
	// Open reads the file of that name. [ErrAbsent] says there is none.
	Open(ctx context.Context, name string) (io.ReadCloser, error)
}

// Store is a place that files are copied to. [Port] and [Receiver] are the file port; [Dir] is a directory that is only read.
type Store interface {
	Source
	// Create writes the file, the f.Size bytes of r, under f.Name, when the name is free. A store may tell its backend the size and
	// the hash before the bytes. It returns nil when it wrote, [ErrTaken] when the name holds something, [ErrThere] or [ErrDiffers]
	// when the store compared by itself, and [ErrReadOnly] when it takes nothing. A store keeps nothing of a file whose r returned
	// an error: that is how the library stops a file that changes while it is read.
	Create(ctx context.Context, f File, r io.Reader) error
	// List answers one page of the names the store holds, in byte order from page to page. token is "" for the first page, then
	// what the last page said; next is "" after the last page. A store that cannot be read returns [ErrAddOnly].
	List(ctx context.Context, token string) (page []Entry, next string, err error)
}

// Entry is one name that a store holds.
type Entry struct {
	Name string
	Size int64 // [UnknownSize] when the store does not say
}

// UnknownSize is the size of an [Entry] of a store that does not say sizes.
const UnknownSize int64 = -1

// Finder is a [Store] that can say whether it holds a name without reading it. [ErrAbsent] says it does not.
type Finder interface {
	Find(ctx context.Context, name string) (Entry, error)
}

// What a store answers. A store wraps them, or returns them as they are.
var (
	ErrAbsent   = errors.New("copies: no such file")
	ErrTaken    = errors.New("copies: the name holds a file")
	ErrThere    = errors.New("copies: the name holds these bytes already")
	ErrDiffers  = errors.New("copies: the name holds other bytes")
	ErrAddOnly  = errors.New("copies: the store takes files and cannot be read")
	ErrReadOnly = errors.New("copies: the store takes no file")
)

// ErrMuchGone is the answer of [Copier.FindGone] when so many copies are gone that it stopped early ([MuchGone]).
var ErrMuchGone = errors.New("copies: many copies are gone from the store")

// ErrNotCopied is the answer of [Copier.LookAgain] about a file that was never put in the store.
var ErrNotCopied = errors.New("copies: the file has not been put in this store")

// Target is one store of the host, and what it is for.
type Target struct {
	Name  string // names the store in the state, the report and the alerts
	Word  Word
	Store Store
	// ReadBack is how old the last reading of a copy may get before [Copier.ReadBack] reads it again; 0 never reads it. A copy that
	// was put and never read is due at once.
	ReadBack time.Duration
	// LookOnly is a store that somebody else fills, as the directory of a receiver: [Copier.Copy] looks for each file, compares it,
	// and writes nothing. A file that is not there yet ends the line's pass, with no alert.
	LookOnly bool
}

// Mark is what the state holds of one file in one store.
type Mark struct {
	Name    string    `json:"n"`
	Put     time.Time `json:"p,omitzero"` // when it was put there, or first found there
	Found   time.Time `json:"f,omitzero"` // when it was last read back and found right
	Bad     bool      `json:"b,omitzero"` // the word was taken back
	Missing bool      `json:"m,omitzero"` // the copy is gone: the next pass adds it again
}

// State keeps how far each line has come in each store: one mark for each file that was put there, in the line's order. It is safe
// for use from several goroutines. A state that is lost is found again by listing the stores and comparing; a state that is older
// than the stores costs a second look, and nothing else. [NewFileState] and [NewMemoryState] are two; a host may keep it in its
// database.
type State interface {
	// Get returns the marks of a line in a store; none is nil. The caller may change what it gets.
	Get(ctx context.Context, store, line string) ([]Mark, error)
	// Put replaces them. It does not keep the slice.
	Put(ctx context.Context, store, line string, marks []Mark) error
	// Forget removes what it holds of a line in a store; nothing is not an error.
	Forget(ctx context.Context, store, line string) error
}

// Kind is what an alert is about.
type Kind string

// The alerts.
const (
	Differs       Kind = "differs"            // a store holds other bytes under the name: the line stops there
	BadSource     Kind = "bad at the source"  // the source does not have the size and hash of the file: nothing is sent
	BadCopy       Kind = "bad in a copy"      // a copy that was right is damaged or gone: its word is taken back
	SourceMissing Kind = "source missing"     // the source has no such file
	Unknown       Kind = "unknown in a store" // a store holds a name the host does not know; it stays. Line is empty
	// MuchGone says that so many copies of a store are gone that [Copier.FindGone] stopped early. Line and File are empty.
	MuchGone Kind = "much gone from a store"
)

// Alert tells the host about one file, or with [MuchGone] about a store. It is repeated by each pass that finds the same.
type Alert struct {
	Kind              Kind
	Store, Line, File string
}

// Options are what a [Copier] needs.
type Options struct {
	// Source is where files are read from. Required when a target is not [Target.LookOnly].
	Source Source
	// Targets are the stores. At least one; their names differ.
	Targets []Target
	// State is where the marks are kept. Required.
	State State
	// StateKept says that the state is never lost, so a line without marks is new: [Copier.CopyStore] sends its files and does not
	// list the store to find them there. A name that is taken is still read and compared, so a wrong setting costs time and never a
	// wrong word. Set it only when the state is as safe as the host's list of files, as in one database that is restored as a whole.
	// Off, a line without marks has the store listed.
	StateKept bool
	// Alert is told of each alert. It may be called from several goroutines at once, and runs inside the work on a store: it does
	// not block, and does not call the Copier's work from within. nil drops them.
	Alert func(Alert)
	// Idle is the longest the work on one file in one store may go on with no byte moving; 0 is five minutes. It is not a bound on
	// the whole work, so a large file and a slow store take what they take. It also bounds one call that moves no file: a listing.
	Idle time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Copier copies lines to its stores. It is safe for use from several goroutines; the work on one store is done by one at a time.
type Copier struct {
	o      Options
	stores map[string]*store
}

type store struct {
	Target
	mu sync.Mutex
}

// New checks the options.
func New(o Options) (*Copier, error) {
	if o.State == nil {
		return nil, errors.New("copies: a state is required")
	}
	if len(o.Targets) == 0 {
		return nil, errors.New("copies: a target is required")
	}
	o.Targets = slices.Clone(o.Targets)
	c := &Copier{stores: map[string]*store{}}
	for _, t := range o.Targets {
		switch {
		case t.Name == "" || t.Store == nil:
			return nil, errors.New("copies: a target has a name and a store")
		case c.stores[t.Name] != nil:
			return nil, fmt.Errorf("copies: two targets are named %q", t.Name)
		case t.Word != Home && t.Word != Outside:
			return nil, fmt.Errorf("copies: target %q makes neither %q nor %q", t.Name, Home, Outside)
		case t.ReadBack < 0:
			return nil, fmt.Errorf("copies: target %q is read back in a negative time", t.Name)
		case !t.LookOnly && o.Source == nil:
			return nil, fmt.Errorf("copies: target %q is copied to, and there is no source", t.Name)
		}
		c.stores[t.Name] = &store{Target: t}
	}
	if o.Alert == nil {
		o.Alert = func(Alert) {}
	}
	if o.Idle <= 0 {
		o.Idle = defaultIdle
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	c.o = o
	return c, nil
}

func (c *Copier) store(name string) (*store, error) {
	s := c.stores[name]
	if s == nil {
		return nil, fmt.Errorf("copies: no target is named %q", name)
	}
	return s, nil
}
