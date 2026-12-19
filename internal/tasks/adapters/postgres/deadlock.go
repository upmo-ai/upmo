package postgres

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

// deadlockAttempts caps the attempts of a transaction that Postgres picks as a deadlock victim.
const deadlockAttempts = 3

// retryDeadlock runs fn again while it fails with SQLSTATE 40P01, up to
// deadlockAttempts in total. Every other result returns at once. fn must run
// its own fresh transaction.
func retryDeadlock[T any](fn func() (T, error)) (T, error) {
	var v T
	var err error
	for range deadlockAttempts {
		v, err = fn()
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "40P01" {
			return v, err
		}
	}
	return v, err
}
