package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"atoom.id/largefile/keep"
)

var _ keep.Tokens = (*DB)(nil)

// Token is [keep.Tokens.Token]: that of the reserved row of the name, when it is for that store.
func (d *DB) Token(ctx context.Context, store, name string) ([]byte, error) {
	if err := errors.Join(checkStore(store), checkName(name)); err != nil {
		return nil, err
	}
	var token []byte
	err := d.pool.QueryRow(ctx, d.sql.token, name, store).Scan(&token)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("postgres: read the token of an upload: %w", err)
	}
	return token, nil
}

// SetToken is [keep.Tokens.SetToken]: it writes to the reserved row of the name, and does nothing for a name that is not reserved.
// A row has one token, so an upload to a second store takes the place of the first.
func (d *DB) SetToken(ctx context.Context, store, name string, token []byte) error {
	if err := errors.Join(checkStore(store), checkName(name)); err != nil {
		return err
	}
	var at *string
	if token != nil {
		at = &store
	}
	_, err := d.exec(ctx, "keep the token of an upload", d.sql.setToken, name, at, token, store)
	return err
}
