package engine

import (
	"context"
	"errors"
	"iter"
)

// Statement is one statement of SQL. Its values are in Args, each a ? in the text: an int64, a string, a []byte or nil. The text itself
// never holds anything of a caller.
type Statement struct {
	SQL  string
	Args []any
	// Must stops the transaction when the statement changed no row.
	Must bool
	// Ordered says that an index gives the rows in their order, so that a read may stop when the page is full: a planner that thinks the
	// rows are few would read and sort all of them.
	Ordered bool
}

// Statements gives a list of statements in the form that Write takes.
func Statements(list ...Statement) iter.Seq2[Statement, error] {
	return func(yield func(Statement, error) bool) {
		for _, s := range list {
			if !yield(s, nil) {
				return
			}
		}
	}
}

// ErrNoRow is what Database.Write returns when a statement with Must changed no row: nothing was written.
var ErrNoRow = errors.New("search: a statement that must change a row changed none")

// Database is the store of a driver. Its methods are called from several goroutines at once.
type Database interface {
	// Write runs the statements in one transaction, in their order, and returns how many rows each changed. A write that returned is
	// durable as the database is configured. The statements are made as they are taken, once, so that a large request is not held whole:
	// a driver keeps no more of them at a time than it needs to. An error in the place of a statement ends the write: nothing is written,
	// and Write returns that error, as it is or wrapped.
	Write(ctx context.Context, statements iter.Seq2[Statement, error]) ([]int64, error)
	// Read runs one query and returns its rows. A value is an int64, a string, a []byte or nil. It cannot write. It is one query for each
	// call, so that an answer is of one state of the data without a transaction.
	Read(ctx context.Context, query Statement) ([][]any, error)
	// Erase takes out of the storage what was removed and replaced before the call. A driver that cannot says so
	// with Options.NoErase.
	Erase(ctx context.Context) error
	// Code names an error for the log: the database's own code, never its message, which may quote a value.
	Code(err error) string
}
