package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	statusDone    = "done"
	statusTimeout = "timeout"
	statusBudget  = "budget"
	statusError   = "error"
)

const (
	goBudget        = 22 * time.Minute
	packageLimit    = 10 * time.Minute
	minLimit        = time.Minute
	goReportDir     = "reports/mutation/go"
	gremlinsMod     = "tools/mutation/gremlins.mod"
	gremlinsWorkers = "2"
)

// nextLimit is the time the next package gets: at most packageLimit, and 0
// (status budget) when less than minLimit remains.
func nextLimit(remaining time.Duration) time.Duration {
	if remaining < minLimit {
		return 0
	}
	return min(packageLimit, remaining)
}

// exitCode fails the run only on a tool error. Survivors, timeouts and a
// spent budget stay green.
func exitCode(statuses []string) int {
	if slices.Contains(statuses, statusError) {
		return 1
	}
	return 0
}

// buildExcludeArgs returns one --exclude-files=<regexp> per direct non-test
// .go file of pkg that is not selected and per direct subdirectory, so
// gremlins mutates only the selected files. Gremlins v0.10.0 matches the
// path relative to the walked package directory; the optional pkg prefix
// also matches the repo-relative path.
func buildExcludeArgs(pkg string, selected []string) ([]string, error) {
	entries, err := os.ReadDir(pkg)
	if err != nil {
		return nil, err
	}
	prefix := "^(?:" + regexp.QuoteMeta(pkg+"/") + ")?"
	var args []string
	for _, e := range entries {
		name := e.Name()
		switch {
		case e.IsDir():
			args = append(args, "--exclude-files="+prefix+regexp.QuoteMeta(name+"/"))
		case strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") && !slices.Contains(selected, pkg+"/"+name):
			args = append(args, "--exclude-files="+prefix+regexp.QuoteMeta(name)+"$")
		}
	}
	return args, nil
}

// runMutants runs gremlins once per package of MUTATE_GO_FILES within the
// budget and writes the reports and runs.txt (one "<package> <status>
// <report>" line per package) to reports/mutation/go/.
func runMutants(args []string, getenv func(string) string, now func() time.Time, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		printf(stderr, "usage: mutation run\n")
		return 2
	}
	files := splitInput(getenv("MUTATE_GO_FILES"))
	if len(files) == 0 {
		printf(stderr, "MUTATE_GO_FILES is empty\n")
		return 2
	}
	var dirs []string
	byDir := map[string][]string{}
	for _, f := range files {
		if !goFileValid(f) || !regularFile(f) {
			printf(stderr, "MUTATE_GO_FILES: invalid file %q\n", f)
			return 2
		}
		d := path.Dir(f)
		if _, ok := byDir[d]; !ok {
			dirs = append(dirs, d)
		}
		byDir[d] = append(byDir[d], f)
	}
	// Clear the reports of an earlier run so collect never reads stale ones.
	if err := os.RemoveAll(goReportDir); err != nil {
		printf(stderr, "run: %v\n", err)
		return 2
	}
	if err := os.MkdirAll(goReportDir, 0o755); err != nil { //nolint:gosec // non-secret mutation report directory
		printf(stderr, "run: %v\n", err)
		return 2
	}
	start := now()
	var statuses []string
	for i, dir := range dirs {
		report := fmt.Sprintf("%02d-%s.json", i+1, strings.ReplaceAll(dir, "/", "_"))
		status := statusBudget
		if limit := nextLimit(goBudget - now().Sub(start)); limit > 0 {
			status = gremlins(dir, byDir[dir], goReportDir+"/"+report, limit, stdout, stderr)
		}
		printf(stdout, "mutation: %s %s\n", dir, status)
		statuses = append(statuses, status)
		if err := appendLine(goReportDir+"/runs.txt", dir+" "+status+" "+report); err != nil {
			printf(stderr, "run: %v\n", err)
			return 2
		}
	}
	return exitCode(statuses)
}

// gremlins mutates the selected files of one package and returns its status.
// It runs in its own process group, which is killed whole at the limit so no
// go test child outlives it.
func gremlins(dir string, selected []string, output string, limit time.Duration, stdout, stderr io.Writer) string {
	exclude, err := buildExcludeArgs(dir, selected)
	if err != nil {
		printf(stderr, "run: %s: %v\n", dir, err)
		return statusError
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	args := []string{"tool", "-modfile=" + gremlinsMod, "gremlins", "unleash",
		"--tags", "integration", "--workers", gremlinsWorkers, "--output", output}
	args = append(args, exclude...)
	args = append(args, "./"+dir)
	// dir and every exclude pattern come from validated paths, passed as arguments.
	cmd := exec.CommandContext(ctx, "go", args...) //nolint:gosec
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 10 * time.Second
	err = cmd.Run()
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		printf(stderr, "run: %s: stopped at the %v limit\n", dir, limit)
		return statusTimeout
	case err != nil:
		printf(stderr, "run: %s: gremlins: %v\n", dir, err)
		return statusError
	}
	return statusDone
}

func appendLine(p, line string) error {
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644) //nolint:gosec // non-secret mutation run index
	if err != nil {
		return err
	}
	_, werr := f.WriteString(line + "\n")
	return errors.Join(werr, f.Close())
}
