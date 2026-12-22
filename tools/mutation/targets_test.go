package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testNow is the clock every targets test runs at.
var testNow = time.Date(2026, 12, 22, 2, 43, 0, 0, time.UTC)

// repo is a temporary git repository that is also the working directory.
type repo struct {
	t *testing.T
}

// newRepo creates an empty repository on branch main and moves into it.
func newRepo(t *testing.T) repo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	t.Chdir(t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	t.Setenv("GIT_AUTHOR_NAME", "Test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "Test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.invalid")
	r := repo{t: t}
	r.git(time.Time{}, "init", "-q", "-b", "main")
	return r
}

// git runs one git command. A non-zero at sets the author and committer date.
func (r repo) git(at time.Time, args ...string) {
	r.t.Helper()
	cmd := exec.Command("git", args...) //nolint:gosec // fixed test arguments
	cmd.Env = os.Environ()
	if !at.IsZero() {
		d := at.Format(time.RFC3339)
		cmd.Env = append(cmd.Env, "GIT_AUTHOR_DATE="+d, "GIT_COMMITTER_DATE="+d)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// commit writes (or with an empty body, deletes) each path and commits the
// result at the given time.
func (r repo) commit(at time.Time, files map[string]string) {
	r.t.Helper()
	for path, body := range files {
		if body == "" {
			if err := os.Remove(path); err != nil {
				r.t.Fatal(err)
			}
			continue
		}
		writeFile(r.t, path, body)
	}
	r.git(time.Time{}, "add", "-A")
	r.git(at, "commit", "-q", "--allow-empty", "-m", "test: change files")
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// targetsResult is what one targets run printed and wrote.
type targetsResult struct {
	code                               int
	stdout, stderr, summary, summaryAt string
	summaryWritten                     bool
}

// wantWorldReadable checks that the non-root runner host can read a file the
// root container created on the bind mount.
func wantWorldReadable(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm&0o444 != 0o444 {
		t.Errorf("%s mode = %#o, want world-readable", filepath.Base(path), perm)
	}
}

// runTargetsWith runs `mutation targets` at testNow with only env set.
func runTargetsWith(t *testing.T, env map[string]string) targetsResult {
	t.Helper()
	path := filepath.Join(t.TempDir(), "summary.md")
	var stdout, stderr bytes.Buffer
	getenv := func(k string) string { return env[k] }
	code := run([]string{"targets", "-summary", path}, getenv, func() time.Time { return testNow }, &stdout, &stderr)
	res := targetsResult{code: code, stdout: stdout.String(), stderr: stderr.String(), summaryAt: path}
	if b, err := os.ReadFile(path); err == nil { //nolint:gosec // the test's own temp file
		res.summary, res.summaryWritten = string(b), true
	}
	return res
}

func (res targetsResult) want(t *testing.T, stdout string, summaryLines ...string) {
	t.Helper()
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstderr: %s", res.code, res.stderr)
	}
	if res.stdout != stdout {
		t.Errorf("stdout = %q, want %q", res.stdout, stdout)
	}
	wantWorldReadable(t, res.summaryAt)
	for _, line := range summaryLines {
		if !strings.Contains(res.summary, line) {
			t.Errorf("summary does not contain %q:\n%s", line, res.summary)
		}
	}
}

const goSource = "package p\n"

// lookbackRepo is the repository of Examples 1.a, 1.b and 1.h.
func lookbackRepo(t *testing.T) {
	t.Helper()
	r := newRepo(t)
	r.commit(testNow.Add(-400*time.Hour), map[string]string{
		"README.md":                              "# test\n",
		"internal/kernel/escrow.go":              goSource,
		"internal/kernel/escrow_test.go":         goSource,
		"internal/kernel/id.go":                  goSource,
		"internal/platform/netguard/netguard.go": goSource,
	})
	// B
	r.commit(testNow.Add(-50*time.Hour), map[string]string{
		"internal/platform/netguard/netguard.go": goSource + "// B\n",
	})
	// A
	r.commit(testNow.Add(-2*time.Hour), map[string]string{
		"internal/kernel/escrow.go":      goSource + "// A\n",
		"internal/kernel/escrow_test.go": goSource + "// A\n",
		"README.md":                      "# test A\n",
	})
	// C deletes id.go.
	r.commit(testNow.Add(-1*time.Hour), map[string]string{"internal/kernel/id.go": ""})
}

func TestTargetsLookback(t *testing.T) {
	lookbackRepo(t)
	runTargetsWith(t, nil).want(t,
		"go_files=internal/kernel/escrow.go\nweb_files=\n",
		"Mode: lookback, lookback_days=1, since 2026-12-21T02:43:00Z.")
}

func TestTargetsLookbackDays(t *testing.T) {
	lookbackRepo(t)
	t.Run("3 days", func(t *testing.T) {
		runTargetsWith(t, map[string]string{"LOOKBACK_DAYS": "3"}).want(t,
			"go_files=internal/kernel/escrow.go internal/platform/netguard/netguard.go\nweb_files=\n",
			"Mode: lookback, lookback_days=3, since 2026-12-19T02:43:00Z.")
	})
	t.Run("7 days from a dispatch", func(t *testing.T) {
		runTargetsWith(t, map[string]string{"LOOKBACK_DAYS": "7", "GO_PACKAGES": "", "WEB_FILES": ""}).want(t,
			"go_files=internal/kernel/escrow.go internal/platform/netguard/netguard.go\nweb_files=\n",
			"Mode: lookback, lookback_days=7, since 2026-12-15T02:43:00Z.")
	})
}

func TestTargetsEmpty(t *testing.T) {
	r := newRepo(t)
	r.commit(testNow.Add(-400*time.Hour), map[string]string{"internal/kernel/escrow.go": goSource})
	runTargetsWith(t, nil).want(t,
		"go_files=\nweb_files=\n",
		"Nothing to mutate.",
		"since 2026-12-21T02:43:00Z")
}

func TestTargetsWeb(t *testing.T) {
	r := newRepo(t)
	r.commit(testNow.Add(-400*time.Hour), map[string]string{"README.md": "# test\n"})
	r.commit(testNow.Add(-1*time.Hour), map[string]string{
		"web/src/features/usage/limits.tsx":      "export {}\n",
		"web/src/features/usage/limits.test.tsx": "export {}\n",
		"web/src/node-builtins.d.ts":             "export {}\n",
		"web/src/test-setup.ts":                  "export {}\n",
		"web/src/App.tsx":                        "export {}\n",
		"web/src/app/shell.css":                  "a {}\n",
	})
	runTargetsWith(t, nil).want(t,
		"go_files=\nweb_files=src/features/usage/limits.tsx,src/App.tsx\n",
		"Skipped 4 changed paths outside the allowlist.")
}

func TestTargetsCap(t *testing.T) {
	r := newRepo(t)
	r.commit(testNow.Add(-400*time.Hour), map[string]string{"README.md": "# test\n"})
	files := map[string]string{"internal/sandboxd/sandboxd.go": goSource}
	for i := range 10 {
		files[fmt.Sprintf("internal/demo/p%02d/a.go", i)] = goSource
	}
	for i := range 21 {
		files[fmt.Sprintf("web/src/w%02d.ts", i)] = "export {}\n"
	}
	r.commit(testNow.Add(-1*time.Hour), files)
	var goFiles, webFiles []string
	goFiles = append(goFiles, "internal/sandboxd/sandboxd.go")
	for i := range 7 {
		goFiles = append(goFiles, fmt.Sprintf("internal/demo/p%02d/a.go", i))
	}
	for i := range 20 {
		webFiles = append(webFiles, fmt.Sprintf("src/w%02d.ts", i))
	}
	runTargetsWith(t, nil).want(t,
		"go_files="+strings.Join(goFiles, " ")+"\nweb_files="+strings.Join(webFiles, ",")+"\n",
		"Dropped by the 8 package cap: internal/demo/p07, internal/demo/p08, internal/demo/p09.",
		"Dropped by the 20 file cap: web/src/w20.ts.")
}

func TestTargetsDispatchPackages(t *testing.T) {
	r := newRepo(t)
	r.commit(testNow.Add(-400*time.Hour), map[string]string{
		"internal/kernel/escrow.go":      goSource,
		"internal/kernel/id.go":          goSource,
		"internal/kernel/escrow_test.go": goSource,
	})
	runTargetsWith(t, map[string]string{"GO_PACKAGES": "internal/kernel"}).want(t,
		"go_files=internal/kernel/escrow.go internal/kernel/id.go\nweb_files=\n",
		"Mode: explicit (workflow_dispatch inputs).")
}

func TestTargetsDispatchWeb(t *testing.T) {
	r := newRepo(t)
	r.commit(testNow.Add(-400*time.Hour), map[string]string{
		"web/src/App.tsx":         "export {}\n",
		"web/src/app/passkeys.ts": "export {}\n",
	})
	runTargetsWith(t, map[string]string{"WEB_FILES": "web/src/App.tsx, web/src/app/passkeys.ts"}).want(t,
		"go_files=\nweb_files=src/app/passkeys.ts,src/App.tsx\n",
		"Mode: explicit (workflow_dispatch inputs).")
}

func TestTargetsLookbackMerge(t *testing.T) {
	r := newRepo(t)
	r.commit(testNow.Add(-400*time.Hour), map[string]string{"README.md": "# test\n"})
	r.git(time.Time{}, "checkout", "-q", "-b", "feature")
	r.commit(testNow.Add(-50*time.Hour), map[string]string{"internal/tasks/adapters/postgres/escrow.go": goSource})
	r.git(time.Time{}, "checkout", "-q", "main")
	r.git(testNow.Add(-2*time.Hour), "merge", "-q", "--no-ff", "-m", "Merge branch 'feature'", "feature")
	runTargetsWith(t, nil).want(t, "go_files=internal/tasks/adapters/postgres/escrow.go\nweb_files=\n")
}

func TestTargetsInvalidInputs(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFile(t, "internal/kernel/escrow.go", goSource)
	writeFile(t, "internal/onlytests/a_test.go", goSource)
	writeFile(t, "web/src/App.tsx", "export {}\n")
	if err := os.Symlink("App.tsx", "web/src/link.ts"); err != nil {
		t.Fatal(err)
	}
	var nine, twentyOne []string
	for i := range 9 {
		nine = append(nine, fmt.Sprintf("internal/p%d", i))
	}
	for i := range 21 {
		twentyOne = append(twentyOne, fmt.Sprintf("web/src/f%02d.ts", i))
	}
	tests := []struct {
		env    map[string]string
		stderr string
	}{
		{map[string]string{"LOOKBACK_DAYS": "0"}, `lookback_days must be 1 to 30, got "0"`},
		{map[string]string{"LOOKBACK_DAYS": "31"}, `lookback_days must be 1 to 30, got "31"`},
		{map[string]string{"LOOKBACK_DAYS": "-1"}, `lookback_days must be 1 to 30, got "-1"`},
		{map[string]string{"LOOKBACK_DAYS": "1e1"}, `lookback_days must be 1 to 30, got "1e1"`},
		{map[string]string{"LOOKBACK_DAYS": " 1"}, `lookback_days must be 1 to 30, got " 1"`},
		{map[string]string{"LOOKBACK_DAYS": "1; rm -rf /"}, `lookback_days must be 1 to 30, got "1; rm -rf /"`},
		{map[string]string{"GO_PACKAGES": "../etc"}, `go_packages: invalid package "../etc"`},
		{map[string]string{"GO_PACKAGES": "--exec=evil"}, `go_packages: invalid package "--exec=evil"`},
		{map[string]string{"GO_PACKAGES": "internal/kernel/../identity"}, `go_packages: invalid package "internal/kernel/../identity"`},
		{map[string]string{"GO_PACKAGES": "internal/$(id)"}, `go_packages: invalid package "internal/$(id)"`},
		{map[string]string{"GO_PACKAGES": "./internal/kernel"}, `go_packages: invalid package "./internal/kernel"`},
		{map[string]string{"GO_PACKAGES": "internal/testutil/pgtest"}, `go_packages: invalid package "internal/testutil/pgtest"`},
		{map[string]string{"GO_PACKAGES": "internal/x/testdata"}, `go_packages: invalid package "internal/x/testdata"`},
		{map[string]string{"GO_PACKAGES": "internal/nope"}, `go_packages: no Go source in "internal/nope"`},
		{map[string]string{"GO_PACKAGES": "internal/onlytests"}, `go_packages: no Go source in "internal/onlytests"`},
		{map[string]string{"GO_PACKAGES": strings.Join(nine, " ")}, `go_packages: at most 8 packages, got 9`},
		{map[string]string{"WEB_FILES": "web/src/../../etc/passwd"}, `web_files: invalid file "web/src/../../etc/passwd"`},
		{map[string]string{"WEB_FILES": "web/src/App.test.tsx"}, `web_files: invalid file "web/src/App.test.tsx"`},
		{map[string]string{"WEB_FILES": "src/App.tsx"}, `web_files: invalid file "src/App.tsx"`},
		{map[string]string{"WEB_FILES": "web/src/x.d.ts"}, `web_files: invalid file "web/src/x.d.ts"`},
		{map[string]string{"WEB_FILES": "web/src/*.ts"}, `web_files: invalid file "web/src/*.ts"`},
		{map[string]string{"WEB_FILES": "web/src/missing.ts"}, `web_files: no file at "web/src/missing.ts"`},
		{map[string]string{"WEB_FILES": "web/src/link.ts"}, `web_files: no file at "web/src/link.ts"`},
		{map[string]string{"WEB_FILES": strings.Join(twentyOne, ",")}, `web_files: at most 20 files, got 21`},
		{map[string]string{"GO_PACKAGES": strings.Repeat("a", 4097)}, `go_packages: longer than 4096 bytes`},
		{map[string]string{"WEB_FILES": strings.Repeat("a", 4097)}, `web_files: longer than 4096 bytes`},
		{map[string]string{"GO_PACKAGES": "internal/kernel", "LOOKBACK_DAYS": "abc"}, `lookback_days must be 1 to 30, got "abc"`},
	}
	for _, tt := range tests {
		t.Run(tt.stderr, func(t *testing.T) {
			res := runTargetsWith(t, tt.env)
			if res.code != 2 {
				t.Errorf("exit code = %d, want 2", res.code)
			}
			if res.stdout != "" {
				t.Errorf("stdout = %q, want none", res.stdout)
			}
			if res.stderr != tt.stderr+"\n" {
				t.Errorf("stderr = %q, want %q", res.stderr, tt.stderr+"\n")
			}
			if res.summaryWritten {
				t.Errorf("summary written on invalid input:\n%s", res.summary)
			}
		})
	}
}
