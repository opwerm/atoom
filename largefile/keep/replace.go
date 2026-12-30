package keep

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"time"

	"connectrpc.com/connect"

	"atoom.id/blob/copies"
	"atoom.id/largefile"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
)

const (
	// deleteTime is the longest a delete may take, counted from before its permit.
	deleteTime = time.Minute
	// replaceTries is how often Replace starts over because others changed the mark, before it says [ErrBusy].
	replaceTries = 3
)

var errTooLate = errors.New("keep: the permit to delete came too late, and nothing was sent")

// errAgain says inside Replace that the mark was changed meanwhile.
var errAgain = errors.New("keep: again")

// Replace brings good bytes of a recorded file, which open reads from their start, into a store whose copy is bad or missing. It is
// nil when the store holds them. open is called several times.
//
// From the delete of a bad copy until the upload has ended the bytes of the caller may be the only good ones: keep them, synced,
// until Replace returns nil. A [*WaitError] says that a delete got no answer and may still take effect, so call again after that
// time. Wrong bytes are [largefile.ErrDigest], and then nothing was touched. A copy that is right is kept, and one is deleted only
// after this call read it wrong twice: what its mark said before does not count. Without a delete service a missing copy can be
// uploaded, and a bad one is [ErrNoDelete].
func (k *Keeper) Replace(ctx context.Context, name string, open func() (io.ReadCloser, error)) error {
	file, _, err := k.o.Files.File(ctx, name)
	if err == nil {
		err = proven(ctx, file, open)
	}
	for try := 0; err == nil; try++ {
		if try == replaceTries {
			err = ErrBusy
			break
		}
		if err = k.replace(ctx, file, open); !errors.Is(err, errAgain) {
			break
		}
		err = nil
	}
	if err != nil {
		return fmt.Errorf("keep: store %q: %w", k.o.Name, err)
	}
	return nil
}

// proven reads the new bytes to their end against the record.
func proven(ctx context.Context, f File, open func() (io.ReadCloser, error)) error {
	r, err := open()
	if err != nil {
		return fmt.Errorf("keep: the new bytes: %w", err)
	}
	defer func() { _ = r.Close() }()
	ok, err := right(r, f.Size, f.SHA256)
	switch {
	case err != nil:
		return fmt.Errorf("keep: the new bytes: %w", err)
	case !ok:
		return largefile.ErrDigest
	}
	return ctx.Err()
}

// replace goes once through the steps: the mark, the copy, the permit, the delete, the upload, the mark.
func (k *Keeper) replace(ctx context.Context, file File, open func() (io.ReadCloser, error)) error {
	f, err := k.mark(ctx, file.Path)
	if err != nil {
		return err
	}
	// The copy is read again, all of it, whatever the mark says.
	saidGood := !f.Mark.Put.IsZero() && !f.Mark.Bad
	found, err := k.look(ctx, f, !saidGood)
	switch {
	case err != nil:
		return err
	case found == nil:
		return errAgain // also when the copy is gone: a delete of somebody else may be on its way
	case !found.Bad:
		return nil
	case found.Missing:
		return k.put(ctx, file, open)
	}
	return k.remove(ctx, file, open)
}

// mark reads the mark, and refuses while a delete may still land.
func (k *Keeper) mark(ctx context.Context, name string) (Kept, error) {
	f, err := k.o.Files.Mark(ctx, k.o.Name, name)
	if err == nil && f.Wait > 0 {
		err = &WaitError{For: f.Wait}
	}
	return f, err
}

// remove deletes the copy that was just found bad, under a permit, and uploads the new bytes.
func (k *Keeper) remove(ctx context.Context, file File, open func() (io.ReadCloser, error)) error {
	if k.o.Delete == nil {
		return ErrNoDelete
	}
	// The permit goes with the rev of the mark as it is after the finding.
	f, err := k.mark(ctx, file.Path)
	switch {
	case err != nil:
		return err
	case !f.Mark.Bad || f.Mark.Missing:
		return errAgain
	}
	// One wrong reading is not enough to delete, and what a mark said before does not count: it may be of a copy that was there
	// before, for example when a process ended after its upload. So the copy is read a second time, after the rev of the permit
	// was taken: whatever changes the mark from here on refuses the permit.
	switch found, err := k.readAgain(ctx, f); {
	case err != nil:
		return err
	case found == nil || !found.Bad || found.Missing:
		return errAgain
	}
	var id [16]byte
	_, _ = rand.Read(id[:])
	// The deadline begins before the permit, so that a process that stalls after it sends nothing once others stopped waiting.
	// Round(0) drops the reading of the clock that stands still while a machine is suspended.
	end := k.o.Now().Round(0).Add(deleteTime)
	dctx, cancel := context.WithTimeout(ctx, deleteTime)
	defer cancel()
	ok, err := k.o.Files.Permit(ctx, k.o.Name, file.Path, f.Rev, id)
	switch {
	case err != nil:
		return err
	case !ok:
		return errAgain
	}
	// What is known of the delete is noted, also when the call was ended.
	answered := func(deleted bool) error {
		wctx, cancel := writing(ctx)
		defer cancel()
		return k.o.Files.Answered(wctx, k.o.Name, file.Path, id, deleted)
	}
	if !k.o.Now().Round(0).Before(end) {
		return errors.Join(errTooLate, answered(false))
	}
	_, err = k.o.Delete.Delete(dctx, connect.NewRequest(&largefilev1alpha1.DeleteRequest{Path: file.Path}))
	switch {
	case err == nil || largefile.Refused(err, "absent"):
		if err := answered(true); err != nil {
			return err
		}
		// A store may refuse to complete an upload that was begun before the delete, as S3 does: a new one is begun. The old
		// one is ended, as far as the store lets that.
		k.dropUpload(ctx, file.Path)
		return k.put(ctx, file, open)
	case largefile.Refused(err, "locked") || largefile.Refused(err, "rule"):
		return errors.Join(fmt.Errorf("keep: the bad copy stays: %w", err), answered(false))
	case connect.CodeOf(err) == connect.CodeUnimplemented:
		return errors.Join(ErrNoDelete, answered(false))
	}
	// No answer: the note stays.
	wctx, stop := writing(ctx)
	defer stop()
	g, merr := k.o.Files.Mark(wctx, k.o.Name, file.Path)
	return errors.Join(&WaitError{For: g.Wait}, merr)
}

// put uploads the new bytes over a copy that is missing, and marks it.
func (k *Keeper) put(ctx context.Context, file File, open func() (io.ReadCloser, error)) error {
	f, err := k.mark(ctx, file.Path)
	switch {
	case err != nil:
		return err
	case !f.Mark.Missing:
		return errAgain
	}
	// An upload in pieces runs long: the mark is asked again just before its Commit.
	how := k.sending()
	how.beforeCommit = k.notWaiting(file.Path)
	switch err := upload(ctx, k.o.Client, file, open, k.stall(), k.pace, how); {
	case errors.Is(err, errOneCreate):
		// This call may have deleted the copy, so it sends the file at once, after it has asked the mark again. There is no
		// second round: the Keeper sends such a file by one Create from now on.
		return k.put(ctx, file, open)
	case err != nil:
		return err
	}
	_ = k.tokens.SetToken(ctx, k.o.Name, file.Path, nil)
	// Due at once: it was not read. When the mark was changed meanwhile, the next round reads the copy and marks it.
	wctx, cancel := writing(ctx)
	defer cancel()
	_, err = k.o.Files.PutMark(wctx, k.o.Name, file.Path, copies.Mark{Name: file.Path, Put: k.o.Now()}, f.Rev)
	return err
}
