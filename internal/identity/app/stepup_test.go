package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/identity/domain"
)

type listerFake struct {
	rows []PasskeyRecord
	err  error
}

func (f listerFake) ListPasskeys(context.Context, domain.UserID) ([]PasskeyRecord, error) {
	return f.rows, f.err
}

func TestRequireStepUp(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	passkey := listerFake{rows: []PasskeyRecord{{ID: "passkey"}}}
	tests := []struct {
		name     string
		store    listerFake
		method   string
		signedIn time.Time
		want     error
	}{
		{"no passkey, password, fresh", listerFake{}, "password", now.Add(-time.Minute), nil},
		{"passkey, password", passkey, "password", now.Add(-time.Minute), ErrStale},
		{"passkey, link", passkey, "link", now.Add(-time.Minute), ErrStale},
		{"passkey, sso", passkey, "sso", now.Add(-time.Minute), ErrStale},
		{"passkey, passkey, exactly 10 minutes", passkey, "passkey", now.Add(-10 * time.Minute), nil},
		{"passkey, passkey, 10 minutes and 1 ns", passkey, "passkey", now.Add(-10*time.Minute - time.Nanosecond), ErrStale},
		{"lister error", listerFake{err: errors.New("passkeys down")}, "passkey", now, ErrStale},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := requireStepUp(context.Background(), tc.store, Session{Method: tc.method, SignedIn: tc.signedIn}, now)
			if tc.want == nil && got != nil || tc.want != nil && !errors.Is(got, tc.want) {
				t.Fatalf("requireStepUp = %v, want %v", got, tc.want)
			}
		})
	}
}
