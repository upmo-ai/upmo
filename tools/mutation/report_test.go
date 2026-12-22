package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	testRunURL = "https://github.com/upmo-ai/upmo/actions/runs/123"
	testCommit = "0123456789abcdef0123456789abcdef01234567"
)

// reportRun is one report call in a temp dir.
type reportRun struct {
	code                  int
	stdout, stderr        string
	body, summary, bodyAt string
}

func runReport(t *testing.T, env map[string]string, open string) reportRun {
	t.Helper()
	dir := t.TempDir()
	openPath := filepath.Join(dir, "open-issues.json")
	writeFile(t, openPath, open)
	bodyPath := filepath.Join(dir, "issue.md")
	summaryPath := filepath.Join(dir, "summary.md")
	var stdout, stderr bytes.Buffer
	code := run([]string{"report", "-open", openPath, "-body", bodyPath, "-summary", summaryPath},
		func(k string) string { return env[k] }, time.Now, &stdout, &stderr)
	body, _ := os.ReadFile(bodyPath)       //nolint:gosec // test temp file
	summary, _ := os.ReadFile(summaryPath) //nolint:gosec // test temp file
	return reportRun{code: code, stdout: stdout.String(), stderr: stderr.String(),
		body: string(body), summary: string(summary), bodyAt: bodyPath}
}

func validEnv(goResult, webResult string) map[string]string {
	return map[string]string{"GO_RESULT": goResult, "WEB_RESULT": webResult, "RUN_URL": testRunURL, "COMMIT": testCommit}
}

func TestReportCreate(t *testing.T) {
	r := runReport(t, validEnv(goResult4a, ""), "[]")
	if r.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstderr: %s", r.code, r.stderr)
	}
	wantWorldReadable(t, r.bodyAt)
	wantWorldReadable(t, filepath.Join(filepath.Dir(r.bodyAt), "summary.md"))
	for _, want := range []string{
		"## Mutation\n",
		"| Target | Status | Killed | Survived | Not covered | Timed out | Not viable |\n",
		"| internal/kernel | done | 3 | 2 | 1 | 1 | 1 |\n",
		"| web | not run | - | - | - | - | - |\n",
		"### Critical survivors\n",
		"| internal/kernel/escrow.go | 85 | CONDITIONALS_NEGATION | money |\n",
		"Other survivors: 1.\n",
	} {
		if !strings.Contains(r.summary, want) {
			t.Errorf("summary does not contain %q\nsummary:\n%s", want, r.summary)
		}
	}
	if strings.Contains(r.summary, "id.go") {
		t.Errorf("summary lists a non-critical survivor:\n%s", r.summary)
	}
	if !strings.HasPrefix(r.body, "<!-- upmo-mutation-triage -->\n") {
		t.Errorf("body does not start with the marker:\n%s", r.body)
	}
	for _, want := range []string{
		"Run: " + testRunURL + "\n",
		"Commit: " + testCommit + "\n",
		"| internal/kernel/escrow.go | 85 | CONDITIONALS_NEGATION | money |\n",
	} {
		if !strings.Contains(r.body, want) {
			t.Errorf("body does not contain %q\nbody:\n%s", want, r.body)
		}
	}
	if want := "action=create\nnumber=\ntitle=Mutation survivors in access, security or money code\n"; r.stdout != want {
		t.Errorf("stdout = %q, want %q", r.stdout, want)
	}
}

func TestIssueAction(t *testing.T) {
	title := issueTitle
	tests := []struct {
		name     string
		critical int
		open     []openIssue
		action   string
		number   int
		line     string
	}{
		{"create", 1, nil, "create", 0, ""},
		{"comment on lowest exact title", 1, []openIssue{{7, title}, {3, title}, {2, "Other"}}, "comment", 3, ""},
		{"none, issue left", 0, []openIssue{{3, title}}, "none", 3, "No critical survivors. Open issue #3 left unchanged."},
		{"none", 0, nil, "none", 0, "No critical survivors."},
		{"numbers <= 0 ignored", 1, []openIssue{{0, title}, {-4, title}}, "create", 0, ""},
		{"none, numbers <= 0 ignored", 0, []openIssue{{0, title}}, "none", 0, "No critical survivors."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			action, number, line := issueAction(tt.critical, tt.open)
			if action != tt.action || number != tt.number || line != tt.line {
				t.Errorf("issueAction = %q, %d, %q; want %q, %d, %q", action, number, line, tt.action, tt.number, tt.line)
			}
		})
	}
	t.Run("report with no critical survivors", func(t *testing.T) {
		noCritical := strings.Replace(goResult4a, `"class":"money"`, `"class":""`, 1)
		noCritical = strings.Replace(noCritical, `"critical_total":1`, `"critical_total":0`, 1)
		r := runReport(t, validEnv(noCritical, ""), `[{"number":3,"title":"`+title+`"}]`)
		if r.code != 0 {
			t.Fatalf("exit code = %d, want 0\nstderr: %s", r.code, r.stderr)
		}
		if !strings.Contains(r.summary, "No critical survivors. Open issue #3 left unchanged.\n") {
			t.Errorf("summary:\n%s", r.summary)
		}
		if strings.Contains(r.summary, "### Critical survivors") {
			t.Errorf("summary has a critical table:\n%s", r.summary)
		}
		if want := "action=none\nnumber=\ntitle=" + title + "\n"; r.stdout != want {
			t.Errorf("stdout = %q, want %q", r.stdout, want)
		}
	})
	t.Run("report comment", func(t *testing.T) {
		r := runReport(t, validEnv("", webResult4b), `[{"number":7,"title":"`+title+`"},{"number":3,"title":"`+title+`"}]`)
		if want := "action=comment\nnumber=3\ntitle=" + title + "\n"; r.stdout != want {
			t.Errorf("stdout = %q, want %q\nstderr: %s", r.stdout, want, r.stderr)
		}
		if !strings.Contains(r.summary, "| go | not run | - | - | - | - | - |\n") ||
			!strings.Contains(r.summary, "| web/src/features/usage/format.ts | 12 | ConditionalExpression | money |\n") {
			t.Errorf("summary:\n%s", r.summary)
		}
	})
}

func TestReportCleansCells(t *testing.T) {
	if got := cleanCell("x|<b>@team"); got != "x__b__team" {
		t.Errorf(`cleanCell("x|<b>@team") = %q, want "x__b__team"`, got)
	}
	if got := cleanCell("a\nb.go"); got != "a_b.go" {
		t.Errorf(`cleanCell("a\nb.go") = %q, want "a_b.go"`, got)
	}
	res := `{"kind":"go","targets":[{"target":"internal/kernel","status":"done","killed":0,"survived":1,"not_covered":0,"timed_out":0,"not_viable":0}],` +
		`"survivors":[{"file":"a\nb.go","line":1,"mutator":"x|<b>@team","class":"money"}],"survivors_total":1,"critical_total":1,"survivors_dropped":0}`
	r := runReport(t, validEnv(res, ""), "[]")
	if r.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstderr: %s", r.code, r.stderr)
	}
	for _, out := range []string{r.summary, r.body} {
		if !strings.Contains(out, "| a_b.go | 1 | x__b__team | money |\n") || strings.Contains(out, "<b>") || strings.Contains(out, "@team") {
			t.Errorf("cells not cleaned:\n%s", out)
		}
	}
}

func TestReportRejectsBadEnv(t *testing.T) {
	tests := []struct {
		name   string
		env    map[string]string
		open   string
		stderr string
	}{
		{"run url", map[string]string{"GO_RESULT": goResult4a, "RUN_URL": "https://evil.example/x", "COMMIT": testCommit}, "[]",
			`RUN_URL: invalid value "https://evil.example/x"`},
		{"commit", map[string]string{"GO_RESULT": goResult4a, "RUN_URL": testRunURL, "COMMIT": "abc"}, "[]",
			`COMMIT: invalid value "abc"`},
		{"go result", validEnv("{bad", ""), "[]", "GO_RESULT: invalid result"},
		{"web status", validEnv("", strings.Replace(webResult4b, `"status":"done"`, `"status":"weird"`, 1)), "[]", "WEB_RESULT: invalid result"},
		{"go result kind", validEnv(webResult4b, ""), "[]", "GO_RESULT: invalid result"},
		{"open issues", validEnv(goResult4a, ""), "{bad", "open issues: invalid JSON"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := runReport(t, tt.env, tt.open)
			if r.code != 2 {
				t.Errorf("exit code = %d, want 2", r.code)
			}
			if _, err := os.Stat(r.bodyAt); err == nil {
				t.Error("body file written")
			}
			if strings.Contains(r.stdout, "action=") {
				t.Errorf("stdout = %q, has an action line", r.stdout)
			}
			if !strings.HasPrefix(r.stderr, tt.stderr) {
				t.Errorf("stderr = %q, want prefix %q", r.stderr, tt.stderr)
			}
		})
	}
}
