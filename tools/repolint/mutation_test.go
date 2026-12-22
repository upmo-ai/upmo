package main

import (
	"encoding/json"
	"maps"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const mutationWorkflowPath = ".github/workflows/mutation.yml"

type mutationStep struct {
	Name string            `yaml:"name"`
	ID   string            `yaml:"id"`
	If   string            `yaml:"if"`
	Uses string            `yaml:"uses"`
	With map[string]any    `yaml:"with"`
	Env  map[string]string `yaml:"env"`
	Run  string            `yaml:"run"`
}

type mutationJob struct {
	Name        string            `yaml:"name"`
	Uses        string            `yaml:"uses"`
	Needs       any               `yaml:"needs"`
	If          string            `yaml:"if"`
	Timeout     int               `yaml:"timeout-minutes"`
	Permissions map[string]string `yaml:"permissions"`
	Outputs     map[string]string `yaml:"outputs"`
	Steps       []mutationStep    `yaml:"steps"`
}

type mutationWorkflow struct {
	Name string `yaml:"name"`
	On   struct {
		Schedule []struct {
			Cron string `yaml:"cron"`
		} `yaml:"schedule"`
		WorkflowDispatch struct {
			Inputs map[string]struct {
				Type     string  `yaml:"type"`
				Required *bool   `yaml:"required"`
				Default  *string `yaml:"default"`
			} `yaml:"inputs"`
		} `yaml:"workflow_dispatch"`
	} `yaml:"on"`
	Permissions map[string]string `yaml:"permissions"`
	Defaults    struct {
		Run struct {
			Shell string `yaml:"shell"`
		} `yaml:"run"`
	} `yaml:"defaults"`
	Env         map[string]string `yaml:"env"`
	Concurrency struct {
		Group            string `yaml:"group"`
		CancelInProgress *bool  `yaml:"cancel-in-progress"`
	} `yaml:"concurrency"`
	Jobs map[string]mutationJob `yaml:"jobs"`
}

func parseMutationWorkflow(t *testing.T) (mutationWorkflow, *yaml.Node) {
	t.Helper()
	data := readRepoFile(t, mutationWorkflowPath)
	var wf mutationWorkflow
	if err := yaml.Unmarshal(data, &wf); err != nil {
		t.Fatal(err)
	}
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	return wf, &root
}

// walkScalars calls visit with the key path of every scalar in n.
func walkScalars(n *yaml.Node, path []string, visit func(path []string, value string)) {
	switch n.Kind {
	case yaml.DocumentNode:
		for _, c := range n.Content {
			walkScalars(c, path, visit)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			walkScalars(n.Content[i+1], append(slices.Clone(path), n.Content[i].Value), visit)
		}
	case yaml.SequenceNode:
		for i, c := range n.Content {
			walkScalars(c, append(slices.Clone(path), strconv.Itoa(i)), visit)
		}
	case yaml.ScalarNode:
		visit(path, n.Value)
	case yaml.AliasNode:
		walkScalars(n.Alias, path, visit)
	}
}

// stepEnv reports the job and step name when path is jobs.<job>.steps.<i>.env.<key>.
func stepEnv(wf mutationWorkflow, path []string) (job, step string, ok bool) {
	if len(path) != 6 || path[0] != "jobs" || path[2] != "steps" || path[4] != "env" {
		return "", "", false
	}
	i, err := strconv.Atoi(path[3])
	steps := wf.Jobs[path[1]].Steps
	if err != nil || i < 0 || i >= len(steps) {
		return "", "", false
	}
	return path[1], steps[i].Name, true
}

func findStep(t *testing.T, job mutationJob, name string) mutationStep {
	t.Helper()
	for _, s := range job.Steps {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("job %q has no step %q", job.Name, name)
	return mutationStep{}
}

func TestMutationWorkflowTriggers(t *testing.T) {
	wf, root := parseMutationWorkflow(t)
	var raw struct {
		On map[string]any `yaml:"on"`
	}
	if err := root.Decode(&raw); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(raw.On)); !slices.Equal(got, []string{"schedule", "workflow_dispatch"}) {
		t.Fatalf("triggers = %v, want [schedule workflow_dispatch]", got)
	}
	if len(wf.On.Schedule) != 1 || wf.On.Schedule[0].Cron != "43 2 * * *" {
		t.Fatalf("schedule = %+v, want one cron \"43 2 * * *\"", wf.On.Schedule)
	}
	inputs := wf.On.WorkflowDispatch.Inputs
	if got := slices.Sorted(maps.Keys(inputs)); !slices.Equal(got, []string{"go_packages", "lookback_days", "web_files"}) {
		t.Fatalf("inputs = %v, want [go_packages lookback_days web_files]", got)
	}
	for name, want := range map[string]string{"go_packages": "", "web_files": "", "lookback_days": "1"} {
		in := inputs[name]
		if in.Type != "string" || in.Required == nil || *in.Required || in.Default == nil || *in.Default != want {
			t.Errorf("input %s: type %q, required %v, default %v; want string, false, %q", name, in.Type, in.Required, in.Default, want)
		}
	}
}

func TestMutationWorkflowPermissions(t *testing.T) {
	wf, _ := parseMutationWorkflow(t)
	assertPermissionsEqual(t, "top-level", wf.Permissions, map[string]string{"contents": "read"})
	for key, job := range wf.Jobs {
		if key == "report" {
			assertPermissionsEqual(t, "report", job.Permissions, map[string]string{"contents": "read", "issues": "write"})
		} else if job.Permissions != nil {
			t.Errorf("job %s sets permissions %v, want none", key, job.Permissions)
		}
	}
	if _, ok := wf.Jobs["report"]; !ok {
		t.Fatal("report job missing")
	}
}

func TestMutationWorkflowUses(t *testing.T) {
	wf, _ := parseMutationWorkflow(t)
	const checkout = "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1"
	allowed := []string{checkout, "./.github/actions/go-cache", "./.github/actions/summary"}
	checkouts := 0
	for key, job := range wf.Jobs {
		if job.Uses != "" {
			t.Errorf("job %s uses %q, want steps only", key, job.Uses)
		}
		for _, s := range job.Steps {
			if s.Uses == "" {
				continue
			}
			if !slices.Contains(allowed, s.Uses) {
				t.Errorf("job %s step %q uses %q, want one of %v", key, s.Name, s.Uses, allowed)
			}
			if s.Uses == checkout {
				checkouts++
				if v, ok := s.With["persist-credentials"].(bool); !ok || v {
					t.Errorf("job %s checkout persist-credentials = %v, want false", key, s.With["persist-credentials"])
				}
			}
		}
	}
	if checkouts != 4 {
		t.Errorf("checkouts = %d, want 4", checkouts)
	}
}

func TestMutationWorkflowEnvOnly(t *testing.T) {
	wf, root := parseMutationWorkflow(t)
	for key, job := range wf.Jobs {
		for _, s := range job.Steps {
			if strings.Contains(s.Run, "${{") {
				t.Errorf("job %s step %q has ${{ in run", key, s.Name)
			}
		}
	}
	walkScalars(root, nil, func(path []string, value string) {
		if !strings.Contains(value, "inputs.") && !strings.Contains(value, "github.event.inputs") {
			return
		}
		if job, step, ok := stepEnv(wf, path); !ok || job != "targets" || step != "Pick Targets" {
			t.Errorf("%s = %q reads inputs outside the Pick Targets env", strings.Join(path, "."), value)
		}
	})
	pick := findStep(t, wf.Jobs["targets"], "Pick Targets")
	want := map[string]string{
		"GO_PACKAGES":   "${{ inputs.go_packages }}",
		"WEB_FILES":     "${{ inputs.web_files }}",
		"LOOKBACK_DAYS": "${{ inputs.lookback_days }}",
	}
	if !maps.Equal(pick.Env, want) {
		t.Errorf("Pick Targets env = %v, want %v", pick.Env, want)
	}
}

func TestMutationWorkflowToken(t *testing.T) {
	wf, root := parseMutationWorkflow(t)
	var found []string
	walkScalars(root, nil, func(path []string, value string) {
		if !strings.Contains(value, "secrets.") && !strings.Contains(value, "github.token") {
			return
		}
		job, step, ok := stepEnv(wf, path)
		if !ok || job != "report" || (step != "Find Issue" && step != "Update Issue") ||
			path[5] != "GH_TOKEN" || value != "${{ secrets.GITHUB_TOKEN }}" {
			t.Errorf("%s = %q, want the token only as GH_TOKEN in the report job's Find Issue and Update Issue", strings.Join(path, "."), value)
			return
		}
		found = append(found, step)
	})
	if slices.Sort(found); !slices.Equal(found, []string{"Find Issue", "Update Issue"}) {
		t.Errorf("GH_TOKEN steps = %v, want [Find Issue Update Issue]", found)
	}
	for _, name := range []string{"Find Issue", "Update Issue"} {
		if s := findStep(t, wf.Jobs["report"], name); strings.Contains(s.Run, "docker") {
			t.Errorf("%s run reaches docker", name)
		}
	}
}

func TestMutationWorkflowJobs(t *testing.T) {
	wf, _ := parseMutationWorkflow(t)
	if wf.Name != "Mutation" || wf.Defaults.Run.Shell != "bash" {
		t.Errorf("name %q, shell %q; want Mutation, bash", wf.Name, wf.Defaults.Run.Shell)
	}
	if wf.Concurrency.Group != "mutation-main" || wf.Concurrency.CancelInProgress == nil || *wf.Concurrency.CancelInProgress {
		t.Errorf("concurrency = %+v, want mutation-main without cancel", wf.Concurrency)
	}
	var ci struct {
		Env map[string]string `yaml:"env"`
	}
	if err := yaml.Unmarshal(readRepoFile(t, ".github/workflows/ci.yml"), &ci); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(wf.Env, ci.Env) {
		t.Errorf("env = %v, want the ci.yml env %v", wf.Env, ci.Env)
	}
	type step struct{ name, id, ifs, uses, build string }
	tests := []struct {
		key, name string
		needs     []string
		ifs       string
		timeout   int
		outputs   map[string]string
		steps     []step
	}{
		{"targets", "Changed Targets", nil, "", 5,
			map[string]string{"go_files": "${{ steps.pick.outputs.go_files }}", "web_files": "${{ steps.pick.outputs.web_files }}"},
			[]step{{name: "Require Main"}, {name: "Check Out", uses: "checkout"}, {name: "Restore Go Cache", uses: "go-cache"}, {name: "Pick Targets", id: "pick"}}},
		{"go", "Go Mutation", []string{"targets"}, "needs.targets.outputs.go_files != ''", 30,
			map[string]string{"result": "${{ steps.collect.outputs.result }}"},
			[]step{{name: "Check Out", uses: "checkout"}, {name: "Restore Go Cache", uses: "go-cache", build: "go-integration"},
				{name: "Run Go Mutation"}, {name: "Collect Results", id: "collect", ifs: "always()"},
				{name: "Write Summary", ifs: "always()", uses: "summary"}}},
		{"web", "Web Mutation", []string{"targets"}, "needs.targets.outputs.web_files != ''", 20,
			map[string]string{"result": "${{ steps.collect.outputs.result }}"},
			[]step{{name: "Check Out", uses: "checkout"}, {name: "Run Web Mutation"},
				{name: "Collect Results", id: "collect", ifs: "always()"}, {name: "Write Summary", ifs: "always()", uses: "summary"}}},
		{"report", "Report", []string{"targets", "go", "web"},
			"always() && needs.targets.result == 'success' && (needs.targets.outputs.go_files != '' || needs.targets.outputs.web_files != '')", 5,
			nil,
			[]step{{name: "Check Out", uses: "checkout"}, {name: "Restore Go Cache", uses: "go-cache"}, {name: "Find Issue"},
				{name: "Write Report", id: "report"}, {name: "Update Issue", ifs: "steps.report.outputs.action != 'none'"}}},
	}
	if got := slices.Sorted(maps.Keys(wf.Jobs)); !slices.Equal(got, []string{"go", "report", "targets", "web"}) {
		t.Fatalf("jobs = %v, want [go report targets web]", got)
	}
	total := 0
	for _, tt := range tests {
		job := wf.Jobs[tt.key]
		total += job.Timeout
		if job.Name != tt.name || job.If != tt.ifs || job.Timeout != tt.timeout {
			t.Errorf("job %s: name %q, if %q, timeout %d; want %q, %q, %d", tt.key, job.Name, job.If, job.Timeout, tt.name, tt.ifs, tt.timeout)
		}
		if got := parseNeeds(t, job.Needs); !slices.Equal(got, tt.needs) {
			t.Errorf("job %s needs = %v, want %v", tt.key, got, tt.needs)
		}
		if !maps.Equal(job.Outputs, tt.outputs) {
			t.Errorf("job %s outputs = %v, want %v", tt.key, job.Outputs, tt.outputs)
		}
		if len(job.Steps) != len(tt.steps) {
			t.Errorf("job %s has %d steps, want %d", tt.key, len(job.Steps), len(tt.steps))
			continue
		}
		for i, want := range tt.steps {
			s := job.Steps[i]
			build, _ := s.With["build"].(string)
			usesOK := want.uses == "" && s.Uses == "" || want.uses != "" && strings.Contains(s.Uses, want.uses)
			if s.Name != want.name || s.ID != want.id || s.If != want.ifs || !usesOK || build != want.build {
				t.Errorf("job %s step %d = {%q id %q if %q uses %q build %q}, want %+v", tt.key, i, s.Name, s.ID, s.If, s.Uses, build, want)
			}
			if want.uses == "go-cache" && want.build == "" && len(s.With) != 0 {
				t.Errorf("job %s Restore Go Cache with = %v, want no inputs", tt.key, s.With)
			}
		}
	}
	if total > 60 {
		t.Errorf("job timeouts sum to %d, want at most 60", total)
	}
	if v, ok := findStep(t, wf.Jobs["targets"], "Check Out").With["fetch-depth"].(int); !ok || v != 0 {
		t.Errorf("targets checkout fetch-depth = %v, want 0", v)
	}
	for key, file := range map[string]string{"go": "reports/mutation-go.log", "web": "reports/mutation-web.log"} {
		if got, _ := findStep(t, wf.Jobs[key], "Write Summary").With["files"].(string); got != file {
			t.Errorf("job %s Write Summary files = %q, want %q", key, got, file)
		}
	}
	goRun := findStep(t, wf.Jobs["go"], "Run Go Mutation").Run
	for _, want := range []string{"make mutate-go", `"$RUNNER_TEMP/mutation-go.log"`, "reports/mutation-go.log"} {
		if !strings.Contains(goRun, want) {
			t.Errorf("Run Go Mutation does not contain %q", want)
		}
	}
	find := findStep(t, wf.Jobs["report"], "Find Issue").Run
	for _, want := range []string{"gh api --paginate --slurp", "select(.pull_request == null)", "labels=mutation-triage"} {
		if !strings.Contains(find, want) {
			t.Errorf("Find Issue does not contain %q", want)
		}
	}
	if strings.Contains(find, "|| true") {
		t.Error("Find Issue hides a failure with || true")
	}
	update := findStep(t, wf.Jobs["report"], "Update Issue").Run
	for _, want := range []string{"gh label create mutation-triage", "--force", "^[1-9][0-9]*$", `--repo "$GITHUB_REPOSITORY"`,
		"gh issue create", "gh issue comment", "exit 1"} {
		if !strings.Contains(update, want) {
			t.Errorf("Update Issue does not contain %q", want)
		}
	}
	if n, m := strings.Count(update, "gh "), strings.Count(update, `--repo "$GITHUB_REPOSITORY"`); n != m {
		t.Errorf("Update Issue has %d gh calls and %d --repo flags", n, m)
	}
}

func TestMutationWorkflowMainGuard(t *testing.T) {
	wf, _ := parseMutationWorkflow(t)
	steps := wf.Jobs["targets"].Steps
	if len(steps) == 0 {
		t.Fatal("targets job has no steps")
	}
	first := steps[0]
	if first.Name != "Require Main" || !strings.Contains(first.Run, `"$GITHUB_REF" != "refs/heads/main"`) || !strings.Contains(first.Run, "exit 1") {
		t.Fatalf("targets first step does not enforce the main-ref guard: %q %q", first.Name, first.Run)
	}
}

// makeRecipe returns the recipe lines of one Makefile target.
func makeRecipe(t *testing.T, makefile, target string) string {
	t.Helper()
	var lines []string
	in := false
	for _, line := range strings.Split(makefile, "\n") {
		switch {
		case strings.HasPrefix(line, target+":"):
			in = true
		case in && strings.HasPrefix(line, "\t"):
			lines = append(lines, line)
		case in:
			return strings.Join(lines, "\n")
		}
	}
	if !in {
		t.Fatalf("Makefile has no %s target", target)
	}
	return strings.Join(lines, "\n")
}

func TestMutateGoNoDocker(t *testing.T) {
	makefile := string(readRepoFile(t, "Makefile"))
	recipe := makeRecipe(t, makefile, "mutate-go")
	for _, bad := range []string{"UPMO_TEST_DOCKER_HOST", "UPMO_TEST_SANDBOX_IMAGE", "docker.sock", "UPMO_DOCKER_SOCKET"} {
		if strings.Contains(recipe, bad) {
			t.Errorf("mutate-go recipe contains %q", bad)
		}
	}
	if slices.Contains(strings.Fields(recipe), "-v") || strings.Contains(recipe, "--volume") {
		t.Error("mutate-go recipe mounts a volume")
	}
	for _, want := range []string{`-e UPMO_TEST_DATABASE_URL="$(TEST_DATABASE_URL)"`, "-e MUTATE_GO_FILES", "go run ./tools/mutation run"} {
		if !strings.Contains(recipe, want) {
			t.Errorf("mutate-go recipe does not contain %q", want)
		}
	}
	phony := regexp.MustCompile(`(?m)^\.PHONY:(.*)$`).FindStringSubmatch(makefile)
	if phony == nil {
		t.Fatal("Makefile has no .PHONY line")
	}
	for _, target := range []string{"mutate-go", "mutate-web"} {
		if !slices.Contains(strings.Fields(phony[1]), target) {
			t.Errorf(".PHONY does not list %s", target)
		}
	}
}

func TestStrykerPinned(t *testing.T) {
	var pkg struct {
		DevDependencies map[string]string `json:"devDependencies"`
	}
	if err := json.Unmarshal(readRepoFile(t, "web/package.json"), &pkg); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"@stryker-mutator/core", "@stryker-mutator/vitest-runner"} {
		if got := pkg.DevDependencies[name]; got != "10.1.1" {
			t.Errorf("devDependencies[%q] = %q, want exactly \"10.1.1\"", name, got)
		}
	}
}

func TestRepoRootFilesKnown(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	m := regexp.MustCompile(`(?m)^\s*known='([^']+)'$`).FindSubmatch(readRepoFile(t, ".github/workflows/ci.yml"))
	if m == nil {
		t.Fatal("ci.yml has no known= root file pattern")
	}
	known := regexp.MustCompile(string(m[1]))
	cmd := exec.Command("git", "-c", "core.quotePath=false", "ls-files")
	cmd.Dir = moduleRoot(t)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	roots := 0
	for _, p := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.Contains(p, "/") {
			continue
		}
		roots++
		if !known.MatchString(p) {
			t.Errorf("tracked root file %q is not in the ci.yml known pattern", p)
		}
	}
	if roots == 0 {
		t.Error("no tracked root files")
	}
}
