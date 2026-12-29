package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"atoom.id/largefile/keep"
)

// Reservation is a name that is reserved and not recorded.
type Reservation struct {
	Name   string
	Size   int64
	SHA256 [32]byte
	Since  time.Time // when it was reserved, or last taken over by the same bytes
}

// Cursor is the place of this one in the list of [DB.Reserved].
func (r Reservation) Cursor() keep.Cursor { return keep.Cursor{Time: r.Since, Name: r.Name} }

// Reserved lists the reserved names, the longest reserved first, after a cursor. Nothing gives one up by its age: a host or a person
// looks at this list and decides about each.
func (d *DB) Reserved(ctx context.Context, after keep.Cursor, limit int) ([]Reservation, error) {
	if err := checkLimit(limit); err != nil {
		return nil, err
	}
	rows, err := d.pool.Query(ctx, d.sql.listReserved, after.Time, after.Name, limit)
	if err != nil {
		return nil, fmt.Errorf("postgres: list the reserved names: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Reservation, error) {
		var r Reservation
		var sum []byte
		err := row.Scan(&r.Name, &r.Size, &sum, &r.Since)
		copy(r.SHA256[:], sum)
		r.Since = r.Since.UTC()
		return r, err
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: list the reserved names: %w", err)
	}
	return out, nil
}

// GiveUp frees a reserved name, and says whether it did: a name that is recorded, or not there, stays as it is. Nothing is sent to a
// store, so an upload of it that still runs can land later, as an object that nobody knows. The library never calls it itself.
func (d *DB) GiveUp(ctx context.Context, name string) (freed bool, err error) {
	if checkName(name) != nil {
		return false, nil // no such name can be reserved
	}
	return d.exec(ctx, "give up a name", d.sql.giveUp, name)
}

// addTries is how often AddStore runs one of its transactions that the server ends for another's sake.
const addTries = 5

// writeAgain is write, run again when the server ended the transaction for a deadlock or a failure of serialization: nothing of it
// stayed. A host's transaction that writes several of one batch may run against the fill in the other order.
func (d *DB) writeAgain(ctx context.Context, fn func(pgx.Tx) error) error {
	for try := 1; ; try++ {
		err := d.write(ctx, fn)
		var pe *pgconn.PgError
		if try == addTries || !errors.As(err, &pe) || pe.Code != "40P01" && pe.Code != "40001" {
			return err
		}
	}
}

// AddStore makes a store known, and gives every file that is recorded already a mark there that says "not there yet". A host calls it
// at every start for each store: for one that is there and filled it is one read. Every file that is recorded while it runs gets its
// mark too. A call that was broken off goes on where it came to. It waits for the transactions that are recording, and for them only
// as long as ctx lasts.
func (d *DB) AddStore(ctx context.Context, store string) error {
	if err := checkStore(store); err != nil {
		return err
	}
	var filled bool
	switch err := d.pool.QueryRow(ctx, d.sql.storeFilled, store).Scan(&filled); {
	case errors.Is(err, pgx.ErrNoRows):
		// From the commit of this transaction every Record makes a mark for the store, and none that did not see it is still open.
		err := d.writeAgain(ctx, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, d.sql.lockGate); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, d.sql.addStore, store)
			return err
		})
		if err != nil {
			return fmt.Errorf("postgres: add a store: %w", err)
		}
	case err != nil:
		return fmt.Errorf("postgres: add a store: %w", err)
	}
	for !filled {
		err := d.writeAgain(ctx, func(tx pgx.Tx) error {
			var after string
			if err := tx.QueryRow(ctx, d.sql.lockStore, store).Scan(&after, &filled); err != nil || filled {
				return err
			}
			var last *string
			if err := tx.QueryRow(ctx, d.sql.fill, store, after, d.batch).Scan(&last); err != nil {
				return err
			}
			if last == nil {
				filled = true
				_, err := tx.Exec(ctx, d.sql.setFilledAt, store)
				return err
			}
			_, err := tx.Exec(ctx, d.sql.setFilled, store, *last)
			return err
		})
		if err != nil {
			return fmt.Errorf("postgres: add a store: fill it: %w", err)
		}
		if !filled {
			d.filled()
		}
	}
	return nil
}

// OldestMissingIn gives when the oldest file was recorded that has no good copy in one of the stores at least; the zero time when
// each has a good copy in each. While [DB.AddStore] of a store has not ended, the older files that it did not come to are not counted.
func (d *DB) OldestMissingIn(ctx context.Context, stores ...string) (time.Time, error) {
	if len(stores) == 0 {
		return time.Time{}, errors.New("postgres: name at least one store")
	}
	stores = slices.Compact(slices.Sorted(slices.Values(stores)))
	for _, s := range stores {
		if err := checkStore(s); err != nil {
			return time.Time{}, err
		}
	}
	// A store that is not there would look like one that has everything.
	var known int
	if err := d.pool.QueryRow(ctx, d.sql.countStores, stores).Scan(&known); err != nil {
		return time.Time{}, fmt.Errorf("postgres: the oldest missing file: %w", err)
	}
	if known != len(stores) {
		return time.Time{}, ErrNoStore
	}
	var oldest time.Time
	err := d.pool.QueryRow(ctx, d.sql.oldestMissing, stores).Scan(&oldest)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return time.Time{}, nil
	case err != nil:
		return time.Time{}, fmt.Errorf("postgres: the oldest missing file: %w", err)
	}
	return oldest.UTC(), nil
}
