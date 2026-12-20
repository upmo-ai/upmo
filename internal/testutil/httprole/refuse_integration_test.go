//go:build integration

package httprole

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// answer writes status with the error body the product handlers write.
func answer(status int, text string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": text})
	})
}

// TestRefusedWriteMaps42501To403 pins that a refused write passes only as
// 403 with the exact domain error, and that a 500 or 401 fails.
func TestRefusedWriteMaps42501To403(t *testing.T) {
	post := func() *http.Request { return httptest.NewRequest(http.MethodPost, "/", nil) }

	RefusedWrite(t, answer(http.StatusForbidden, "unauthorized"), post(), "unauthorized")

	cases := []struct {
		name    string
		handler http.Handler
		want    string
	}{
		{"500", answer(http.StatusInternalServerError, "knowledge"), `refused write = 500 {"error":"knowledge"}, want 403`},
		{"401", answer(http.StatusUnauthorized, "unauthorized"), `refused write = 401 {"error":"unauthorized"}, want 403`},
		{"wrong body", answer(http.StatusForbidden, "not found"), `refused write body = "{\"error\":\"not found\"}\n", want "{\"error\":\"unauthorized\"}\n"`},
	}
	for _, c := range cases {
		err := checkRefused(c.handler, post(), "unauthorized")
		if err == nil || err.Error() != c.want {
			t.Fatalf("%s: err = %v, want %s", c.name, err, c.want)
		}
	}
}
