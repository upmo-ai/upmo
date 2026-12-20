package httprole

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// RefusedWrite sends req and fails unless the answer is 403 with the body
// {"error": want}. A row security refusal (42501) must never reach the
// client as 500.
func RefusedWrite(t *testing.T, h http.Handler, req *http.Request, want string) {
	t.Helper()
	if err := checkRefused(h, req, want); err != nil {
		t.Fatal(err)
	}
}

func checkRefused(h http.Handler, req *http.Request, want string) error {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		return fmt.Errorf("refused write = %d %s, want 403", rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	body, err := json.Marshal(map[string]string{"error": want})
	if err != nil {
		return err
	}
	// The handlers write with json.Encoder, which ends the body with a newline.
	if got, wantBody := rec.Body.String(), string(body)+"\n"; got != wantBody {
		return fmt.Errorf("refused write body = %q, want %q", got, wantBody)
	}
	return nil
}
