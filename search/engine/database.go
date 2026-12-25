package engine

import (
	"context"
	"errors"
)

// Statement is one statement of SQL. Its values are in Args, each a ? in the text: an int64, a string, a []byte or nil. The text itself
// never holds anything of a caller.
type Statement struct {
	SQL  string
	Args []any
	// Must stops the transaction when the statement changed no row.
	Must bool
}

// ErrNoRow is what Database.Write returns when a statement with Must changed no row: nothing was written.
var ErrNoRow = errors.New("search: a statement that must change a row changed none")

// Database is the store of a driver. Its methods are called from several goroutines at once.
type Database interface {
	// Write runs the statements in one transaction, in their order, and returns how many rows each changed. A write that returned is
	// durable as the database is configured.
	Write(ctx context.Context, statements []Statement) ([]int64, error)
	// Read runs one query and returns its rows. A value is an int64, a string, a []byte or nil. It cannot write. It is one query for each
	// call, so that an answer is of one state of the data without a transaction.
	Read(ctx context.Context, query Statement) ([][]any, error)
	// Erase takes out of the storage what was removed and replaced before the call. A driver that cannot says so
	// with Options.NoErase.
	Erase(ctx context.Context) error
	// Code names an error for the log: the database's own code, never its message, which may quote a value.
	Code(err error) string
}
