package main

import (
	"bytes"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestNextLimit(t *testing.T) {
	tests := []struct {
		remaining, want time.Duration
	}{
		{22 * time.Minute, 10 * time.Minute},
		{3 * time.Minute, 3 * time.Minute},
		{59 * time.Second, 0},
	}
	for _, tt := range tests {
		if got := nextLimit(tt.remaining); got != tt.want {
			t.Errorf("nextLimit(%v) = %v, want %v", tt.remaining, got, tt.want)
		}
	}
}

// A spent budget gives the package status budget without starting gremlins.
func TestRunBudgetSpent(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFile(t, "internal/kernel/escrow.go", goSource)
	start := time.Date(2026, 12, 22, 2, 43, 0, 0, time.UTC)
	calls := 0
	clock := func() time.Time {
		calls++
		if calls == 1 {
			return start
		}
		return start.Add(21*time.Minute + 30*time.Second)
	}
	env := map[string]string{"MUTATE_GO_FILES": "internal/kernel/escrow.go"}
	var stdout, stderr bytes.Buffer
	code := run([]string{"run"}, func(k string) string { return env[k] }, clock, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0\nstderr: %s", code, &stderr)
	}
	runs, err := os.ReadFile("reports/mutation/go/runs.txt")
	if err != nil {
		t.Fatal(err)
	}
	if want := "internal/kernel budget 01-internal_kernel.json\n"; string(runs) != want {
		t.Errorf("runs.txt = %q, want %q", runs, want)
	}
	if _, err := os.Stat("reports/mutation/go/01-internal_kernel.json"); err == nil {
		t.Error("a report exists, so gremlins ran")
	}
}

func TestRunRejectsInvalidFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFile(t, "internal/kernel/escrow.go", goSource)
	writeFile(t, "internal/kernel/escrow_test.go", goSource)
	tests := []struct {
		files, stderr string
	}{
		{"internal/kernel/escrow.go;id", `MUTATE_GO_FILES: invalid file "internal/kernel/escrow.go;id"`},
		{"internal/kernel/escrow_test.go", `MUTATE_GO_FILES: invalid file "internal/kernel/escrow_test.go"`},
		{"../x.go", `MUTATE_GO_FILES: invalid file "../x.go"`},
		{"internal/kernel/escrow.go ../x.go", `MUTATE_GO_FILES: invalid file "../x.go"`},
		{"", `MUTATE_GO_FILES is empty`},
		{" \n", `MUTATE_GO_FILES is empty`},
	}
	for _, tt := range tests {
		t.Run(tt.stderr, func(t *testing.T) {
			env := map[string]string{"MUTATE_GO_FILES": tt.files}
			var stdout, stderr bytes.Buffer
			code := run([]string{"run"}, func(k string) string { return env[k] }, time.Now, &stdout, &stderr)
			if code != 2 {
				t.Errorf("exit code = %d, want 2", code)
			}
			if stderr.String() != tt.stderr+"\n" {
				t.Errorf("stderr = %q, want %q", &stderr, tt.stderr+"\n")
			}
			// Gremlins never started: run makes the report directory only after validation.
			if _, err := os.Stat("reports"); err == nil {
				t.Error("reports/ exists after invalid input")
			}
		})
	}
}

func TestRunExitCode(t *testing.T) {
	if got := exitCode([]string{statusDone, statusTimeout, statusBudget}); got != 0 {
		t.Errorf("exitCode(done, timeout, budget) = %d, want 0", got)
	}
	if got := exitCode([]string{statusDone, statusError}); got != 1 {
		t.Errorf("exitCode(done, error) = %d, want 1", got)
	}
}

func TestBuildExcludeArgs(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, f := range []string{"escrow.go", "id.go", "escrow_test.go", "sub/x.go"} {
		writeFile(t, "internal/kernel/"+f, goSource)
	}
	args, err := buildExcludeArgs("internal/kernel", []string{"internal/kernel/escrow.go"})
	if err != nil {
		t.Fatal(err)
	}
	if len(args) == 0 {
		t.Fatal("no --exclude-files args")
	}
	var rules []*regexp.Regexp
	for _, a := range args {
		re, ok := strings.CutPrefix(a, "--exclude-files=")
		if !ok {
			t.Fatalf("arg %q is not --exclude-files=<regexp>", a)
		}
		rules = append(rules, regexp.MustCompile(re))
	}
	excluded := func(path string) bool {
		for _, r := range rules {
			if r.MatchString(path) {
				return true
			}
		}
		return false
	}
	// Repo-relative paths, and the paths gremlins v0.10.0 matches: relative
	// to the walked package directory (internal/engine/engine.go walk).
	for path, want := range map[string]bool{
		"internal/kernel/id.go":     true,
		"internal/kernel/sub/x.go":  true,
		"internal/kernel/escrow.go": false,
		"id.go":                     true,
		"sub/x.go":                  true,
		"escrow.go":                 false,
	} {
		if got := excluded(path); got != want {
			t.Errorf("excluded(%q) = %v, want %v (args %q)", path, got, want, args)
		}
	}
}
