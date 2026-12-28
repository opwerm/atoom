// Package postgres is the PostgreSQL driver of the search port (atoom.search.v1alpha1): the tables of one PostgreSQL schema, with a
// tsvector and a GIN index for the words. Everything about words, tenants and pages is in atoom.id/search/engine; this package is the
// server.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"atoom.id/search"
	"atoom.id/search/engine"
)

// DefaultSchema is the PostgreSQL schema of a search when the host names none.
const DefaultSchema = "atoom_search"

// A write goes to the server in parts of at most so many statements and about so many bytes, all in one transaction: a large request is
// not held whole.
const batchStatements, batchBytes = 1000, 8 << 20

var schemaName = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// CheckSchemaName holds a schema name to what the driver accepts: lower-case letters, digits and '_', not starting with a digit or pg_.
func CheckSchemaName(name string) error {
	if !schemaName.MatchString(name) || strings.HasPrefix(name, "pg_") {
		return errors.New("postgres: a schema name is 1 to 63 of a-z, 0-9 and _, and starts with no digit and not with pg_")
	}
	return nil
}

// Options say where the server is and what the schema holds.
type Options struct {
	Settings Settings
	// PGSchema is the PostgreSQL schema of the tables; empty is DefaultSchema. One schema is one build of one search.
	PGSchema string
	// Schema is the host's declaration, and WordLists the directory of the word lists it names; empty when it names none.
	Schema    *search.Schema
	WordLists string
	// ApproximateVectors makes an approximate index (pgvector's HNSW) for each space of vectors of at most 2,000 numbers, and asks it in
	// Nearest (the driver's page says its limits). It needs pgvector 0.8 or newer. Without it every admitted vector is compared.
	ApproximateVectors bool
	// Log gets the SQLSTATE codes of PostgreSQL's errors. Nil is slog.Default.
	Log *slog.Logger
}

// Driver is the search over one PostgreSQL schema.
type Driver struct {
	*engine.Service
	db          *database
	schema      *search.Schema
	approximate bool
	// exactUpTo is the constant of that name; a test makes it small.
	exactUpTo int
}

// Open connects and makes the tables if the schema has none. A schema of another build is refused with engine.ErrBuild and not changed.
func Open(ctx context.Context, o Options) (*Driver, error) {
	if o.PGSchema == "" {
		o.PGSchema = DefaultSchema
	}
	if err := CheckSchemaName(o.PGSchema); err != nil {
		return nil, err
	}
	w, err := engine.OpenWords(o.Schema, o.WordLists)
	if err != nil {
		return nil, err
	}
	dialect := engine.Postgres()
	db := &database{schema: o.PGSchema, tables: dialect.Tables(o.Schema)}
	if err := db.connect(ctx, o.Settings); err != nil {
		db.close()
		return nil, err
	}
	if o.ApproximateVectors && !db.vectors.iterative {
		db.close()
		return nil, errors.New("postgres: an approximate index needs the extension vector 0.8 or newer in the database")
	}
	s, err := engine.Open(ctx, engine.Options{Database: db, Dialect: dialect, Words: w, Log: o.Log, Vectors: db.vectors.schema != ""})
	if err != nil {
		db.close()
		return nil, err
	}
	d := &Driver{Service: s, db: db, schema: o.Schema, approximate: o.ApproximateVectors, exactUpTo: exactUpTo}
	if err := d.makeVectors(ctx); err != nil {
		db.close()
		return nil, err
	}
	return d, nil
}

// Close closes the connections.
func (d *Driver) Close() { d.db.close() }

type database struct {
	schema string
	// tables are those of the search, the one of the build first: the schema may hold others.
	tables         []string
	version        int
	writer, reader *pgxpool.Pool
	vectors        extension
}

func (d *database) connect(ctx context.Context, s Settings) error {
	open := func(reads bool) (*pgxpool.Pool, error) {
		c, err := s.PoolConfig()
		if err != nil {
			return nil, err
		}
		p := c.ConnConfig.RuntimeParams
		p["search_path"] = pgx.Identifier{d.schema}.Sanitize()
		if p["work_mem"] == "" {
			p["work_mem"] = "64MB" // a common word is a long list of documents
		}
		if reads {
			p["default_transaction_read_only"] = "on"
		} else {
			c.MaxConns, c.MinConns = 4, 0
		}
		// The parameters of a query are part of its plan: a scope of a million documents is not read as one of ten.
		c.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheDescribe
		return pgxpool.NewWithConfig(ctx, c)
	}
	var err error
	if d.writer, err = open(false); err != nil {
		return err
	}
	if d.reader, err = open(true); err != nil {
		return err
	}
	var encoding string
	var there bool
	if err := d.writer.QueryRow(ctx, `select current_setting('server_encoding'), current_setting('server_version_num')::int, exists (select from pg_namespace where nspname = $1)`, d.schema).
		Scan(&encoding, &d.version, &there); err != nil {
		return fmt.Errorf("postgres: reach the server: %w", err)
	}
	if encoding != "UTF8" {
		return errors.New("postgres: the database is not encoded in UTF8")
	}
	if d.version < 140000 {
		return errors.New("postgres: PostgreSQL 14 or newer is needed")
	}
	if d.vectors, err = findVectors(ctx, d.writer); err != nil {
		return fmt.Errorf("postgres: look for the extension vector: %w", err)
	}
	if !there {
		if _, err := d.writer.Exec(ctx, `create schema if not exists `+pgx.Identifier{d.schema}.Sanitize()); err != nil {
			return fmt.Errorf("postgres: make the schema: %w", err)
		}
	}
	return nil
}

func (d *database) close() {
	for _, p := range []*pgxpool.Pool{d.reader, d.writer} {
		if p != nil {
			p.Close()
		}
	}
}

// numbered turns the question marks of a statement into $1, $2, ... No statement of the engine has one in a text of its own.
func numbered(q string) string {
	var b strings.Builder
	n := 0
	for {
		at := strings.IndexByte(q, '?')
		if at < 0 {
			b.WriteString(q)
			return b.String()
		}
		n++
		b.WriteString(q[:at])
		b.WriteString("$" + strconv.Itoa(n))
		q = q[at+1:]
	}
}

// Write implements engine.Database.
func (d *database) Write(ctx context.Context, statements iter.Seq2[engine.Statement, error]) ([]int64, error) {
	var counts []int64
	err := pgx.BeginFunc(ctx, d.writer, func(tx pgx.Tx) error {
		batch, held := &pgx.Batch{}, 0 // held: the bytes of the texts of the batch
		send := func() error {
			if batch.Len() == 0 {
				return nil
			}
			r := tx.SendBatch(ctx, batch)
			for range batch.Len() {
				t, err := r.Exec()
				if err != nil {
					return errors.Join(err, r.Close())
				}
				counts = append(counts, t.RowsAffected())
			}
			batch, held = &pgx.Batch{}, 0
			return r.Close()
		}
		for s, err := range statements {
			if err != nil {
				return err
			}
			if len(s.Args) > 0 && !s.Must {
				batch.Queue(numbered(s.SQL), s.Args...)
				for _, a := range s.Args {
					if t, ok := a.(string); ok {
						held += len(t)
					}
				}
				if batch.Len() >= batchStatements || held >= batchBytes {
					if err := send(); err != nil {
						return err
					}
				}
				continue
			}
			// One that others depend on, or that makes a table, goes alone.
			if err := send(); err != nil {
				return err
			}
			args := s.Args
			if len(args) == 0 {
				args = []any{pgx.QueryExecModeExec}
			}
			t, err := tx.Exec(ctx, numbered(s.SQL), args...)
			if err != nil {
				return err
			}
			if s.Must && t.RowsAffected() == 0 {
				return engine.ErrNoRow
			}
			counts = append(counts, t.RowsAffected())
		}
		return send()
	})
	return counts, err
}

// Read implements engine.Database.
func (d *database) Read(ctx context.Context, q engine.Statement) ([][]any, error) {
	values := func(row pgx.CollectableRow) ([]any, error) { return row.Values() }
	if !q.Ordered {
		r, err := d.reader.Query(ctx, numbered(q.SQL), q.Args...)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(r, values)
	}
	// Both go in one message and are one transaction, and the setting ends with it.
	b := &pgx.Batch{}
	b.Queue(`select set_config('enable_sort', 'off', true)`)
	b.Queue(numbered(q.SQL), q.Args...)
	res := d.reader.SendBatch(ctx, b)
	if _, err := res.Exec(); err != nil {
		_ = res.Close()
		return nil, err
	}
	r, err := res.Query()
	if err != nil {
		_ = res.Close()
		return nil, err
	}
	out, err := pgx.CollectRows(r, values)
	return out, errors.Join(err, res.Close())
}

// Code implements engine.Database.
func (*database) Code(err error) string {
	var e *pgconn.PgError
	if errors.As(err, &e) {
		return "SQLSTATE " + e.Code
	}
	return fmt.Sprintf("%T", err)
}

// The tries of one table in an Erase, and what a rewrite waits for a lock.
const (
	eraseTries = 60
	lockWait   = "10s"
)

// errKept is a table that was written again while an older transaction could still see removed rows, which it therefore holds.
var errKept = errors.New("postgres: an older transaction holds removed rows")

// Erase implements engine.Database (docs/erase.md). VACUUM and REINDEX do not do it: they free the space of a row and leave its bytes in the
// page. The tables are written again.
func (d *database) Erase(ctx context.Context) error {
	c, err := d.writer.Acquire(ctx)
	if err != nil {
		return err
	}
	defer c.Release()
	for _, q := range []string{`set lock_timeout = '` + lockWait + `'`, `select pg_advisory_lock(hashtextextended('atoom search erase ' || current_schema(), 0))`} {
		if _, err := c.Exec(ctx, q, pgx.QueryExecModeExec); err != nil {
			return err
		}
	}
	defer func() {
		// A connection that keeps the lock or the setting is not given back.
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := c.Exec(clean, `reset lock_timeout; select pg_advisory_unlock_all()`, pgx.QueryExecModeSimpleProtocol); err != nil {
			_ = c.Conn().Close(clean)
		}
	}()
	// What was removed before now was removed by a transaction with a lower number than this one.
	var now uint32
	if err := c.QueryRow(ctx, `select pg_current_xact_id()::xid`).Scan(&now); err != nil {
		return err
	}
	for _, table := range d.tables { // build is first: it has one row, and shows at no cost whether an older transaction is in the way
		if err := d.rewrite(ctx, c.Conn(), table, now); err != nil {
			return err
		}
	}
	return nil
}

func (d *database) rewrite(ctx context.Context, c *pgx.Conn, table string, now uint32) error {
	name := pgx.Identifier{d.schema, table}.Sanitize()
	run := func(q string) error {
		_, err := c.Exec(ctx, q, pgx.QueryExecModeSimpleProtocol)
		return err
	}
	concurrently := d.version >= 190000
	var err error
	for range eraseTries {
		if concurrently {
			// It copies the rows that are there and never one that was removed, whoever still sees it, while queries and writes go on.
			if err = run(`repack (concurrently) ` + name); err == nil {
				return nil
			}
			// A server without a free replication slot, or with wal_level = minimal, can only do it with a lock.
			var e *pgconn.PgError
			if errors.As(err, &e) && (e.Code == "55000" || e.Code == "53400" || e.Code == "0A000" || e.Code == "42501") {
				concurrently = false
				continue
			}
		} else if err = run(`vacuum (full) ` + name); err == nil {
			// It keeps a removed row that an older transaction can still see, and says so only by the age of the table.
			var kept bool
			if err = c.QueryRow(ctx, `select age(r.relfrozenxid) > age($2::xid) or coalesce(age(t.relfrozenxid) > age($2::xid), false) from pg_class r left join pg_class t on t.oid = r.reltoastrelid where r.oid = $1::regclass`,
				name, now).Scan(&kept); err == nil && !kept {
				return nil
			}
			if err == nil {
				err = errKept
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return err
}
