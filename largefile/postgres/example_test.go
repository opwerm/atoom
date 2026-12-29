package postgres_test

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"atoom.id/largefile"
	"atoom.id/largefile/keep"
	"atoom.id/largefile/postgres"
)

// The example of the README: it is compiled, and not run.
func Example() {
	var (
		ctx     context.Context
		run     context.Context
		pool    *pgxpool.Pool
		f       keep.File
		vault   largefile.Client
		keepers map[string]*keep.Keeper
		k       *keep.Keeper
		open    func() (io.ReadCloser, error)

		interval    time.Duration
		saveMessage func(context.Context) error
		failed      func(store string, err error)
		report      func(error)
		wait        func(context.Context, time.Duration)
	)

	if err := postgres.Migrate(ctx, pool, "files"); err != nil {
		return
	}
	db, err := postgres.New(postgres.Options{Pool: pool, Schema: "files"})
	if err != nil {
		return
	}
	if err := db.AddStore(ctx, "vault"); err != nil {
		return
	}

	var there *keep.RecordedError
	switch err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return db.Reserve(ctx, tx, f) }); {
	case errors.As(err, &there): // the file is known: only a damaged copy needs these bytes
		for _, store := range there.Damaged {
			failed(store, keepers[store].Replace(ctx, f.Path, open)) // *keep.WaitError: keep the bytes, and call again
		}
		report(saveMessage(ctx)) // the message is new all the same: it goes into the host's own table
	case err != nil:
		return // keep.ErrOther, a deadlock, a lost connection: nothing is reserved, so upload nothing, and try again later
	default:
		failed("vault", keep.Upload(ctx, vault, f, open)) // when nil, in the message's transaction: db.Record(ctx, tx, "vault", f)
	}
	for run.Err() == nil { // the loop of one store; pausing it ends run
		report(errors.Join(k.Copy(run), k.ReadBack(run), k.FindGone(run)))
		wait(run, interval)
	}
}
