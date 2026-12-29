package keep

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"atoom.id/blob/copies"
)

// Files is what a [Keeper] reads and writes of the host's list of files, and of the marks: what is known of each file in each store.
// atoom.id/largefile/postgres is one, in the host's PostgreSQL database. It is safe for use from several goroutines and several
// processes: what must happen once is decided by [Kept.Rev]. No call holds anything while a store is asked.
//
// How a file comes to be recorded is not here: those calls take the host's transaction, so they are the implementation's own.
type Files interface {
	// Unfinished gives the files of a store that have no good copy there or that somebody asked to look at, in the order in which
	// they were recorded, after a cursor.
	Unfinished(ctx context.Context, store string, after Cursor, limit int) ([]Kept, error)
	// Due gives the good copies of a store whose time to the next reading counts from before or earlier, the earliest first.
	Due(ctx context.Context, store string, before time.Time, after Cursor, limit int) ([]Kept, error)
	// Between gives every file whose name is after after and, unless last is "", not after last, in byte order of the names: also a
	// reserved one, and one that is not in this store yet, with a zero Mark.
	Between(ctx context.Context, store, after, last string, limit int) ([]Kept, error)
	// File gives a recorded file, and the stores whose mark of it is good. [ErrNotRecorded] says there is none.
	File(ctx context.Context, name string) (f File, good []string, err error)
	// Mark gives a recorded file with its mark in a store. [ErrNotRecorded] says that there is none.
	Mark(ctx context.Context, store, name string) (Kept, error)
	// PutMark writes what was found, and takes back a [Files.Look]. It changes nothing and says false when somebody changed the mark
	// after rev was read: the finding is old.
	PutMark(ctx context.Context, store, name string, m copies.Mark, rev int64) (ok bool, err error)
	// Look asks for a reading of a copy in the next round. Of a file that has no copy there it changes nothing.
	Look(ctx context.Context, store, name string) error
	// Listing is where the listing of a store came to, and how many unknown names it met on the way.
	Listing(ctx context.Context, store string) (position string, unknown int64, err error)
	// SetListing changes both, when the position is still old.
	SetListing(ctx context.Context, store, old, position string, unknown int64) (ok bool, err error)
	// Known gives those of the names that are files, recorded or reserved.
	Known(ctx context.Context, names []string) ([]string, error)
	// Permit notes that a delete of a bad copy is about to be sent, under an id of its own. It says false when somebody changed the
	// mark after rev was read, when the copy is not bad or is gone, and while another delete may still take effect ([Kept.Wait]).
	Permit(ctx context.Context, store, name string, rev int64, id [16]byte) (ok bool, err error)
	// Answered takes the note away: the delete with that id has answered. deleted says that the copy is gone. A note that is not
	// there any more changes nothing.
	Answered(ctx context.Context, store, name string, id [16]byte, deleted bool) error
}

// MinLate is the shortest time that an implementation may take as the latest at which a delete without an answer can still take
// effect. [Keeper.Replace] gives a delete one minute; the rest is what a request may take on its way after its sender gave up.
const MinLate = 10 * time.Minute

// Cursor is a place in a list: a time, and among equal times a name. The zero one is before the first. Give that of the last one
// that came ([Kept.Cursor]) for the next page.
type Cursor struct {
	Time time.Time
	Name string
}

// Kept is a file, and what is known of it in one store.
type Kept struct {
	copies.File               // Completed is Recorded
	Recorded    time.Time     // when it was recorded; zero for a name that is only reserved
	Mark        copies.Mark   // the zero one: it is not in this store yet
	Look        bool          // somebody asked for a reading of the copy
	Rev         int64         // changes with each change of the mark
	Wait        time.Duration // how long a delete that got no answer may still take effect; 0 when there is none
	Cursor      Cursor        // of this one, in the list that it came from; zero from Mark
}

// What a call about a file answers. An implementation of [Files] wraps them, or returns them as they are.
var (
	// ErrNotRecorded says that the host has no recorded file of that name.
	ErrNotRecorded = errors.New("keep: no file of that name is recorded")
	// ErrOther says that the name stands for a file with another size or hash. A host whose names come from the content has a fault.
	ErrOther = errors.New("keep: the name is that of a file with other bytes")
	// ErrDiffers says that a store holds other bytes under the name. Nothing was changed.
	ErrDiffers = errors.New("keep: the store holds other bytes under the name")
	// ErrBusy says that others changed the mark of the copy again and again: call again later.
	ErrBusy = errors.New("keep: others are working on this copy")
	// ErrNoDelete says that the copy is bad and that the store has no delete service: it stays.
	ErrNoDelete = errors.New("keep: the copy is bad, and nothing may delete it")
)

// OtherError is [ErrOther] about several files of one call: errors.Is finds that in it.
type OtherError struct {
	// Names are the files that did not fit.
	Names []string
}

// Error says how many there are and gives no name.
func (e *OtherError) Error() string {
	return fmt.Sprintf("keep: names of %d files are those of files with other bytes: roll the transaction back", len(e.Names))
}

// Is says that this is [ErrOther].
func (e *OtherError) Is(target error) bool { return target == ErrOther }

// RecordedError is the answer to reserving a name whose file is recorded already with the same bytes.
type RecordedError struct {
	// Damaged are the stores whose copy is bad or missing. None: there is nothing to send. Else the host calls [Keeper.Replace] of
	// each with the bytes it has in its hand.
	Damaged []string
}

func (e *RecordedError) Error() string {
	if len(e.Damaged) == 0 {
		return "keep: the file is recorded already"
	}
	return "keep: the file is recorded already, and its copy is damaged in " + strings.Join(e.Damaged, ", ")
}

// WaitError says that a delete got no answer and may still take effect, so nothing is uploaded: keep the bytes, and call again after
// that time.
type WaitError struct{ For time.Duration }

func (e *WaitError) Error() string {
	return fmt.Sprintf("keep: a delete of this copy got no answer: call again in %s", e.For.Round(time.Second))
}
