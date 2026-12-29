package postgres

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"hash/fnv"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// migrations are the released versions of the tables, in order: the file 000n_*.sql makes version n. A released file never changes.
//
//go:embed migrations/*.sql
var migrations embed.FS

// What Check and Migrate refuse.
var (
	// ErrOlder is a schema whose tables are older than this build's, or that has none: run [Migrate].
	ErrOlder = errors.New("postgres: the tables are older than this build's, or are not there: run Migrate")
	// ErrNewer is a schema whose tables are of a later version than this build knows.
	ErrNewer = errors.New("postgres: the tables are newer than this build knows")
	// ErrForeign is a schema that holds a table of one of our names that this library did not make, or has lost one of its own.
	ErrForeign = errors.New("postgres: the schema holds tables that do not fit the versions this library keeps")
	// ErrFsync is a server that runs with fsync off, where an acknowledged write does not survive a crash.
	ErrFsync = errors.New("postgres: the server runs with fsync off, so an acknowledged write does not survive a crash")
	// ErrStandby is a server in recovery: the library writes, and reads what it just wrote, on the primary only.
	ErrStandby = errors.New("postgres: the server is a standby (in recovery): the library needs the primary")
	// ErrEncoding is a database with another encoding than UTF-8, which would not keep the bytes of a name.
	ErrEncoding = errors.New("postgres: the database's encoding is not UTF8")
)

// ourTables are the names of the tables of the newest version.
var ourTables = []string{"versions", "gate", "stores", "files", "marks"}

var schemaName = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// checkSchemaName holds a schema name to lower-case letters, digits and '_', not starting with a digit, at most 63 bytes. The name is
// quoted in every statement all the same.
func checkSchemaName(name string) error {
	if !schemaName.MatchString(name) {
		return fmt.Errorf("postgres: the schema name %q must be 1 to 63 of a-z, 0-9 and _, not starting with a digit", name)
	}
	if strings.HasPrefix(name, "pg_") {
		return fmt.Errorf("postgres: the schema name %q starts with pg_, which PostgreSQL reserves", name)
	}
	return nil
}

func quote(name string) string { return pgx.Identifier{name}.Sanitize() }

// files gives the migrations in order.
func versionFiles() ([]string, error) {
	entries, err := migrations.ReadDir("migrations")
	if err != nil {
		return nil, fmt.Errorf("postgres: read the migrations: %w", err)
	}
	out := make([]string, 0, len(entries))
	for i, e := range entries { // ReadDir sorts by name
		if !strings.HasPrefix(e.Name(), fmt.Sprintf("%04d_", i+1)) {
			return nil, fmt.Errorf("postgres: the migration %q is out of order", e.Name())
		}
		b, err := migrations.ReadFile("migrations/" + e.Name())
		if err != nil {
			return nil, fmt.Errorf("postgres: read the migrations: %w", err)
		}
		out = append(out, string(b))
	}
	return out, nil
}

// lockID is the advisory lock of a schema's migration.
func lockID(schema string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("atoom.id/largefile/postgres\x00" + schema))
	return int64(h.Sum64()) //nolint:gosec // a lock id is any 64 bits
}

// querier is a pool or a transaction.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// versionOf reads which version the tables of a schema are: 0 when none of them is there.
func versionOf(ctx context.Context, q querier, schema string) (int, error) {
	rows, err := q.Query(ctx, `SELECT c.relname::text FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = ANY($2::text[])`, schema, ourTables)
	if err != nil {
		return 0, fmt.Errorf("postgres: look for the tables: %w", err)
	}
	there, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, fmt.Errorf("postgres: look for the tables: %w", err)
	}
	if len(there) == 0 {
		return 0, nil
	}
	var version *int
	err = q.QueryRow(ctx, `SELECT max(version) FROM `+quote(schema)+`.versions`).Scan(&version)
	var pe *pgconn.PgError
	switch {
	case errors.As(err, &pe) && (pe.Code == "42P01" || pe.Code == "42703"): // no such table, no such column
		return 0, ErrForeign
	case err != nil:
		return 0, fmt.Errorf("postgres: read the version of the tables: %w", err)
	case version == nil || *version < 1:
		return 0, ErrForeign
	}
	all, err := versionFiles()
	if err != nil {
		return 0, err
	}
	// A later version may have other tables: it is judged by its number alone.
	if *version <= len(all) && len(there) != len(ourTables) {
		return 0, ErrForeign
	}
	return *version, nil
}

// checkServer judges the settings of the server.
func checkServer(fsync string, recovery bool, encoding string) error {
	switch {
	case fsync != "on":
		return ErrFsync
	case recovery:
		return ErrStandby
	case encoding != "UTF8":
		return ErrEncoding
	}
	return nil
}

// Check says whether the server can hold the state (fsync on, not a standby, encoding UTF-8) and whether the tables of the schema are
// there and of this build's version: nil, or [ErrOlder], [ErrNewer], [ErrForeign], [ErrFsync], [ErrStandby] or [ErrEncoding].
func Check(ctx context.Context, pool *pgxpool.Pool, schema string) error {
	if err := checkSchemaName(schema); err != nil {
		return err
	}
	var fsync, encoding string
	var recovery bool
	err := pool.QueryRow(ctx, `SELECT current_setting('fsync'), pg_is_in_recovery(), current_setting('server_encoding')`).
		Scan(&fsync, &recovery, &encoding)
	if err != nil {
		return fmt.Errorf("postgres: read the server's settings: %w", err)
	}
	if err := checkServer(fsync, recovery, encoding); err != nil {
		return err
	}
	all, err := versionFiles()
	if err != nil {
		return err
	}
	version, err := versionOf(ctx, pool, schema)
	switch {
	case err != nil:
		return err
	case version < len(all):
		return ErrOlder
	case version > len(all):
		return ErrNewer
	}
	return nil
}

// Migrate brings the tables of the schema to this build's version, and makes the schema when it is not there. It does nothing when
// [Check] is content, so a role that may not create tables can start. Else it works in one transaction under an advisory lock of the
// schema's name, so that of several starts one does the work and the others find nothing to do. A crash leaves the old version whole.
// It refuses what Check refuses, but [ErrOlder].
func Migrate(ctx context.Context, pool *pgxpool.Pool, schema string) error {
	if err := Check(ctx, pool, schema); !errors.Is(err, ErrOlder) {
		return err
	}
	all, err := versionFiles()
	if err != nil {
		return err
	}
	q := quote(schema)
	err = pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, durableSQL); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockID(schema)); err != nil {
			return err
		}
		// After the lock of the name, which may wait for another migration as long as the caller lets it.
		if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '10s'`); err != nil {
			return err
		}
		var there bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $1)`, schema).Scan(&there); err != nil {
			return err
		}
		// Not CREATE SCHEMA IF NOT EXISTS: that asks for the right to create schemas also when there is nothing to create.
		if !there {
			if _, err := tx.Exec(ctx, `CREATE SCHEMA `+q); err != nil {
				return err
			}
		}
		// pg_temp last: else a temporary table of the session would be found before ours.
		if _, err := tx.Exec(ctx, `SET LOCAL search_path TO `+q+`, pg_temp`); err != nil {
			return err
		}
		version, err := versionOf(ctx, tx, schema)
		if err != nil {
			return err
		}
		for v := version + 1; v <= len(all); v++ {
			if _, err := tx.Exec(ctx, all[v-1]); err != nil {
				return fmt.Errorf("version %d: %w", v, err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO versions (version) VALUES ($1)`, v); err != nil {
				return fmt.Errorf("version %d: %w", v, err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("postgres: migrate the tables: %w", err)
	}
	return Check(ctx, pool, schema)
}

// Script is the SQL that [Migrate] runs on tables of version from (0: there are none), as one transaction, for a host that migrates
// with its own tool or another role. It is "" when from is this build's version. The host then gives the role of the library USAGE on
// the schema, SELECT on versions, and SELECT, INSERT, UPDATE and DELETE on the other four tables.
func Script(schema string, from int) (string, error) {
	if err := checkSchemaName(schema); err != nil {
		return "", err
	}
	all, err := versionFiles()
	if err != nil {
		return "", err
	}
	if from < 0 || from > len(all) {
		return "", fmt.Errorf("postgres: there is no version %d; this build knows 0 to %d", from, len(all))
	}
	if from == len(all) {
		return "", nil
	}
	q := quote(schema)
	var b strings.Builder
	fmt.Fprintf(&b, "BEGIN;\nSET LOCAL synchronous_commit = on;\nSELECT pg_advisory_xact_lock(%d);\nSET LOCAL lock_timeout = '10s';\n", lockID(schema))
	if from == 0 {
		fmt.Fprintf(&b, "CREATE SCHEMA IF NOT EXISTS %s;\n", q)
	}
	fmt.Fprintf(&b, "SET LOCAL search_path TO %s, pg_temp;\n", q)
	for v := from + 1; v <= len(all); v++ {
		fmt.Fprintf(&b, "%s\nINSERT INTO versions (version) VALUES (%d);\n", all[v-1], v)
	}
	b.WriteString("COMMIT;\n")
	return b.String(), nil
}
