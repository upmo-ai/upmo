package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClassify(t *testing.T) {
	tests := map[string]string{
		"internal/identity/domain/roles.go":            "access",
		"internal/gateway/domain/share.go":             "access",
		"internal/gateway/adapters/postgres/routes.go": "access",
		"internal/gateway/domain/ledger.go":            "money",
		"internal/tasks/adapters/postgres/escrow.go":   "money",
		"internal/gateway/domain/seal.go":              "security",
		"internal/gateway/domain/other.go":             "",
		"internal/identityx/a.go":                      "",
		"internal/sandboxd/egress/proxy.go":            "security",
		"internal/kernel/escrow.go":                    "money",
		"internal/kernel/id.go":                        "",
		"web/src/features/usage/format.ts":             "money",
		"web/src/features/identity/rules.ts":           "access",
		"web/src/app/passkeys.ts":                      "security",
		"web/src/App.tsx":                              "",
	}
	for path, want := range tests {
		if got := classify(path); got != want {
			t.Errorf("classify(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestCriticalRulesExist(t *testing.T) {
	if len(criticalRules) == 0 {
		t.Fatal("no critical rules")
	}
	root := filepath.Join("..", "..")
	for _, r := range criticalRules {
		info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(r.path)))
		switch {
		case err != nil:
			t.Errorf("%s rule %q: %v", r.class, r.path, err)
		case strings.HasSuffix(r.path, "/") && !info.IsDir():
			t.Errorf("%s rule %q is not a directory", r.class, r.path)
		case !strings.HasSuffix(r.path, "/") && !info.Mode().IsRegular():
			t.Errorf("%s rule %q is not a regular file", r.class, r.path)
		}
	}
}
