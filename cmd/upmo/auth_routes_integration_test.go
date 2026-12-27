//go:build integration

package main

import (
	"net/http"
	"strings"
	"testing"

	"github.com/upmo-ai/upmo/internal/platform/svcsig"
)

// Invariant 3: every /internal/auth/* route answers 401 to an unsigned call
// and to one signed for any audience but brain's, and serves brain's.
func TestAuthRoutesAudienceAndAuth(t *testing.T) {
	w := startKeyWorker(t)
	const body = `{"email":"ada@example.com","password":"correct horse battery"}`
	paths := []string{
		"/internal/auth/password-signin",
		"/internal/auth/password-stepup",
		"/internal/auth/passkey-signin-options",
		"/internal/auth/passkey-signin-finish",
		"/internal/auth/passkey-link-options",
		"/internal/auth/passkey-link-finish",
		"/internal/auth/sso-redeem",
		"/internal/auth/passkey-stepup-options",
		"/internal/auth/passkey-stepup-finish",
		"/internal/auth/passkey-add-options",
		"/internal/auth/passkey-add-finish",
		"/internal/auth/member-link",
	}
	for _, path := range paths {
		if status, got := w.send(http.MethodPost, path, "", body); status != http.StatusUnauthorized {
			t.Errorf("unsigned %s = %d %q, want 401", path, status, got)
		}
		for _, audience := range []string{svcsig.AudienceWorkerGateway, svcsig.AudienceWorkerSandboxd} {
			if status, got := w.call(audience, http.MethodPost, path, body); status != http.StatusUnauthorized {
				t.Errorf("%s %s = %d %q, want 401", audience, path, status, got)
			}
		}
	}
	// Brain's own bearer reaches the route, which checks the password itself.
	status, got := w.call(svcsig.AudienceWorkerBrain, http.MethodPost, paths[0], body)
	if status != http.StatusOK || !strings.Contains(got, `"error":"wrong"`) {
		t.Fatalf("brain password-signin for nobody = %d %q, want 200 and the wrong answer", status, got)
	}
}
