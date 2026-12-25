// Package sqlite is the SQLite driver of the search port (atoom.search.v1alpha1): one file, with FTS5 for the words. Everything about words,
// tenants and pages is in atoom.id/search/engine; this package is the file.
package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	sqlite3 "modernc.org/sqlite"

	"atoom.id/search"
	"atoom.id/search/engine"
)

// Options say where the file is and what it holds.
type Options struct {
	// Path is the database file. It is made with the mode 0600; its directory must be there. SQLite keeps two files beside it, with -wal
	// and -shm after its name.
	Path string
	// Schema is the host's declaration, and WordLists the directory of the word lists it names; empty when it names none.
	Schema    *search.Schema
	WordLists string
	// Readers is how many queries run at once; 0 is 4.
	Readers int
	// Log gets the codes of SQLite's errors. Nil is slog.Default.
	Log *slog.Logger
}

// Driver is the search over one file.
type Driver struct {
	*engine.Service
	db *database
}

// Open opens the file, or makes it. A file of another build is refused with engine.ErrBuild and not changed.
func Open(ctx context.Context, o Options) (*Driver, error) {
	w, err := engine.OpenWords(o.Schema, o.WordLists)
	if err != nil {
		return nil, err
	}
	db, err := open(o.Path, o.Readers)
	if err != nil {
		return nil, err
	}
	s, err := engine.Open(ctx, engine.Options{Database: db, Dialect: engine.SQLite(), Words: w, Log: o.Log})
	if err != nil {
		_ = db.close()
		return nil, err
	}
	return &Driver{Service: s, db: db}, nil
}

// Close closes the file.
func (d *Driver) Close() error { return d.db.close() }

// database is one connection that writes and a few that read.
type database struct {
	// turn holds one write, or an Erase, at a time in this process. It is a channel, not a mutex: an Erase can be long, and who waits for it
	// stops waiting when its context ends.
	turn   chan struct{}
	writer *sql.DB
	reader *sql.DB
}

// take waits for the turn to write; give ends it.
func (d *database) take(ctx context.Context) error {
	select {
	case d.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *database) give() { <-d.turn }

func open(path string, readers int) (*database, error) {
	if path == "" {
		return nil, errors.New("sqlite: no path")
	}
	if readers <= 0 {
		readers = 4
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("sqlite: %w", err)
	}
	// SQLite would make the file with the mode that the umask leaves; its other files take the mode of this one.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the host names the file
	if err != nil {
		return nil, fmt.Errorf("sqlite: the file: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("sqlite: the file: %w", err)
	}
	connect := func(conns int, extra string, pragmas ...string) (*sql.DB, error) {
		q := url.Values{"_pragma": append([]string{"busy_timeout(10000)", "temp_store(memory)"}, pragmas...)}
		db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path, RawQuery: q.Encode() + extra}).String())
		if err != nil {
			return nil, fmt.Errorf("sqlite: %w", err)
		}
		db.SetMaxOpenConns(conns)
		db.SetMaxIdleConns(conns)
		return db, nil
	}
	d := &database{turn: make(chan struct{}, 1)}
	// secure_delete writes zeros over what is deleted, so that a removed word does not wait in a free page for an Erase.
	if d.writer, err = connect(1, "&_txlock=immediate", "journal_mode(wal)", "synchronous(full)", "secure_delete(on)", "cache_size(-65536)"); err != nil {
		return nil, err
	}
	if d.reader, err = connect(readers, "", "query_only(on)", "cache_size(-32768)"); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *database) close() error { return errors.Join(d.reader.Close(), d.writer.Close()) }

// Write implements engine.Database.
func (d *database) Write(ctx context.Context, statements iter.Seq2[engine.Statement, error]) ([]int64, error) {
	if err := d.take(ctx); err != nil {
		return nil, err
	}
	defer d.give()
	tx, err := d.writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var counts []int64
	for s, err := range statements {
		if err != nil {
			return nil, err
		}
		r, err := tx.ExecContext(ctx, s.SQL, s.Args...)
		if err != nil {
			return nil, err
		}
		n, err := r.RowsAffected()
		if err != nil {
			return nil, err
		}
		if s.Must && n == 0 {
			return nil, engine.ErrNoRow
		}
		counts = append(counts, n)
	}
	return counts, tx.Commit()
}

// Read implements engine.Database.
func (d *database) Read(ctx context.Context, q engine.Statement) (out [][]any, err error) {
	r, err := d.reader.QueryContext(ctx, q.SQL, q.Args...)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	columns, err := r.Columns()
	if err != nil {
		return nil, err
	}
	for r.Next() {
		v, p := make([]any, len(columns)), make([]any, len(columns))
		for i := range v {
			p[i] = &v[i]
		}
		if err := r.Scan(p...); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, r.Err()
}

// Code implements engine.Database.
func (*database) Code(err error) string {
	var e *sqlite3.Error
	if errors.As(err, &e) {
		return "SQLITE " + strconv.Itoa(e.Code())
	}
	return fmt.Sprintf("%T", err)
}

func settings(ctx context.Context, c *sql.Conn, pragmas ...string) error {
	for _, p := range pragmas {
		if _, err := c.ExecContext(ctx, `pragma `+p); err != nil {
			return err
		}
	}
	return nil
}

// Erase implements engine.Database (docs/erase.md).
func (d *database) Erase(ctx context.Context) error {
	if err := d.take(ctx); err != nil {
		return err
	}
	defer d.give()
	c, err := d.writer.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	// VACUUM makes a copy of the whole file before it writes it back. That copy goes into a temporary file, of which SQLite keeps only a
	// little in memory; the connection gets its settings back, also when the caller's context has ended.
	defer func() {
		if err := settings(context.WithoutCancel(ctx), c, "temp_store = memory", "cache_size = -65536"); err != nil {
			_ = c.Raw(func(any) error { return driver.ErrBadConn }) // not to be used again
		}
	}()
	if err := settings(ctx, c, "temp_store = file", "cache_size = -8192"); err != nil {
		return err
	}
	// A contentless index marks a removed row and keeps its words until its segments are merged: this merges them all.
	if _, err := c.ExecContext(ctx, `insert into words(words) values ('optimize')`); err != nil {
		return err
	}
	// Nothing here runs ANALYZE. When an administrator did, its samples hold words and values.
	for _, table := range []string{"sqlite_stat1", "sqlite_stat4"} {
		var n int
		if err := c.QueryRowContext(ctx, `select count(*) from sqlite_schema where name = ?`, table).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			if _, err := c.ExecContext(ctx, `delete from `+table); err != nil { //nolint:gosec // one of the two names above
				return err
			}
		}
	}
	// secure_delete writes zeros over what is deleted. The file is written again all the same: the promise then does not rest on how SQLite
	// moves cells between pages, or on which program deleted a row.
	if _, err := c.ExecContext(ctx, `vacuum`); err != nil {
		return err
	}
	// And the write-ahead log, which holds the pages of before, goes to the file and is cut to nothing. A reader in the middle of a query
	// holds it: try again until none does.
	for {
		var busy, frames, moved int
		if err := c.QueryRowContext(ctx, `pragma wal_checkpoint(truncate)`).Scan(&busy, &frames, &moved); err != nil {
			return err
		}
		if busy == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}
