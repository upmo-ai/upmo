package postgres

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/upmo-ai/upmo/internal/knowledge/app"
)

func TestAccessArgsKeepTeamsAndShares(t *testing.T) {
	got := accessArgs(app.Access{UserID: "u", Allow: "folder:view", Teams: "{t1}", SharedView: "{v1,e1}", SharedEdit: "{e1}"})
	want := []any{"u", "folder:view", "{t1}", "{v1,e1}", "{e1}"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("args = %v", got)
		}
	}
}

func TestAccessArgsDefaultToEmptyArrays(t *testing.T) {
	got := accessArgs(app.Access{UserID: "u", Allow: "folder:view"})
	for i, arg := range got[2:] {
		if arg != "{}" {
			t.Fatalf("arg %d = %v", i+2, arg)
		}
	}
}

func TestDeniedMapsOnlyRowSecurity(t *testing.T) {
	refused := fmt.Errorf("knowledge: source: %w", &pgconn.PgError{Code: "42501"})
	if got := denied(refused); got != app.ErrAccess {
		t.Fatalf("denied(42501) = %v, want ErrAccess", got)
	}
	other := fmt.Errorf("knowledge: source: %w", &pgconn.PgError{Code: "23505"})
	if got := denied(other); got != other {
		t.Fatalf("denied(23505) = %v, want it unchanged", got)
	}
	plain := errors.New("knowledge: source hash")
	if got := denied(plain); got != plain {
		t.Fatalf("denied(plain) = %v, want it unchanged", got)
	}
	if got := denied(nil); got != nil {
		t.Fatalf("denied(nil) = %v, want nil", got)
	}
}
