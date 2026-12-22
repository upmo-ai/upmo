// Command mutation picks the nightly mutation targets and runs gremlins on
// the changed Go files.
//
// Usage:
//
//	mutation targets -summary path
//	mutation run
//
// targets reads GO_PACKAGES, WEB_FILES and LOOKBACK_DAYS, prints the
// go_files= and web_files= lines and appends the Changed Targets summary to
// path. run reads MUTATE_GO_FILES and writes reports/mutation/go/.
//
// Exit codes: 0 ok, 1 failed check, 2 usage or invalid input.
package main

import (
	"fmt"
	"io"
	"os"
	"time"
)

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, time.Now, os.Stdout, os.Stderr))
}

// printf writes a diagnostic. A failed write to stdout or stderr leaves
// nowhere to report it, so the error is dropped.
func printf(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

// run executes one mutation command and returns the process exit code.
func run(args []string, getenv func(string) string, now func() time.Time, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printf(stderr, "usage: mutation targets -summary path | mutation run\n")
		return 2
	}
	switch args[0] {
	case "targets":
		return runTargets(args[1:], getenv, now(), stdout, stderr)
	case "run":
		return runMutants(args[1:], getenv, now, stdout, stderr)
	case "collect":
		return collectCmd(args[1:], stdout, stderr)
	case "report":
		return reportCmd(args[1:], getenv, stdout, stderr)
	default:
		printf(stderr, "mutation: unknown command %q\n", args[0])
		return 2
	}
}
