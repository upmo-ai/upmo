package main

import (
	"cmp"
	"encoding/json"
	"flag"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
)

const (
	maxSurvivors     = 100
	webReport        = "reports/mutation/web.json"
	webTimeoutMarker = "reports/mutation/web.timeout"
)

// reportNamePattern is the report file name run writes to runs.txt.
var reportNamePattern = regexp.MustCompile(`^[0-9]{2}-[A-Za-z0-9_.-]+\.json$`)

// target is one row of the results table: a Go package or the web part.
type target struct {
	Target     string `json:"target"`
	Status     string `json:"status"`
	Killed     int    `json:"killed"`
	Survived   int    `json:"survived"`
	NotCovered int    `json:"not_covered"`
	TimedOut   int    `json:"timed_out"`
	NotViable  int    `json:"not_viable"`
}

type survivor struct {
	File    string `json:"file"`
	Line    int    `json:"line"`
	Mutator string `json:"mutator"`
	Class   string `json:"class"`
}

// result is what collect prints for one part and report reads back.
type result struct {
	Kind             string     `json:"kind"`
	Targets          []target   `json:"targets"`
	Survivors        []survivor `json:"survivors"`
	SurvivorsTotal   int        `json:"survivors_total"`
	CriticalTotal    int        `json:"critical_total"`
	SurvivorsDropped int        `json:"survivors_dropped"`
}

// Buckets a mutant status counts in. A status not listed (gremlins ERRORED,
// FLAKY, SKIPPED, Stryker Ignored) counts nowhere.
const (
	bucketKilled     = "killed"
	bucketSurvived   = "survived"
	bucketNotCovered = "not covered"
	bucketTimedOut   = "timed out"
	bucketNotViable  = "not viable"
)

var gremlinsBuckets = map[string]string{
	"KILLED":        bucketKilled,
	"LIVED":         bucketSurvived,
	"NOT COVERED":   bucketNotCovered,
	"TIMED OUT":     bucketTimedOut,
	"RUN TIMED OUT": bucketTimedOut,
	"NOT VIABLE":    bucketNotViable,
}

var strykerBuckets = map[string]string{
	"Killed":       bucketKilled,
	"Survived":     bucketSurvived,
	"NoCoverage":   bucketNotCovered,
	"Timeout":      bucketTimedOut,
	"CompileError": bucketNotViable,
	"RuntimeError": bucketNotViable,
}

// gremlinsReport is the part of a gremlins v0.10.0 JSON report collect reads.
type gremlinsReport struct {
	Files []struct {
		FileName  string `json:"file_name"`
		Mutations []struct {
			ID     string `json:"id"`
			Type   string `json:"type"`
			Status string `json:"status"`
			Line   int    `json:"line"`
		} `json:"mutations"`
	} `json:"files"`
}

// strykerReport is the part of a Stryker mutation-testing-report-schema
// JSON report collect reads. Files are keyed relative to web/.
type strykerReport struct {
	Files map[string]struct {
		Mutants []struct {
			MutatorName string `json:"mutatorName"`
			Status      string `json:"status"`
			Location    struct {
				Start struct {
					Line int `json:"line"`
				} `json:"start"`
			} `json:"location"`
		} `json:"mutants"`
	} `json:"files"`
}

// count adds one mutant to t and reports whether it survived.
func (t *target) count(bucket string) bool {
	switch bucket {
	case bucketKilled:
		t.Killed++
	case bucketSurvived:
		t.Survived++
		return true
	case bucketNotCovered:
		t.NotCovered++
	case bucketTimedOut:
		t.TimedOut++
	case bucketNotViable:
		t.NotViable++
	}
	return false
}

func readJSON(p string, v any) error {
	b, err := os.ReadFile(p) //nolint:gosec // fixed report paths under reports/mutation
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// collectGo reads runs.txt and each package report. A malformed runs.txt
// gives one error row named go.
func collectGo() result {
	data, err := os.ReadFile(goReportDir + "/runs.txt")
	if err != nil {
		return failed("go", "go")
	}
	var targets []target
	var survivors []survivor
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || !goPackageValid(f[0]) ||
			!slices.Contains([]string{statusDone, statusTimeout, statusBudget, statusError}, f[1]) ||
			!reportNamePattern.MatchString(f[2]) {
			return failed("go", "go")
		}
		t := target{Target: f[0], Status: f[1]}
		var rep gremlinsReport
		if err := readJSON(goReportDir+"/"+f[2], &rep); err != nil {
			// A finished package must leave a readable report.
			if t.Status == statusDone {
				t.Status = statusError
			}
		}
		for _, file := range rep.Files {
			for _, m := range file.Mutations {
				p := f[0] + "/" + file.FileName
				if file.FileName == "" {
					p, _, _ = strings.Cut(m.ID, ":")
				}
				if t.count(gremlinsBuckets[m.Status]) {
					survivors = append(survivors, survivor{File: p, Line: m.Line, Mutator: m.Type, Class: classify(p)})
				}
			}
		}
		targets = append(targets, t)
	}
	return finish("go", targets, survivors)
}

// collectWeb reads the Stryker report. The timeout marker from mutate-web
// wins over a missing report.
func collectWeb() result {
	if _, err := os.Stat(webTimeoutMarker); err == nil {
		return finish("web", []target{{Target: "web", Status: statusTimeout}}, nil)
	}
	var rep strykerReport
	if err := readJSON(webReport, &rep); err != nil {
		return failed("web", "web")
	}
	t := target{Target: "web", Status: statusDone}
	var survivors []survivor
	for _, name := range slices.Sorted(maps.Keys(rep.Files)) {
		p := "web/" + name
		for _, m := range rep.Files[name].Mutants {
			if t.count(strykerBuckets[m.Status]) {
				survivors = append(survivors, survivor{File: p, Line: m.Location.Start.Line, Mutator: m.MutatorName, Class: classify(p)})
			}
		}
	}
	return finish("web", []target{t}, survivors)
}

func failed(kind, name string) result {
	return finish(kind, []target{{Target: name, Status: statusError}}, nil)
}

// finish puts critical survivors first, then file, line and mutator, and
// keeps the first maxSurvivors.
func finish(kind string, targets []target, survivors []survivor) result {
	slices.SortStableFunc(survivors, func(a, b survivor) int {
		if (a.Class == "") != (b.Class == "") {
			if a.Class != "" {
				return -1
			}
			return 1
		}
		return cmp.Or(strings.Compare(a.File, b.File), cmp.Compare(a.Line, b.Line), strings.Compare(a.Mutator, b.Mutator))
	})
	res := result{Kind: kind, Targets: targets, Survivors: []survivor{}, SurvivorsTotal: len(survivors)}
	for _, s := range survivors {
		if s.Class != "" {
			res.CriticalTotal++
		}
	}
	res.Survivors = append(res.Survivors, survivors[:min(len(survivors), maxSurvivors)]...)
	res.SurvivorsDropped = res.SurvivorsTotal - len(res.Survivors)
	return res
}

// collectCmd prints result=<one-line JSON>. A tool error is a status in the
// result, never a failed exit, so the workflow always gets an output.
func collectCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("collect", flag.ContinueOnError)
	fs.SetOutput(stderr)
	kind := fs.String("kind", "", "go or web")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || (*kind != "go" && *kind != "web") {
		printf(stderr, "usage: mutation collect -kind go|web\n")
		return 2
	}
	res := collectWeb
	if *kind == "go" {
		res = collectGo
	}
	b, err := json.Marshal(res())
	if err != nil {
		printf(stderr, "collect: %v\n", err)
		return 2
	}
	printf(stdout, "result=%s\n", b)
	return 0
}
