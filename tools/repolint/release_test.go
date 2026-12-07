package main

import (
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

type releaseWorkflow struct {
	Permissions map[string]string `yaml:"permissions"`
	Jobs        map[string]struct {
		Needs       any               `yaml:"needs"`
		Permissions map[string]string `yaml:"permissions"`
		Steps       []struct {
			Name string         `yaml:"name"`
			Uses string         `yaml:"uses"`
			With map[string]any `yaml:"with"`
			Run  string         `yaml:"run"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

func parseReleaseWorkflow(t *testing.T) releaseWorkflow {
	t.Helper()
	var wf releaseWorkflow
	if err := yaml.Unmarshal(readRepoFile(t, ".github/workflows/release.yml"), &wf); err != nil {
		t.Fatal(err)
	}
	return wf
}

func parseNeeds(t *testing.T, v any) []string {
	t.Helper()
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		return []string{x}
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			s, ok := item.(string)
			if !ok {
				t.Fatalf("non-string needs entry %T", item)
			}
			out = append(out, s)
		}
		return out
	default:
		t.Fatalf("unexpected needs type %T", v)
		return nil
	}
}

func assertPermissionsEqual(t *testing.T, label string, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s permissions = %v, want %v", label, got, want)
	}
	for k, wv := range want {
		if gv, ok := got[k]; !ok || gv != wv {
			t.Fatalf("%s permissions = %v, want %v", label, got, want)
		}
	}
}

func TestReleaseWorkflowPermissions(t *testing.T) {
	wf := parseReleaseWorkflow(t)
	assertPermissionsEqual(t, "top-level", wf.Permissions, map[string]string{"contents": "read"})
	assertPermissionsEqual(t, "build", wf.Jobs["build"].Permissions, map[string]string{"contents": "read", "packages": "write"})
	assertPermissionsEqual(t, "release", wf.Jobs["release"].Permissions, map[string]string{"contents": "write"})
}

func TestReleaseWorkflowMainGuard(t *testing.T) {
	wf := parseReleaseWorkflow(t)
	testJob, ok := wf.Jobs["test"]
	if !ok {
		t.Fatal("test job missing")
	}
	if len(testJob.Steps) == 0 {
		t.Fatal("test job has no steps")
	}
	first := testJob.Steps[0]
	if !strings.Contains(first.Run, `"$GITHUB_REF" != "refs/heads/main"`) || !strings.Contains(first.Run, "exit 1") {
		t.Fatalf("test job first step does not enforce main-ref guard: %q", first.Run)
	}
}

func TestReleaseWorkflowNeedsAndCheckout(t *testing.T) {
	wf := parseReleaseWorkflow(t)

	buildJob, ok := wf.Jobs["build"]
	if !ok {
		t.Fatal("build job missing")
	}
	if got := parseNeeds(t, buildJob.Needs); !slices.Equal(got, []string{"test"}) {
		t.Fatalf("build needs = %v, want [test]", got)
	}

	releaseJob, ok := wf.Jobs["release"]
	if !ok {
		t.Fatal("release job missing")
	}
	relNeeds := parseNeeds(t, releaseJob.Needs)
	if !slices.Contains(relNeeds, "test") || !slices.Contains(relNeeds, "build") || len(relNeeds) != 2 {
		t.Fatalf("release needs = %v, want [test build]", relNeeds)
	}

	const pinnedCheckout = "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1"
	for jobName, job := range wf.Jobs {
		for _, step := range job.Steps {
			if step.Uses != "" && step.Uses != pinnedCheckout {
				t.Fatalf("job %s step %q uses %q, want only %q", jobName, step.Name, step.Uses, pinnedCheckout)
			}
		}
	}

	var buildCheckoutFound bool
	for _, step := range buildJob.Steps {
		if step.Uses != pinnedCheckout {
			continue
		}
		buildCheckoutFound = true
		if gotRef, _ := step.With["ref"].(string); gotRef != "${{ needs.test.outputs.commit }}" {
			t.Fatalf("build checkout ref = %q, want ${{ needs.test.outputs.commit }}", gotRef)
		}
		if pc, ok := step.With["persist-credentials"].(bool); !ok || pc {
			t.Fatalf("build checkout persist-credentials = %v, want false", step.With["persist-credentials"])
		}
	}
	if !buildCheckoutFound {
		t.Fatal("build job checkout step missing")
	}

	var releaseCheckoutIdx = -1
	var releaseStepIdx = -1
	for i, step := range releaseJob.Steps {
		if step.Uses == pinnedCheckout {
			releaseCheckoutIdx = i
			if gotRef, _ := step.With["ref"].(string); gotRef != "${{ needs.test.outputs.commit }}" {
				t.Fatalf("release checkout ref = %q, want ${{ needs.test.outputs.commit }}", gotRef)
			}
			if fd, ok := step.With["fetch-depth"].(int); !ok || fd != 0 {
				t.Fatalf("release checkout fetch-depth = %v (%T), want 0", step.With["fetch-depth"], step.With["fetch-depth"])
			}
			if pc, ok := step.With["persist-credentials"].(bool); !ok || pc {
				t.Fatalf("release checkout persist-credentials = %v, want false", step.With["persist-credentials"])
			}
		}
		if step.Name == "Release" {
			releaseStepIdx = i
		}
	}
	if releaseCheckoutIdx < 0 {
		t.Fatal("release job checkout step missing")
	}
	if releaseStepIdx < 0 || releaseCheckoutIdx >= releaseStepIdx {
		t.Fatalf("release checkout index %d must precede Release step index %d", releaseCheckoutIdx, releaseStepIdx)
	}
}

func TestReleaseWorkflowBuildAndReleaseSteps(t *testing.T) {
	wf := parseReleaseWorkflow(t)

	buildJob, ok := wf.Jobs["build"]
	if !ok {
		t.Fatal("build job missing")
	}
	var buildRun string
	for _, step := range buildJob.Steps {
		if step.Name == "Build" {
			buildRun = step.Run
			break
		}
	}
	if buildRun == "" {
		t.Fatal("build job Build step missing")
	}
	if strings.Contains(buildRun, "v*.*.*") {
		t.Fatal("build step still uses loose v*.*.* glob for VERSION")
	}
	const wantVersionRe = `^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`
	if !strings.Contains(buildRun, wantVersionRe) {
		t.Fatalf("build step missing version regex %q", wantVersionRe)
	}
	const wantBuildTimeRe = `^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$`
	btIdx := strings.Index(buildRun, wantBuildTimeRe)
	loginIdx := strings.Index(buildRun, "docker login")
	if btIdx < 0 || loginIdx < 0 || btIdx >= loginIdx {
		t.Fatalf("build step must validate BUILD_TIME with %q before docker login", wantBuildTimeRe)
	}

	releaseJob, ok := wf.Jobs["release"]
	if !ok {
		t.Fatal("release job missing")
	}
	var releaseRun string
	for _, step := range releaseJob.Steps {
		if step.Name == "Release" {
			releaseRun = step.Run
			break
		}
	}
	if releaseRun == "" {
		t.Fatal("release job Release step missing")
	}
	if !strings.Contains(releaseRun, "set -o pipefail") {
		t.Fatal("release step must enable pipefail")
	}
	if strings.Contains(releaseRun, "gh release view") {
		t.Fatal("release step must not use gh release view")
	}
	if !strings.Contains(releaseRun, "releases?per_page=100") {
		t.Fatal("release step must list releases via API to catch drafts")
	}
	if !strings.Contains(releaseRun, "git/refs") {
		t.Fatal("release step must create tag atomically via git/refs")
	}
	if !strings.Contains(releaseRun, "--verify-tag") {
		t.Fatal("release step must pass --verify-tag to gh release create")
	}
	if strings.Contains(releaseRun, "--target") {
		t.Fatal("release step must not pass --target to gh release create")
	}
	if strings.Contains(releaseRun, "${{") {
		t.Fatal("release step must pass values through env, never ${{ }} in run")
	}
	if !strings.Contains(releaseRun, `git tag -l | bash deploy/release/release.sh prev-tag "$VERSION"`) {
		t.Fatal("release step must select the previous tag with release.sh prev-tag")
	}
	for _, line := range strings.Split(releaseRun, "\n") {
		if !strings.Contains(line, "release.sh prev-tag") && !strings.Contains(line, "release.sh changelog") {
			continue
		}
		if strings.Contains(line, "|| true") || strings.Contains(line, "|| :") {
			t.Fatalf("release step must not mask prev-tag or changelog failures: %q", line)
		}
	}
	changesIdx := strings.Index(releaseRun, "## Changes")
	changelogIdx := strings.Index(releaseRun, "release.sh changelog")
	imagesIdx := strings.Index(releaseRun, "## Container images")
	if changesIdx < 0 || changelogIdx < 0 || imagesIdx < 0 {
		t.Fatal("release step must build ## Changes with release.sh changelog and ## Container images")
	}
	if changesIdx >= imagesIdx || changelogIdx >= imagesIdx {
		t.Fatalf("release step must build ## Changes (%d) with release.sh changelog (%d) before ## Container images (%d)", changesIdx, changelogIdx, imagesIdx)
	}
}
