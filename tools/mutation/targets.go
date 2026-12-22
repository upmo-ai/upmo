package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	maxInputBytes = 4096
	maxPackages   = 8
	maxWebFiles   = 20
)

var (
	goPackagePattern = regexp.MustCompile(`^(cmd|internal|pkg|tools)(/[A-Za-z0-9_][A-Za-z0-9_.-]*)+$`)
	goFilePattern    = regexp.MustCompile(`^(cmd|internal|pkg|tools)(/[A-Za-z0-9_][A-Za-z0-9_.-]*)+\.go$`)
	webFilePattern   = regexp.MustCompile(`^web/src(/[A-Za-z0-9_][A-Za-z0-9_.-]*)+\.(ts|tsx)$`)
	lookbackPattern  = regexp.MustCompile(`^[1-9][0-9]?$`)
)

// splitInput splits an input on spaces, tabs, newlines and commas and drops
// duplicates, keeping the first of each.
func splitInput(s string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == ','
	}) {
		if !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

func hasSegment(p, seg string) bool {
	return slices.Contains(strings.Split(p, "/"), seg)
}

func regularFile(p string) bool {
	info, err := os.Lstat(p)
	return err == nil && info.Mode().IsRegular()
}

// goPackageValid reports whether dir has the form of a mutable package.
func goPackageValid(dir string) bool {
	return goPackagePattern.MatchString(dir) && !hasSegment(dir, "testdata") &&
		dir != "internal/testutil" && !strings.HasPrefix(dir, "internal/testutil/")
}

// goFileValid reports whether p has the form of a mutable Go file.
func goFileValid(p string) bool {
	return goFilePattern.MatchString(p) && !strings.HasSuffix(p, "_test.go") && goPackageValid(path.Dir(p))
}

// webFileValid reports whether p has the form of a mutable web file.
func webFileValid(p string) bool {
	return webFilePattern.MatchString(p) && !strings.HasSuffix(p, ".test.ts") &&
		!strings.HasSuffix(p, ".test.tsx") && !strings.HasSuffix(p, ".d.ts") && p != "web/src/test-setup.ts"
}

// parseLookback returns the lookback in days; empty means 1.
func parseLookback(s string) (int, error) {
	if s == "" {
		return 1, nil
	}
	n, err := strconv.Atoi(s)
	if !lookbackPattern.MatchString(s) || err != nil || n < 1 || n > 30 {
		return 0, fmt.Errorf("lookback_days must be 1 to 30, got %q", s)
	}
	return n, nil
}

// goPackage is one Go target: a directory and its selected files.
type goPackage struct {
	dir   string
	files []string
	class string
}

// selection is the picked targets, in order, and what was left out.
type selection struct {
	goPackages []goPackage
	webFiles   []string // repo-relative
	droppedGo  []string
	droppedWeb []string
	skipped    int
}

// packageFiles lists the eligible Go files directly in dir, in byte order.
func packageFiles(dir string) []string {
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var files []string
	for _, e := range entries {
		p := dir + "/" + e.Name()
		if e.Type().IsRegular() && goFileValid(p) {
			files = append(files, p)
		}
	}
	return files
}

// pickExplicit validates the dispatch inputs and selects every eligible file
// of each named package and each named web file.
func pickExplicit(goIn, webIn string) (selection, error) {
	var sel selection
	for _, in := range []struct{ name, value string }{{"go_packages", goIn}, {"web_files", webIn}} {
		if len(in.value) > maxInputBytes {
			return sel, fmt.Errorf("%s: longer than %d bytes", in.name, maxInputBytes)
		}
	}
	pkgs := splitInput(goIn)
	for _, p := range pkgs {
		if !goPackageValid(p) {
			return sel, fmt.Errorf("go_packages: invalid package %q", p)
		}
	}
	if len(pkgs) > maxPackages {
		return sel, fmt.Errorf("go_packages: at most %d packages, got %d", maxPackages, len(pkgs))
	}
	for _, p := range pkgs {
		files := packageFiles(p)
		if len(files) == 0 {
			return sel, fmt.Errorf("go_packages: no Go source in %q", p)
		}
		sel.goPackages = append(sel.goPackages, newGoPackage(p, files))
	}
	web := splitInput(webIn)
	for _, f := range web {
		if !webFileValid(f) {
			return sel, fmt.Errorf("web_files: invalid file %q", f)
		}
	}
	if len(web) > maxWebFiles {
		return sel, fmt.Errorf("web_files: at most %d files, got %d", maxWebFiles, len(web))
	}
	for _, f := range web {
		if !regularFile(f) {
			return sel, fmt.Errorf("web_files: no file at %q", f)
		}
	}
	sel.webFiles = web
	sortSelection(&sel)
	return sel, nil
}

func newGoPackage(dir string, files []string) goPackage {
	slices.Sort(files)
	pkg := goPackage{dir: dir, files: files}
	for _, f := range files {
		if c := classify(f); c != "" {
			pkg.class = c
			break
		}
	}
	return pkg
}

// pickLookback selects the changed eligible files, then drops the targets
// past the caps.
func pickLookback(changed []string) selection {
	var sel selection
	byDir := map[string][]string{}
	var dirs []string
	for _, p := range changed {
		switch {
		case goFileValid(p) && regularFile(p):
			dir := path.Dir(p)
			if _, ok := byDir[dir]; !ok {
				dirs = append(dirs, dir)
			}
			byDir[dir] = append(byDir[dir], p)
		case webFileValid(p) && regularFile(p):
			sel.webFiles = append(sel.webFiles, p)
		default:
			sel.skipped++
		}
	}
	for _, d := range dirs {
		sel.goPackages = append(sel.goPackages, newGoPackage(d, byDir[d]))
	}
	sortSelection(&sel)
	if len(sel.goPackages) > maxPackages {
		for _, p := range sel.goPackages[maxPackages:] {
			sel.droppedGo = append(sel.droppedGo, p.dir)
		}
		sel.goPackages = sel.goPackages[:maxPackages]
	}
	if len(sel.webFiles) > maxWebFiles {
		sel.droppedWeb = slices.Clone(sel.webFiles[maxWebFiles:])
		sel.webFiles = sel.webFiles[:maxWebFiles]
	}
	return sel
}

// sortSelection puts critical targets first, then byte order of the path.
func sortSelection(sel *selection) {
	slices.SortStableFunc(sel.goPackages, func(a, b goPackage) int {
		return compareTargets(a.class, b.class, a.dir, b.dir)
	})
	slices.SortStableFunc(sel.webFiles, func(a, b string) int {
		return compareTargets(classify(a), classify(b), a, b)
	})
}

func compareTargets(classA, classB, a, b string) int {
	if (classA == "") != (classB == "") {
		if classA != "" {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

// changedPaths lists the paths changed on the first-parent line of HEAD by
// commits at or after since, merges diffed against their first parent.
func changedPaths(since time.Time) ([]string, error) {
	// Fixed arguments and a formatted time, never a shell.
	cmd := exec.Command("git", "log", "--first-parent", "--diff-merges=first-parent", //nolint:gosec
		"--since="+since.Format(time.RFC3339), "--name-only", "--no-renames", "--pretty=format:", "HEAD", "--")
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git log: %w: %s", err, strings.TrimSpace(errOut.String()))
	}
	var paths []string
	for _, line := range strings.Split(out.String(), "\n") {
		if line != "" && !slices.Contains(paths, line) {
			paths = append(paths, line)
		}
	}
	return paths, nil
}

// runTargets prints the go_files and web_files lines and appends the
// Changed Targets summary to the -summary file.
func runTargets(args []string, getenv func(string) string, now time.Time, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("targets", flag.ContinueOnError)
	fs.SetOutput(stderr)
	summaryPath := fs.String("summary", "", "file to append the Markdown summary to")
	if err := fs.Parse(args); err != nil || *summaryPath == "" || fs.NArg() != 0 {
		printf(stderr, "usage: mutation targets -summary path\n")
		return 2
	}
	days, err := parseLookback(getenv("LOOKBACK_DAYS"))
	if err != nil {
		printf(stderr, "%v\n", err)
		return 2
	}
	goIn, webIn := getenv("GO_PACKAGES"), getenv("WEB_FILES")
	var sel selection
	var mode string
	if len(splitInput(goIn)) > 0 || len(splitInput(webIn)) > 0 || len(goIn) > maxInputBytes || len(webIn) > maxInputBytes {
		if sel, err = pickExplicit(goIn, webIn); err != nil {
			printf(stderr, "%v\n", err)
			return 2
		}
		mode = "Mode: explicit (workflow_dispatch inputs)."
	} else {
		since := now.UTC().Truncate(time.Second).Add(-time.Duration(days) * 24 * time.Hour)
		changed, err := changedPaths(since)
		if err != nil {
			printf(stderr, "targets: %v\n", err)
			return 2
		}
		sel = pickLookback(changed)
		mode = fmt.Sprintf("Mode: lookback, lookback_days=%d, since %s.", days, since.Format(time.RFC3339))
	}
	if err := appendSummary(*summaryPath, summary(mode, sel)); err != nil {
		printf(stderr, "targets: %v\n", err)
		return 2
	}
	var goFiles, webFiles []string
	for _, p := range sel.goPackages {
		goFiles = append(goFiles, p.files...)
	}
	for _, f := range sel.webFiles {
		webFiles = append(webFiles, strings.TrimPrefix(f, "web/"))
	}
	printf(stdout, "go_files=%s\nweb_files=%s\n", strings.Join(goFiles, " "), strings.Join(webFiles, ","))
	return 0
}

// summary renders the Changed Targets summary. Every path in it passed the
// allowlist patterns, so it holds no Markdown or HTML syntax.
func summary(mode string, sel selection) string {
	var b strings.Builder
	b.WriteString("## Changed Targets\n\n" + mode + "\n\n")
	if len(sel.goPackages) == 0 && len(sel.webFiles) == 0 {
		b.WriteString("Nothing to mutate.\n")
	} else {
		b.WriteString("| Kind | Target | Class |\n| --- | --- | --- |\n")
		for _, p := range sel.goPackages {
			for _, f := range p.files {
				fmt.Fprintf(&b, "| Go | %s | %s |\n", f, classCell(classify(f)))
			}
		}
		for _, f := range sel.webFiles {
			fmt.Fprintf(&b, "| Web | %s | %s |\n", f, classCell(classify(f)))
		}
	}
	var notes []string
	if len(sel.droppedGo) > 0 {
		notes = append(notes, fmt.Sprintf("Dropped by the %d package cap: %s.", maxPackages, strings.Join(sel.droppedGo, ", ")))
	}
	if len(sel.droppedWeb) > 0 {
		notes = append(notes, fmt.Sprintf("Dropped by the %d file cap: %s.", maxWebFiles, strings.Join(sel.droppedWeb, ", ")))
	}
	if sel.skipped > 0 {
		notes = append(notes, fmt.Sprintf("Skipped %d changed paths outside the allowlist.", sel.skipped))
	}
	if len(notes) > 0 {
		b.WriteString("\n" + strings.Join(notes, "\n") + "\n")
	}
	return b.String()
}

func classCell(class string) string {
	if class == "" {
		return "-"
	}
	return class
}

func appendSummary(p, text string) error {
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644) //nolint:gosec // non-secret workflow summary read by the non-root runner host
	if err != nil {
		return err
	}
	_, werr := f.WriteString(text)
	return errors.Join(werr, f.Close())
}
