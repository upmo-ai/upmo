package app

import (
	"context"
	"testing"

	"github.com/upmo-ai/upmo/internal/identity/domain"
)

// With no store, Decide blocks every action and says why, and never panics.
func TestDecideFailsClosed(t *testing.T) {
	user, err := domain.ParseUserID("11111111-1111-1111-1111-111111111111")
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []domain.ConnectorAction{domain.ConnectorRead, domain.ConnectorChange, domain.ConnectorDelete} {
		verdict, err := ConnectorGrants{}.Decide(context.Background(), user, "github", action, "")
		if err == nil || verdict != domain.ConnectorBlock {
			t.Fatalf("nil store %s = %q %v, want block and an error", action, verdict, err)
		}
	}
}
