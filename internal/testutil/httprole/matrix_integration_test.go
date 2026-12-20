//go:build integration

package httprole

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// TestAccessMatrixChecksEachRole pins that the matrix builds one fresh
// request per role, in order, and names the role whose status is wrong.
func TestAccessMatrixChecksEachRole(t *testing.T) {
	const body = `{"title":"More"}`
	// The stub answers 201 to the member only when the POST body is intact,
	// so a request reused across roles fails the member case.
	stub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ := io.ReadAll(r.Body)
		switch {
		case string(got) != body:
			w.WriteHeader(http.StatusBadRequest)
		case r.Header.Get("X-Role") == "member":
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	})
	var built []string
	build := func(role string) *http.Request {
		built = append(built, role)
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		r.Header.Set("X-Role", role)
		return r
	}
	want := []RoleCase{
		{Name: "viewer", Status: http.StatusForbidden},
		{Name: "member", Status: http.StatusCreated},
		{Name: "manager", Status: http.StatusForbidden},
		{Name: "admin", Status: http.StatusForbidden},
	}

	AccessMatrix(t, stub, build, want)
	if !slices.Equal(built, []string{"viewer", "member", "manager", "admin"}) {
		t.Fatalf("built requests for %v, want one per role in order", built)
	}

	wrong := slices.Clone(want)
	wrong[2].Status = http.StatusCreated
	err := checkMatrix(stub, build, wrong)
	if err == nil || err.Error() != "manager: status 403, want 201" {
		t.Fatalf("wrong manager status err = %v, want the manager named", err)
	}

	err = checkMatrix(stub, build, want[:3])
	if err == nil || err.Error() != "access matrix roles = [viewer member manager], want [viewer member manager admin]" {
		t.Fatalf("missing admin err = %v, want the role list refused", err)
	}
}
