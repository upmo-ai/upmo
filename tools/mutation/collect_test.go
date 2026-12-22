package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// goResult4a is the collect output for Example 4.a, the Go fixture.
const goResult4a = `{"kind":"go","targets":[{"target":"internal/kernel","status":"done","killed":3,"survived":2,"not_covered":1,"timed_out":1,"not_viable":1}],` +
	`"survivors":[{"file":"internal/kernel/escrow.go","line":85,"mutator":"CONDITIONALS_NEGATION","class":"money"},` +
	`{"file":"internal/kernel/id.go","line":10,"mutator":"ARITHMETIC_BASE","class":""}],` +
	`"survivors_total":2,"critical_total":1,"survivors_dropped":0}`

// webResult4b is the collect output for Example 4.b, the Stryker fixture.
const webResult4b = `{"kind":"web","targets":[{"target":"web","status":"done","killed":4,"survived":2,"not_covered":1,"timed_out":1,"not_viable":1}],` +
	`"survivors":[{"file":"web/src/features/usage/format.ts","line":12,"mutator":"ConditionalExpression","class":"money"},` +
	`{"file":"web/src/App.tsx","line":5,"mutator":"StringLiteral","class":""}],` +
	`"survivors_total":2,"critical_total":1,"survivors_dropped":0}`

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name)) //nolint:gosec // fixed fixture name
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// runCollect runs collect in the working directory and checks it exits 0
// with exactly one output line.
func runCollect(t *testing.T, kind string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run([]string{"collect", "-kind", kind}, func(string) string { return "" }, time.Now, &stdout, &stderr)
	if code != 0 {
		t.Errorf("exit code = %d, want 0\nstderr: %s", code, &stderr)
	}
	out := stdout.String()
	if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
		t.Errorf("stdout is not one line: %q", out)
	}
	return out
}

func TestCollectGo(t *testing.T) {
	report := readFixture(t, "gremlins.json")
	t.Run("4.a", func(t *testing.T) {
		t.Chdir(t.TempDir())
		writeFile(t, "reports/mutation/go/runs.txt", "internal/kernel done 01-internal_kernel.json\n")
		writeFile(t, "reports/mutation/go/01-internal_kernel.json", report)
		if got, want := runCollect(t, "go"), "result="+goResult4a+"\n"; got != want {
			t.Errorf("stdout =\n%s\nwant\n%s", got, want)
		}
	})
	// Gremlins RUN TIMED OUT counts as timed out, like TIMED OUT.
	t.Run("run timed out", func(t *testing.T) {
		t.Chdir(t.TempDir())
		writeFile(t, "reports/mutation/go/runs.txt", "internal/kernel done 01-internal_kernel.json\n")
		writeFile(t, "reports/mutation/go/01-internal_kernel.json",
			strings.Replace(report, `"status": "TIMED OUT"`, `"status": "RUN TIMED OUT"`, 1))
		if got, want := runCollect(t, "go"), "result="+goResult4a+"\n"; got != want {
			t.Errorf("stdout =\n%s\nwant\n%s", got, want)
		}
	})
}

// A file_name joins the package from runs.txt; without one, the path is the
// part of id before the first colon.
func TestCollectGoPaths(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFile(t, "reports/mutation/go/runs.txt", "internal/kernel done 01-internal_kernel.json\n")
	writeFile(t, "reports/mutation/go/01-internal_kernel.json", `{"files":[
		{"file_name":"escrow.go","mutations":[{"id":"x","type":"INVERT_LOGICAL","status":"LIVED","line":7}]},
		{"file_name":"","mutations":[{"id":"internal/kernel/id.go:NewID:ARITHMETIC_BASE#1","type":"ARITHMETIC_BASE","status":"LIVED","line":3}]}]}`)
	want := `result={"kind":"go","targets":[{"target":"internal/kernel","status":"done","killed":0,"survived":2,"not_covered":0,"timed_out":0,"not_viable":0}],` +
		`"survivors":[{"file":"internal/kernel/escrow.go","line":7,"mutator":"INVERT_LOGICAL","class":"money"},` +
		`{"file":"internal/kernel/id.go","line":3,"mutator":"ARITHMETIC_BASE","class":""}],` +
		`"survivors_total":2,"critical_total":1,"survivors_dropped":0}` + "\n"
	if got := runCollect(t, "go"); got != want {
		t.Errorf("stdout =\n%s\nwant\n%s", got, want)
	}
}

func TestCollectWeb(t *testing.T) {
	report := readFixture(t, "stryker.json")
	t.Run("4.b", func(t *testing.T) {
		t.Chdir(t.TempDir())
		writeFile(t, "reports/mutation/web.json", report)
		if got, want := runCollect(t, "web"), "result="+webResult4b+"\n"; got != want {
			t.Errorf("stdout =\n%s\nwant\n%s", got, want)
		}
	})
	// Stryker RuntimeError counts as not viable, like CompileError.
	t.Run("runtime error", func(t *testing.T) {
		t.Chdir(t.TempDir())
		writeFile(t, "reports/mutation/web.json", strings.Replace(report, `"CompileError"`, `"RuntimeError"`, 1))
		if got, want := runCollect(t, "web"), "result="+webResult4b+"\n"; got != want {
			t.Errorf("stdout =\n%s\nwant\n%s", got, want)
		}
	})
}

func emptyResult(kind, target, status string) string {
	return fmt.Sprintf(`result={"kind":%q,"targets":[{"target":%q,"status":%q,"killed":0,"survived":0,"not_covered":0,"timed_out":0,"not_viable":0}],`+
		`"survivors":[],"survivors_total":0,"critical_total":0,"survivors_dropped":0}`+"\n", kind, target, status)
}

func TestCollectMissing(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"web timeout marker only", map[string]string{"reports/mutation/web.timeout": "\n"}, emptyResult("web", "web", "timeout")},
		{"web nothing", nil, emptyResult("web", "web", "error")},
		{"web invalid json", map[string]string{"reports/mutation/web.json": "{bad"}, emptyResult("web", "web", "error")},
		{"go no runs.txt", nil, emptyResult("go", "go", "error")},
		{"go budget", map[string]string{"reports/mutation/go/runs.txt": "internal/kernel budget 01-internal_kernel.json\n"},
			emptyResult("go", "internal/kernel", "budget")},
		{"go timeout", map[string]string{"reports/mutation/go/runs.txt": "internal/kernel timeout 01-internal_kernel.json\n"},
			emptyResult("go", "internal/kernel", "timeout")},
		{"go error", map[string]string{"reports/mutation/go/runs.txt": "internal/kernel error 01-internal_kernel.json\n"},
			emptyResult("go", "internal/kernel", "error")},
		{"go done, no report", map[string]string{"reports/mutation/go/runs.txt": "internal/kernel done 01-internal_kernel.json\n"},
			emptyResult("go", "internal/kernel", "error")},
		{"go done, invalid json", map[string]string{
			"reports/mutation/go/runs.txt":                "internal/kernel done 01-internal_kernel.json\n",
			"reports/mutation/go/01-internal_kernel.json": "{bad",
		}, emptyResult("go", "internal/kernel", "error")},
		{"go bad runs.txt line", map[string]string{"reports/mutation/go/runs.txt": "../etc done ../../x.json\n"},
			emptyResult("go", "go", "error")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			for p, body := range tt.files {
				writeFile(t, p, body)
			}
			kind := "go"
			if strings.HasPrefix(tt.name, "web") {
				kind = "web"
			}
			if got := runCollect(t, kind); got != tt.want {
				t.Errorf("stdout =\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}

func TestCollectCap(t *testing.T) {
	t.Chdir(t.TempDir())
	// 120 survivors in id.go come first in the report, then 30 in the money file escrow.go.
	mutants := func(file string, n int) []map[string]any {
		var out []map[string]any
		for i := range n {
			out = append(out, map[string]any{"id": fmt.Sprintf("internal/kernel/%s:F:ARITHMETIC_BASE#%d", file, i),
				"type": "ARITHMETIC_BASE", "status": "LIVED", "line": i + 1})
		}
		return out
	}
	report, err := json.Marshal(map[string]any{"files": []map[string]any{
		{"file_name": "id.go", "mutations": mutants("id.go", 120)},
		{"file_name": "escrow.go", "mutations": mutants("escrow.go", 30)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, "reports/mutation/go/runs.txt", "internal/kernel done 01-internal_kernel.json\n")
	writeFile(t, "reports/mutation/go/01-internal_kernel.json", string(report))
	out := runCollect(t, "go")
	var res result
	if err := json.Unmarshal([]byte(strings.TrimPrefix(strings.TrimSuffix(out, "\n"), "result=")), &res); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if len(res.Survivors) != 100 || res.SurvivorsTotal != 150 || res.CriticalTotal != 30 || res.SurvivorsDropped != 50 {
		t.Fatalf("listed %d, total %d, critical %d, dropped %d; want 100, 150, 30, 50",
			len(res.Survivors), res.SurvivorsTotal, res.CriticalTotal, res.SurvivorsDropped)
	}
	for i, s := range res.Survivors {
		wantFile, wantClass := "internal/kernel/id.go", ""
		if i < 30 {
			wantFile, wantClass = "internal/kernel/escrow.go", classMoney
		}
		if s.File != wantFile || s.Class != wantClass {
			t.Fatalf("survivor %d = %s %q, want %s %q", i, s.File, s.Class, wantFile, wantClass)
		}
	}
	if res.Targets[0].Survived != 150 {
		t.Errorf("survived = %d, want 150", res.Targets[0].Survived)
	}
}
