package postgres

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

func TestRetryDeadlock(t *testing.T) {
	deadlock := fmt.Errorf("tasks: lock children: %w", &pgconn.PgError{Code: "40P01"})
	serial := &pgconn.PgError{Code: "40001"}
	for _, tc := range []struct {
		name  string
		errs  []error
		want  error
		calls int
	}{
		{name: "success", errs: []error{nil}, want: nil, calls: 1},
		{name: "deadlock then success", errs: []error{deadlock, nil}, want: nil, calls: 2},
		{name: "two deadlocks then success", errs: []error{deadlock, deadlock, nil}, want: nil, calls: 3},
		{name: "deadlock every time", errs: []error{deadlock, deadlock, deadlock, nil}, want: deadlock, calls: 3},
		{name: "access", errs: []error{app.ErrAccess, nil}, want: app.ErrAccess, calls: 1},
		{name: "gone", errs: []error{app.ErrGone, nil}, want: app.ErrGone, calls: 1},
		{name: "not runnable", errs: []error{app.ErrNotRunnable, nil}, want: app.ErrNotRunnable, calls: 1},
		{name: "terminal", errs: []error{domain.ErrTerminal, nil}, want: domain.ErrTerminal, calls: 1},
		{name: "serialization", errs: []error{serial, nil}, want: serial, calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			got, err := retryDeadlock(func() (int, error) {
				err := tc.errs[calls]
				calls++
				return calls, err
			})
			if calls != tc.calls || got != tc.calls {
				t.Fatalf("calls = %d, value = %d, want %d", calls, got, tc.calls)
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}
