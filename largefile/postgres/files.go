package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"atoom.id/blob/copies"
	"atoom.id/largefile/keep"
)

// The methods of keep.Files. Each is one statement, or one short transaction when it writes.

// scanKept reads the columns of a file with its mark, and then more. A mark that is not there, or not put, is the zero one.
func scanKept(row pgx.CollectableRow, more ...any) (keep.Kept, error) {
	var k keep.Kept
	var sum []byte
	var recorded, put, found *time.Time
	var bad, missing, look *bool
	var rev *int64
	err := row.Scan(append([]any{&k.Name, &k.Size, &sum, &recorded, &put, &found, &bad, &missing, &look, &rev, &k.Wait}, more...)...)
	if err != nil {
		return keep.Kept{}, err
	}
	copy(k.SHA256[:], sum)
	k.Recorded = timeOf(recorded)
	k.Completed = k.Recorded
	if put != nil {
		k.Mark = copies.Mark{Name: k.Name, Put: timeOf(put), Found: timeOf(found), Bad: *bad, Missing: *missing}
	}
	if rev != nil {
		k.Rev, k.Look = *rev, *look
	}
	return k, nil
}

func (d *DB) list(ctx context.Context, what string, scan func(pgx.CollectableRow) (keep.Kept, error), sql string, args ...any) ([]keep.Kept, error) {
	rows, err := d.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("postgres: %s: %w", what, err)
	}
	out, err := pgx.CollectRows(rows, scan)
	if err != nil {
		return nil, fmt.Errorf("postgres: %s: %w", what, err)
	}
	return out, nil
}

// Unfinished is [keep.Files.Unfinished].
func (d *DB) Unfinished(ctx context.Context, store string, after keep.Cursor, limit int) ([]keep.Kept, error) {
	if err := errors.Join(checkStore(store), checkLimit(limit)); err != nil {
		return nil, err
	}
	return d.list(ctx, "list the unfinished files", func(row pgx.CollectableRow) (keep.Kept, error) {
		k, err := scanKept(row)
		k.Cursor = keep.Cursor{Time: k.Recorded, Name: k.Name}
		return k, err
	}, d.sql.unfinished, store, after.Time, after.Name, limit, d.late)
}

// Due is [keep.Files.Due]. A copy that was put and never read counts from before every time: its cursor has the zero time.
func (d *DB) Due(ctx context.Context, store string, before time.Time, after keep.Cursor, limit int) ([]keep.Kept, error) {
	if err := errors.Join(checkStore(store), checkLimit(limit)); err != nil {
		return nil, err
	}
	from := pgtype.Timestamptz{Time: after.Time, Valid: true}
	if after.Time.IsZero() { // the zero time is after -infinity: it must stand for it, or those never read would never be listed
		from = pgtype.Timestamptz{InfinityModifier: pgtype.NegativeInfinity, Valid: true}
	}
	return d.list(ctx, "list the due copies", func(row pgx.CollectableRow) (keep.Kept, error) {
		var readFrom *time.Time
		k, err := scanKept(row, &readFrom)
		k.Cursor = keep.Cursor{Time: timeOf(readFrom), Name: k.Name}
		return k, err
	}, d.sql.due, store, micro(before), from, after.Name, limit, d.late)
}

// Between is [keep.Files.Between].
func (d *DB) Between(ctx context.Context, store, after, last string, limit int) ([]keep.Kept, error) {
	if err := errors.Join(checkStore(store), checkLimit(limit)); err != nil {
		return nil, err
	}
	sql, args := d.sql.between, []any{store, after, limit, d.late}
	if last != "" {
		sql, args = d.sql.betweenTo, []any{store, after, last, limit, d.late}
	}
	return d.list(ctx, "list the files of a range", func(row pgx.CollectableRow) (keep.Kept, error) {
		k, err := scanKept(row)
		k.Cursor = keep.Cursor{Name: k.Name}
		return k, err
	}, sql, args...)
}

// File is [keep.Files.File].
func (d *DB) File(ctx context.Context, name string) (keep.File, []string, error) {
	if checkName(name) != nil {
		return keep.File{}, nil, keep.ErrNotRecorded
	}
	f := keep.File{Path: name}
	var sum, pieces []byte
	var good []string
	err := d.pool.QueryRow(ctx, d.sql.file, name).Scan(&f.Size, &sum, &f.PieceBytes, &pieces, &good)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return keep.File{}, nil, keep.ErrNotRecorded
	case err != nil:
		return keep.File{}, nil, fmt.Errorf("postgres: read a file: %w", err)
	}
	copy(f.SHA256[:], sum)
	for p := range slices.Chunk(pieces, 32) {
		f.Pieces = append(f.Pieces, [32]byte(p))
	}
	return f, good, nil
}

// Mark is [keep.Files.Mark]. A recorded file that has no mark in the store yet, because [DB.AddStore] has not come to it, is
// [keep.ErrNotRecorded] too.
func (d *DB) Mark(ctx context.Context, store, name string) (keep.Kept, error) {
	if err := checkStore(store); err != nil {
		return keep.Kept{}, err
	}
	if checkName(name) != nil {
		return keep.Kept{}, keep.ErrNotRecorded
	}
	list, err := d.list(ctx, "read a mark", func(row pgx.CollectableRow) (keep.Kept, error) { return scanKept(row) },
		d.sql.mark, name, store, d.late)
	if err != nil {
		return keep.Kept{}, err
	}
	if len(list) == 0 {
		return keep.Kept{}, keep.ErrNotRecorded
	}
	return list[0], nil
}

// PutMark is [keep.Files.PutMark].
func (d *DB) PutMark(ctx context.Context, store, name string, m copies.Mark, rev int64) (bool, error) {
	if err := errors.Join(checkStore(store), checkName(name)); err != nil {
		return false, err
	}
	return d.exec(ctx, "write a mark", d.sql.putMark, name, store, orNull(m.Put), orNull(m.Found), m.Bad, m.Missing, rev, d.late)
}

// Look is [keep.Files.Look].
func (d *DB) Look(ctx context.Context, store, name string) error {
	if err := errors.Join(checkStore(store), checkName(name)); err != nil {
		return err
	}
	_, err := d.exec(ctx, "ask for a reading", d.sql.look, name, store)
	return err
}

// Listing is [keep.Files.Listing].
func (d *DB) Listing(ctx context.Context, store string) (string, int64, error) {
	if err := checkStore(store); err != nil {
		return "", 0, err
	}
	var position string
	var unknown int64
	err := d.pool.QueryRow(ctx, d.sql.listing, store).Scan(&position, &unknown)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", 0, ErrNoStore
	case err != nil:
		return "", 0, fmt.Errorf("postgres: read where the listing came to: %w", err)
	}
	return position, unknown, nil
}

// SetListing is [keep.Files.SetListing].
func (d *DB) SetListing(ctx context.Context, store, old, position string, unknown int64) (bool, error) {
	if err := checkStore(store); err != nil {
		return false, err
	}
	return d.exec(ctx, "write where the listing came to", d.sql.setListing, store, old, position, unknown)
}

// Known is [keep.Files.Known].
func (d *DB) Known(ctx context.Context, names []string) ([]string, error) {
	// A store may list a name that no file of ours can have: it is not known, and must not fail the others.
	ask := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return checkName(n) != nil })
	if len(ask) == 0 {
		return nil, nil
	}
	rows, err := d.pool.Query(ctx, d.sql.known, ask)
	if err != nil {
		return nil, fmt.Errorf("postgres: look up names: %w", err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("postgres: look up names: %w", err)
	}
	return out, nil
}

// Permit is [keep.Files.Permit].
func (d *DB) Permit(ctx context.Context, store, name string, rev int64, id [16]byte) (bool, error) {
	if err := errors.Join(checkStore(store), checkName(name)); err != nil {
		return false, err
	}
	return d.exec(ctx, "note a delete", d.sql.permit, name, store, rev, uuidOf(id), d.late)
}

// Answered is [keep.Files.Answered].
func (d *DB) Answered(ctx context.Context, store, name string, id [16]byte, deleted bool) error {
	if err := errors.Join(checkStore(store), checkName(name)); err != nil {
		return err
	}
	_, err := d.exec(ctx, "note the answer to a delete", d.sql.answered, name, store, uuidOf(id), deleted)
	return err
}

// uuidOf is the id as pgx knows it in every mode: without a prepared statement nothing tells it that a bare array is a uuid.
func uuidOf(id [16]byte) pgtype.UUID { return pgtype.UUID{Bytes: id, Valid: true} }
