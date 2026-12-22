package postgres

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/upmo-ai/upmo/internal/gateway/app"
)

func TestMapWriteMapsRefusalsAndNameCollisions(t *testing.T) {
	refused := fmt.Errorf("gateway: insert: %w", &pgconn.PgError{Code: "42501"})
	if got := mapWrite(refused); got != app.ErrProviderDenied {
		t.Fatalf("mapWrite(42501) = %v, want ErrProviderDenied", got)
	}
	taken := fmt.Errorf("gateway: insert: %w", &pgconn.PgError{Code: "23505", ConstraintName: "provider_accounts_owner_name_private"})
	if got := mapWrite(taken); got != app.ErrDuplicate {
		t.Fatalf("mapWrite(23505 owner_name) = %v, want ErrDuplicate", got)
	}
	other := fmt.Errorf("gateway: insert: %w", &pgconn.PgError{Code: "23505", ConstraintName: "provider_models_position"})
	if got := mapWrite(other); got != other {
		t.Fatalf("mapWrite(23505 other) = %v, want it unchanged", got)
	}
	plain := errors.New("gateway: provider write")
	if got := mapWrite(plain); got != plain {
		t.Fatalf("mapWrite(plain) = %v, want it unchanged", got)
	}
	if got := mapWrite(nil); got != nil {
		t.Fatalf("mapWrite(nil) = %v, want nil", got)
	}
}
