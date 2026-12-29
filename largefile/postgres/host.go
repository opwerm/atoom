package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"atoom.id/largefile/keep"
)

// row is a file as the tables keep it.
type row struct {
	name       string
	size       int64
	sha256     []byte
	pieceBytes int64
	pieces     []byte // never nil: an empty one is kept, not NULL
}

func rowOf(f keep.File) (row, error) {
	if err := checkName(f.Path); err != nil {
		return row{}, err
	}
	n := int64(len(f.Pieces))
	switch {
	case f.Size < 0 || f.PieceBytes < 0:
		return row{}, errors.New("postgres: a file has no negative size or piece size")
	case n > 0 && (f.Size == 0 || f.PieceBytes == 0 || n != (f.Size-1)/f.PieceBytes+1):
		return row{}, errors.New("postgres: the size, the piece size and the number of piece hashes do not fit together")
	}
	r := row{name: f.Path, size: f.Size, sha256: bytes.Clone(f.SHA256[:]), pieceBytes: f.PieceBytes, pieces: make([]byte, 0, 32*len(f.Pieces))}
	for _, p := range f.Pieces {
		r.pieces = append(r.pieces, p[:]...)
	}
	return r, nil
}

// Reserve notes in the host's transaction that a file is about to be uploaded. The host commits it before the upload, so that an
// object is known before it is there.
//
// A name that is reserved with the same size and hash is a success. A name that is recorded with them is a [*keep.RecordedError],
// which names the stores whose copy is bad or missing. A name with another size or hash is [keep.ErrOther]. None of these errors
// aborts the transaction.
//
// A reserved name has no time limit and nothing renews it: it stays until [DB.Record] or [DB.GiveUp].
func (d *DB) Reserve(ctx context.Context, tx pgx.Tx, f keep.File) error {
	r, err := rowOf(f)
	if err != nil {
		return err
	}
	if err := host(ctx, tx); err != nil {
		return err
	}
	var name string
	err = tx.QueryRow(ctx, d.sql.reserve, r.name, r.size, r.sha256, r.pieceBytes, r.pieces).Scan(&name)
	if !errors.Is(err, pgx.ErrNoRows) {
		if err != nil {
			return fmt.Errorf("postgres: reserve: %w", err)
		}
		return nil
	}
	rows, err := tx.Query(ctx, d.sql.reserved, r.name)
	if err != nil {
		return fmt.Errorf("postgres: reserve: %w", err)
	}
	var state string
	var size int64
	var sum []byte
	var store *string
	var damaged []string
	_, err = pgx.ForEachRow(rows, []any{&state, &size, &sum, &store}, func() error {
		if store != nil {
			damaged = append(damaged, *store)
		}
		return nil
	})
	switch {
	case err != nil:
		return fmt.Errorf("postgres: reserve: %w", err)
	case state == "recorded" && size == r.size && bytes.Equal(sum, r.sha256):
		return &keep.RecordedError{Damaged: damaged}
	}
	return keep.ErrOther
}

// Record records in the host's transaction files that a store has taken: each has a mark in every store, and is put in this one. The
// host calls it after the upload, in the transaction that writes what the files belong to, as the last thing of it.
//
// A reserved name becomes a recorded one; a name that was never reserved is recorded all the same. A file that is recorded already
// with the same size and hash is a success, so a batch may be given twice. A name with another size or hash is [keep.ErrOther], and
// then the host must roll its transaction back: the other files of the batch are written in it.
func (d *DB) Record(ctx context.Context, tx pgx.Tx, store string, files ...keep.File) error {
	return d.record(ctx, tx, store, 0, files)
}

// Adopt is [DB.Record] for files that are in the store already, for example when a host begins to use the library: it asks no store.
// The marks are put and never read, and the times from which their next reading counts are spread over the last spread, so that they
// come due evenly from now until spread from now. A host gives its ReadBack time; 0 makes them due at once.
func (d *DB) Adopt(ctx context.Context, tx pgx.Tx, store string, spread time.Duration, files []keep.File) error {
	if spread < 0 {
		return errors.New("postgres: the spread is below 0")
	}
	return d.record(ctx, tx, store, spread, files)
}

func (d *DB) record(ctx context.Context, tx pgx.Tx, store string, spread time.Duration, files []keep.File) error {
	if err := checkStore(store); err != nil {
		return err
	}
	batch := make([]row, 0, len(files))
	for _, f := range files {
		r, err := rowOf(f)
		if err != nil {
			return err
		}
		batch = append(batch, r)
	}
	// One order of the locks for every caller, and one row for a name: a statement cannot write a row twice.
	slices.SortStableFunc(batch, func(a, b row) int { return strings.Compare(a.name, b.name) })
	for i := 1; i < len(batch); i++ {
		if a, b := batch[i-1], batch[i]; a.name == b.name && (a.size != b.size || !bytes.Equal(a.sha256, b.sha256)) {
			return keep.ErrOther
		}
	}
	batch = slices.CompactFunc(batch, func(a, b row) bool { return a.name == b.name })
	if len(batch) == 0 {
		return nil
	}
	if err := host(ctx, tx); err != nil {
		return err
	}
	var one int
	if err := tx.QueryRow(ctx, d.sql.gate).Scan(&one); err != nil {
		return fmt.Errorf("postgres: record: lock the gate: %w", err)
	}
	var there bool
	if err := tx.QueryRow(ctx, d.sql.hasStore, store).Scan(&there); err != nil {
		return fmt.Errorf("postgres: record: %w", err)
	}
	if !there {
		return ErrNoStore
	}
	names := make([]string, len(batch))
	sizes := make([]int64, len(batch))
	sums := make([][]byte, len(batch))
	pieceBytes := make([]int64, len(batch))
	pieces := make([][]byte, len(batch))
	for i, r := range batch {
		names[i], sizes[i], sums[i], pieceBytes[i], pieces[i] = r.name, r.size, r.sha256, r.pieceBytes, r.pieces
	}
	if _, err := tx.Exec(ctx, d.sql.record, names, sizes, sums, pieceBytes, pieces); err != nil {
		return fmt.Errorf("postgres: record: %w", err)
	}
	var same int
	if err := tx.QueryRow(ctx, d.sql.count, names, sizes, sums).Scan(&same); err != nil {
		return fmt.Errorf("postgres: record: %w", err)
	}
	if same != len(batch) {
		return keep.ErrOther
	}
	if _, err := tx.Exec(ctx, d.sql.markNew, names, store, micro(time.Now()), spread, float64(len(batch))); err != nil {
		return fmt.Errorf("postgres: record: the marks: %w", err)
	}
	return nil
}
