package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"atoom.id/largefile/keep"
)

// DefaultLate is the Late of [Options] when the host sets none: a choice, not a measurement.
const DefaultLate = time.Hour

const (
	maxName  = 1024 // octets of a file's name
	maxStore = 63   // octets of a store's name
	// fillBatch is how many files AddStore marks in one transaction.
	fillBatch = 5000
)

var (
	// ErrIsolation refuses a transaction of the host that is not READ COMMITTED. Nothing was done in it, and it can go on.
	ErrIsolation = errors.New("postgres: the transaction must be READ COMMITTED")
	// ErrNoStore says that no store of that name was added: call [DB.AddStore] at the start for each store.
	ErrNoStore = errors.New("postgres: no store of that name was added")
)

// Options are what [New] needs.
type Options struct {
	// Pool is the host's pool. Required. The host closes it.
	Pool *pgxpool.Pool
	// Schema is the PostgreSQL schema of the tables, the one that [Migrate] was given. Required.
	Schema string
	// Late is the longest time after which a delete that got no answer can still take effect; 0 is [DefaultLate], and below
	// [keep.MinLate] is refused. Every process that works on one schema gives the same value. A longer one is the safe side: it only
	// makes a damaged copy wait longer for its new bytes.
	Late time.Duration
}

// DB is the state of large files in one schema. It is a [keep.Files], and it has the calls that take the host's transaction. It keeps
// nothing in memory, so it is safe for use from several goroutines and several processes.
type DB struct {
	pool  *pgxpool.Pool
	late  time.Duration
	sql   statements
	batch int
	// filled is called after each batch of AddStore that did not end it; the tests stop a process there.
	filled func()
	// now is the host's clock, which dates the marks of new files; a test sets it ahead.
	now func() time.Time
}

var _ keep.Files = (*DB)(nil)

// New returns the state of the schema. It calls nothing: [Migrate] or [Check] come first.
func New(o Options) (*DB, error) {
	if o.Pool == nil {
		return nil, errors.New("postgres: Options.Pool is required")
	}
	if err := checkSchemaName(o.Schema); err != nil {
		return nil, err
	}
	switch {
	case o.Late == 0:
		o.Late = DefaultLate
	case o.Late < keep.MinLate:
		return nil, fmt.Errorf("postgres: Options.Late is below %s", keep.MinLate)
	}
	return &DB{pool: o.Pool, late: o.Late, sql: statementsOf(o.Schema), batch: fillBatch, filled: func() {}, now: time.Now}, nil
}

// durableSQL raises synchronous_commit for the transaction, when a commit would else be acknowledged before it is on disk.
const durableSQL = `SELECT set_config('synchronous_commit', 'on', true) WHERE current_setting('synchronous_commit') IN ('off', 'local')`

// write runs fn in a short transaction of the library's own that is durable when it is acknowledged.
func (d *DB) write(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, d.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, durableSQL); err != nil {
			return err
		}
		return fn(tx)
	})
}

// exec runs one statement in a transaction of write, and says whether it changed a row.
func (d *DB) exec(ctx context.Context, what, sql string, args ...any) (changed bool, err error) {
	err = d.write(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, sql, args...)
		changed = tag.RowsAffected() > 0
		return err
	})
	if err != nil {
		return false, fmt.Errorf("postgres: %s: %w", what, err)
	}
	return changed, nil
}

// hostSQL reads the isolation of the host's transaction, and in one that may be used raises synchronous_commit.
const hostSQL = `SELECT current_setting('transaction_isolation'),
	CASE WHEN current_setting('transaction_isolation') = 'read committed' AND current_setting('synchronous_commit') IN ('off', 'local')
		THEN set_config('synchronous_commit', 'on', true) END`

// host prepares the host's transaction for a write of the library.
func host(ctx context.Context, tx pgx.Tx) error {
	var isolation string
	var raised *string
	if err := tx.QueryRow(ctx, hostSQL).Scan(&isolation, &raised); err != nil {
		return fmt.Errorf("postgres: look at the transaction: %w", err)
	}
	if isolation != "read committed" {
		return ErrIsolation
	}
	return nil
}

// Names are checked before any SQL, so that a bad one does not abort the host's transaction with a broken constraint.

func validName(s string, most int) bool {
	return len(s) >= 1 && len(s) <= most && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func checkName(name string) error {
	if !validName(name, maxName) {
		return fmt.Errorf("postgres: a file's name is 1 to %d octets of UTF-8 with no NUL", maxName)
	}
	return nil
}

func checkStore(store string) error {
	if !validName(store, maxStore) {
		return fmt.Errorf("postgres: a store's name is 1 to %d octets of UTF-8 with no NUL", maxStore)
	}
	return nil
}

func checkLimit(limit int) error {
	if limit < 1 {
		return errors.New("postgres: the limit must be at least 1")
	}
	return nil
}

// micro cuts a time to what the database keeps, so that what is written and what is compared with it are the same.
func micro(t time.Time) time.Time { return t.Truncate(time.Microsecond) }

// orNull is NULL for the zero time.
func orNull(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = micro(t)
	return &t
}

// timeOf is the zero time for NULL.
func timeOf(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.UTC()
}

// statements are the SQL of the library, with the tables named in their schema.
type statements struct {
	reserve, reserved                        string
	gate, hasStore, record, fitting, markNew string
	listReserved, giveUp                     string
	storeFilled, lockGate, addStore          string
	lockStore, fill, setFilled, setFilledAt  string
	oldestMissing, countStores               string
	unfinished, due, between, betweenTo      string
	file, mark, putMark, look                string
	listing, setListing, known               string
	permit, answered                         string
	token, setToken                          string
}

func statementsOf(schema string) statements {
	q := func(sql string) string { return strings.ReplaceAll(sql, "$s.", quote(schema)+".") }
	// The columns of a file with its mark, for scanKept; $late is the number of the parameter that holds Options.Late.
	kept := func(late string) string {
		return `f.name, f.size, f.sha256, f.recorded_at, m.put_at, m.found_at, m.bad, m.missing, m.look, m.rev,
			GREATEST(m.delete_at + ` + late + `::interval - now(), interval '0')`
	}
	const marksFiles = ` FROM $s.marks m JOIN $s.files f ON f.name = m.name`
	// last is the number of the parameter that holds the last name of the range; "" for a range without an end. The bounds are said
	// for the marks too: a plan that joins two ordered lists would else read the marks from the first name.
	between := func(late, last, limit string) string {
		onMarks, onFiles := " AND m.name > $2", ""
		if last != "" {
			onMarks += " AND m.name <= " + last
			onFiles = " AND f.name <= " + last
		}
		return q(`SELECT ` + kept(late) + ` FROM $s.files f LEFT JOIN $s.marks m ON m.name = f.name AND m.store = $1` + onMarks + `
			WHERE f.name > $2` + onFiles + ` ORDER BY f.name LIMIT ` + limit)
	}
	return statements{
		reserve: q(`INSERT INTO $s.files (name, state, size, sha256, piece_bytes, pieces, reserved_at)
			VALUES ($1, 'reserved', $2, $3, $4, $5, clock_timestamp())
			ON CONFLICT (name) DO UPDATE SET reserved_at = EXCLUDED.reserved_at,
				piece_bytes = CASE WHEN octet_length(EXCLUDED.pieces) > 0 THEN EXCLUDED.piece_bytes ELSE files.piece_bytes END,
				pieces = CASE WHEN octet_length(EXCLUDED.pieces) > 0 THEN EXCLUDED.pieces ELSE files.pieces END
			WHERE files.state = 'reserved' AND files.size = EXCLUDED.size AND files.sha256 = EXCLUDED.sha256
			RETURNING name`),
		reserved: q(`SELECT f.state, f.size, f.sha256, m.store FROM $s.files f LEFT JOIN $s.marks m ON m.name = f.name AND m.bad
			WHERE f.name = $1 ORDER BY m.store`),

		// The lock of the gate is a statement of its own: each statement after it sees what was committed while it waited.
		gate:     q(`SELECT 1 FROM $s.gate WHERE id = 1 FOR SHARE`),
		hasStore: q(`SELECT EXISTS (SELECT 1 FROM $s.stores WHERE name = $1)`),
		record: q(`INSERT INTO $s.files (name, state, size, sha256, piece_bytes, pieces, recorded_at)
			SELECT n, 'recorded', s, h, b, p, clock_timestamp()
			FROM unnest($1::text[], $2::bigint[], $3::bytea[], $4::bigint[], $5::bytea[]) AS t(n, s, h, b, p)
			ORDER BY n COLLATE "C"
			ON CONFLICT (name) DO UPDATE SET state = 'recorded', recorded_at = EXCLUDED.recorded_at, upload_store = NULL, upload_token = NULL,
				piece_bytes = CASE WHEN octet_length(EXCLUDED.pieces) > 0 THEN EXCLUDED.piece_bytes ELSE files.piece_bytes END,
				pieces = CASE WHEN octet_length(EXCLUDED.pieces) > 0 THEN EXCLUDED.pieces ELSE files.pieces END
			WHERE files.state = 'reserved' AND files.size = EXCLUDED.size AND files.sha256 = EXCLUDED.sha256`),
		// The names of the batch that the rows stand for, with its size and hash.
		fitting: q(`SELECT t.n FROM unnest($1::text[], $2::bigint[], $3::bytea[]) AS t(n, s, h)
			JOIN $s.files f ON f.name = t.n AND f.size = t.s AND f.sha256 = t.h`),
		// $2 the store that has the files, $3 the host's clock, $4 spread (0 for Record), $5 how many files.
		markNew: q(`INSERT INTO $s.marks (name, store, recorded_at, put_at, read_from)
			SELECT f.name, s.name, f.recorded_at, CASE WHEN s.name = $2 THEN LEAST($3::timestamptz, clock_timestamp()) END,
				CASE WHEN s.name = $2 AND $4::interval > interval '0'
					THEN LEAST($3::timestamptz, clock_timestamp()) - $4::interval + $4::interval * (row_number() OVER (PARTITION BY s.name ORDER BY f.name)::float8 / $5::float8)
					ELSE '-infinity'::timestamptz END
			FROM $s.files f CROSS JOIN $s.stores s WHERE f.name = ANY($1::text[])
			ORDER BY f.name, s.name
			ON CONFLICT (name, store) DO UPDATE SET put_at = EXCLUDED.put_at, read_from = EXCLUDED.read_from, rev = marks.rev + 1
			WHERE marks.put_at IS NULL AND EXCLUDED.put_at IS NOT NULL`),

		listReserved: q(`SELECT name, size, sha256, reserved_at FROM $s.files
			WHERE state = 'reserved' AND (reserved_at, name) > ($1, $2) ORDER BY reserved_at, name LIMIT $3`),
		giveUp: q(`DELETE FROM $s.files WHERE name = $1 AND state = 'reserved'`),

		storeFilled: q(`SELECT filled_at IS NOT NULL FROM $s.stores WHERE name = $1`),
		lockGate:    q(`SELECT 1 FROM $s.gate WHERE id = 1 FOR UPDATE`),
		addStore:    q(`INSERT INTO $s.stores (name) VALUES ($1) ON CONFLICT (name) DO NOTHING`),
		// NO KEY: a new mark of this store takes a key share lock on its row, which a plain FOR UPDATE would block.
		lockStore: q(`SELECT filled_to, filled_at IS NOT NULL FROM $s.stores WHERE name = $1 FOR NO KEY UPDATE`),
		fill: q(`WITH batch AS (
				SELECT name, recorded_at FROM $s.files WHERE state = 'recorded' AND name > $2 ORDER BY name LIMIT $3
			), added AS (
				INSERT INTO $s.marks (name, store, recorded_at) SELECT name, $1, recorded_at FROM batch ORDER BY name
				ON CONFLICT (name, store) DO NOTHING
			)
			SELECT max(name) FROM batch`),
		setFilled:   q(`UPDATE $s.stores SET filled_to = $2 WHERE name = $1`),
		setFilledAt: q(`UPDATE $s.stores SET filled_at = now() WHERE name = $1`),

		// The first condition is that of the index marks_open, the second takes out the good copies that somebody asked to look at.
		oldestMissing: q(`SELECT m.recorded_at FROM unnest($1::text[]) AS s(name) CROSS JOIN LATERAL (
				SELECT recorded_at FROM $s.marks WHERE store = s.name AND (put_at IS NULL OR bad OR look) AND (put_at IS NULL OR bad)
				ORDER BY recorded_at, name LIMIT 1
			) m ORDER BY m.recorded_at LIMIT 1`),
		countStores: q(`SELECT count(*) FROM $s.stores WHERE name = ANY($1::text[])`),

		unfinished: q(`SELECT ` + kept("$5") + marksFiles + `
			WHERE m.store = $1 AND (m.put_at IS NULL OR m.bad OR m.look) AND (m.recorded_at, m.name) > ($2, $3)
			ORDER BY m.recorded_at, m.name LIMIT $4`),
		due: q(`SELECT ` + kept("$6") + `, CASE WHEN m.read_from > '-infinity' THEN m.read_from END` + marksFiles + `
			WHERE m.store = $1 AND m.put_at IS NOT NULL AND NOT m.bad AND m.read_from <= $2 AND (m.read_from, m.name) > ($3, $4)
			ORDER BY m.read_from, m.name LIMIT $5`),
		// Two statements and not one with "$4 = '' OR": a plan made for any value of it would not stop at the last name.
		between:   between("$4", "", "$3"),
		betweenTo: between("$5", "$3", "$4"),

		file: q(`SELECT f.size, f.sha256, f.piece_bytes, f.pieces,
				ARRAY(SELECT m.store FROM $s.marks m WHERE m.name = f.name AND m.put_at IS NOT NULL AND NOT m.bad ORDER BY m.store)
			FROM $s.files f WHERE f.name = $1 AND f.state = 'recorded'`),
		mark: q(`SELECT ` + kept("$3") + marksFiles + ` WHERE m.name = $1 AND m.store = $2`),
		// $8 is Options.Late. A note of a delete that is older than it is forgotten.
		// LEAST keeps a host's clock that is ahead out of the dates; it would give the other value for a NULL, so that is asked first.
		putMark: q(`UPDATE $s.marks SET put_at = CASE WHEN $3::timestamptz IS NOT NULL THEN LEAST($3::timestamptz, clock_timestamp()) END,
				found_at = CASE WHEN $4::timestamptz IS NOT NULL THEN LEAST($4::timestamptz, clock_timestamp()) END, bad = $5, missing = $6,
				read_from = CASE WHEN $4::timestamptz IS NOT NULL THEN LEAST($4::timestamptz, clock_timestamp()) ELSE '-infinity' END,
				look = false, rev = rev + 1,
				delete_id = CASE WHEN delete_at > now() - $8::interval THEN delete_id END,
				delete_at = CASE WHEN delete_at > now() - $8::interval THEN delete_at END
			WHERE name = $1 AND store = $2 AND rev = $7`),
		// rev rises here too, so that a reading that began before this call does not take the request back.
		look: q(`UPDATE $s.marks SET look = true, rev = rev + 1
			WHERE name = $1 AND store = $2 AND put_at IS NOT NULL AND NOT missing AND NOT look`),
		listing:    q(`SELECT position, unknown FROM $s.stores WHERE name = $1`),
		setListing: q(`UPDATE $s.stores SET position = $3, unknown = $4 WHERE name = $1 AND position = $2`),
		known:      q(`SELECT name FROM $s.files WHERE name = ANY($1::text[]) ORDER BY name`),
		permit: q(`UPDATE $s.marks SET delete_id = $4, delete_at = now(), rev = rev + 1
			WHERE name = $1 AND store = $2 AND rev = $3 AND bad AND NOT missing AND (delete_at IS NULL OR delete_at <= now() - $5::interval)`),
		token: q(`SELECT upload_token FROM $s.files WHERE name = $1 AND state = 'reserved' AND upload_store = $2`),
		// Taking a token away takes only that of the store.
		setToken: q(`UPDATE $s.files SET upload_store = $2, upload_token = $3
			WHERE name = $1 AND state = 'reserved' AND ($2::text IS NOT NULL OR upload_store = $4)`),
		// bad too: a reading after the permit may have found the copy good before the delete took effect.
		answered: q(`UPDATE $s.marks SET bad = bad OR $4, missing = missing OR $4, delete_id = NULL, delete_at = NULL, rev = rev + 1
			WHERE name = $1 AND store = $2 AND delete_id = $3`),
	}
}
