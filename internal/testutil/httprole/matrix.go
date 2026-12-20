// Package httprole checks HTTP access per workspace role: an access matrix
// over viewer, member, manager and admin, and a refused write that must be
// 403 with a domain error.
package httprole

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// Roles are the callers an access matrix runs, in order. There is no system
// manager role, so a test seeds Manager as a custom role.
var Roles = []string{"viewer", "member", "manager", "admin"}

// RoleCase is the status one role must get.
type RoleCase struct {
	Name   string
	Status int
}

// AccessMatrix sends a fresh request from build for each case and fails
// unless every role gets its status. The cases must be Roles, in order.
func AccessMatrix(t *testing.T, h http.Handler, build func(role string) *http.Request, cases []RoleCase) {
	t.Helper()
	if err := checkMatrix(h, build, cases); err != nil {
		t.Fatal(err)
	}
}

func checkMatrix(h http.Handler, build func(role string) *http.Request, cases []RoleCase) error {
	names := make([]string, len(cases))
	for i, c := range cases {
		names[i] = c.Name
	}
	if !slices.Equal(names, Roles) {
		return fmt.Errorf("access matrix roles = %v, want %v", names, Roles)
	}
	var errs []error
	for _, c := range cases {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, build(c.Name))
		if rec.Code != c.Status {
			errs = append(errs, fmt.Errorf("%s: status %d, want %d", c.Name, rec.Code, c.Status))
		}
	}
	return errors.Join(errs...)
}
