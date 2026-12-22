package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
)

const (
	issueTitle  = "Mutation survivors in access, security or money code"
	issueMarker = "<!-- upmo-mutation-triage -->"
)

var (
	runURLPattern = regexp.MustCompile(`^https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/actions/runs/[0-9]+$`)
	commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	unsafeCell    = regexp.MustCompile(`[^A-Za-z0-9_./ :-]`)
)

// openIssue is one open mutation-triage issue from the GitHub API.
type openIssue struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
}

// issueAction decides the one issue write: comment on the lowest open issue
// with the exact title, or create one. With no critical survivors it is
// none, and line is the summary sentence.
func issueAction(critical int, open []openIssue) (action string, number int, line string) {
	for _, o := range open {
		if o.Number > 0 && o.Title == issueTitle && (number == 0 || o.Number < number) {
			number = o.Number
		}
	}
	switch {
	case critical > 0 && number > 0:
		return "comment", number, ""
	case critical > 0:
		return "create", 0, ""
	case number > 0:
		return "none", number, fmt.Sprintf("No critical survivors. Open issue #%d left unchanged.", number)
	default:
		return "none", 0, "No critical survivors."
	}
}

// cleanCell replaces each rune outside [A-Za-z0-9_./ :-] with _, so a cell
// holds no mention, HTML, pipe or newline.
func cleanCell(s string) string {
	return unsafeCell.ReplaceAllString(s, "_")
}

// parseResult decodes one collect result. Empty means the part did not run.
// Anything malformed is an error, so report fails closed.
func parseResult(value, kind string) (*result, error) {
	if value == "" {
		return nil, nil
	}
	dec := json.NewDecoder(strings.NewReader(value))
	dec.DisallowUnknownFields()
	var res result
	if err := dec.Decode(&res); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("trailing data")
	}
	if res.Kind != kind || len(res.Targets) == 0 || len(res.Survivors) > maxSurvivors {
		return nil, errors.New("bad kind, targets or survivors")
	}
	for _, t := range res.Targets {
		if !slices.Contains([]string{statusDone, statusTimeout, statusBudget, statusError}, t.Status) {
			return nil, fmt.Errorf("bad status %q", t.Status)
		}
	}
	listed := 0
	for _, s := range res.Survivors {
		if !slices.Contains([]string{"", classAccess, classSecurity, classMoney}, s.Class) {
			return nil, fmt.Errorf("bad class %q", s.Class)
		}
		if s.Class != "" {
			listed++
		}
	}
	if listed > res.CriticalTotal || res.CriticalTotal > res.SurvivorsTotal || len(res.Survivors) > res.SurvivorsTotal {
		return nil, errors.New("totals do not match the survivors")
	}
	return &res, nil
}

// part is one named half of the run, nil when it did not run.
type part struct {
	name string
	res  *result
}

func criticalTable(parts []part) string {
	var b strings.Builder
	b.WriteString("| File | Line | Mutator | Class |\n| --- | --- | --- | --- |\n")
	var notes []string
	for _, p := range parts {
		if p.res == nil {
			continue
		}
		shown := 0
		for _, s := range p.res.Survivors {
			if s.Class != "" {
				shown++
				fmt.Fprintf(&b, "| %s | %d | %s | %s |\n", cleanCell(s.File), s.Line, cleanCell(s.Mutator), s.Class)
			}
		}
		if n := p.res.CriticalTotal - shown; n > 0 {
			notes = append(notes, fmt.Sprintf("Critical %s survivors past the %d row cap: %d.", p.name, maxSurvivors, n))
		}
	}
	if len(notes) > 0 {
		b.WriteString("\n" + strings.Join(notes, "\n") + "\n")
	}
	return b.String()
}

func summaryText(parts []part, critical, other int, line string) string {
	var b strings.Builder
	b.WriteString("## Mutation\n\n")
	b.WriteString("| Target | Status | Killed | Survived | Not covered | Timed out | Not viable |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- | --- |\n")
	for _, p := range parts {
		if p.res == nil {
			fmt.Fprintf(&b, "| %s | not run | - | - | - | - | - |\n", p.name)
			continue
		}
		for _, t := range p.res.Targets {
			fmt.Fprintf(&b, "| %s | %s | %d | %d | %d | %d | %d |\n",
				cleanCell(t.Target), t.Status, t.Killed, t.Survived, t.NotCovered, t.TimedOut, t.NotViable)
		}
	}
	if critical > 0 {
		b.WriteString("\n### Critical survivors\n\n" + criticalTable(parts))
	}
	fmt.Fprintf(&b, "\nOther survivors: %d.\n", other)
	if line != "" {
		b.WriteString("\n" + line + "\n")
	}
	return b.String()
}

// reportCmd checks the env, writes the issue body and appends the run
// summary, then prints the action=, number= and title= lines.
func reportCmd(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	fs.SetOutput(stderr)
	openPath := fs.String("open", "", "JSON list of open mutation-triage issues")
	bodyPath := fs.String("body", "", "file to write the issue body to")
	summaryPath := fs.String("summary", "", "file to append the Markdown summary to")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *openPath == "" || *bodyPath == "" || *summaryPath == "" {
		printf(stderr, "usage: mutation report -open path -body path -summary path\n")
		return 2
	}
	runURL, commit := getenv("RUN_URL"), getenv("COMMIT")
	if !runURLPattern.MatchString(runURL) {
		printf(stderr, "RUN_URL: invalid value %q\n", runURL)
		return 2
	}
	if !commitPattern.MatchString(commit) {
		printf(stderr, "COMMIT: invalid value %q\n", commit)
		return 2
	}
	goRes, err := parseResult(getenv("GO_RESULT"), "go")
	if err != nil {
		printf(stderr, "GO_RESULT: invalid result: %v\n", err)
		return 2
	}
	webRes, err := parseResult(getenv("WEB_RESULT"), "web")
	if err != nil {
		printf(stderr, "WEB_RESULT: invalid result: %v\n", err)
		return 2
	}
	var open []openIssue
	b, err := os.ReadFile(*openPath) //nolint:gosec // the workflow's open-issues path
	if err == nil {
		err = json.Unmarshal(b, &open)
	}
	if err != nil {
		printf(stderr, "open issues: invalid JSON: %v\n", err)
		return 2
	}
	parts := []part{{"go", goRes}, {"web", webRes}}
	critical, other := 0, 0
	for _, p := range parts {
		if p.res != nil {
			critical += p.res.CriticalTotal
			other += p.res.SurvivorsTotal - p.res.CriticalTotal
		}
	}
	action, number, line := issueAction(critical, open)
	body := issueMarker + "\n" + issueTitle + ".\n\nRun: " + runURL + "\nCommit: " + commit + "\n\n" + criticalTable(parts)
	if err := os.WriteFile(*bodyPath, []byte(body), 0o644); err != nil { //nolint:gosec // non-secret issue body read by the non-root runner host
		printf(stderr, "report: %v\n", err)
		return 2
	}
	if err := appendSummary(*summaryPath, summaryText(parts, critical, other, line)); err != nil {
		printf(stderr, "report: %v\n", err)
		return 2
	}
	shown := ""
	if action == "comment" {
		shown = fmt.Sprint(number)
	}
	printf(stdout, "action=%s\nnumber=%s\ntitle=%s\n", action, shown, issueTitle)
	return 0
}
