package app

import (
	"fmt"
	"strings"
	"testing"

	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

func gateOne(t *testing.T, evidence string, blocking bool, result domain.Result) domain.ReviewFinding {
	t.Helper()
	in := domain.ReviewFinding{Unit: 1, Criterion: 2, Title: "Gap", Detail: "why", Evidence: evidence, Blocking: blocking, State: domain.FindingOpen, Round: 2}
	out := GateFindings([]domain.ReviewFinding{in}, result)
	if len(out) != 1 {
		t.Fatalf("GateFindings(%q) = %+v, want one finding", evidence, out)
	}
	got := out[0]
	if got.Unit != 1 || got.Criterion != 2 || got.Title != "Gap" || got.Detail != "why" || got.State != domain.FindingOpen || got.Round != 2 {
		t.Fatalf("GateFindings(%q) changed other fields: %+v", evidence, got)
	}
	return got
}

func TestGateFindingsKeepsVerbatimQuote(t *testing.T) {
	plain := domain.Result{Summary: "complete", Detail: "worker detail"}
	if got := gateOne(t, "  worker detail \n", true, plain); !got.Blocking || got.Evidence != "worker detail" {
		t.Fatalf("verbatim quote = %+v, want blocking with evidence %q", got, "worker detail")
	}
	marked := domain.Result{Summary: "complete", Detail: "worker detail <tag>&value"}
	for evidence, want := range map[string]bool{
		`<tag>&value`:                    true,
		`\u003ctag\u003e\u0026value`:     true,
		`<untrust source="task-result">`: false,
		`"summary":"complete"`:           false,
	} {
		if got := gateOne(t, evidence, true, marked); got.Blocking != want || got.Evidence != evidence {
			t.Fatalf("evidence %q = %+v, want blocking %t", evidence, got, want)
		}
	}
}

func TestGateFindingsDemotesUnquoted(t *testing.T) {
	plain := domain.Result{Summary: "complete", Detail: "worker detail"}
	for _, evidence := range []string{"worker  detail", "complet", "", "not in the result"} {
		if got := gateOne(t, evidence, true, plain); got.Blocking {
			t.Fatalf("evidence %q stayed blocking", evidence)
		}
	}
	lines := domain.Result{Summary: "complete", Detail: "worker\ndetail"}
	if got := gateOne(t, "worker\r\ndetail", true, lines); !got.Blocking || got.Evidence != "worker\ndetail" {
		t.Fatalf("CRLF quote = %+v, want blocking with LF evidence", got)
	}
	if got := gateOne(t, "worker detail", false, plain); got.Blocking {
		t.Fatal("a non-blocking finding became blocking")
	}
}

func duePairs(due []domain.DueCheck) string {
	pairs := make([]string, 0, len(due))
	for _, item := range due {
		pairs = append(pairs, fmt.Sprintf("u%dc%d", item.Unit, item.Criterion))
	}
	return strings.Join(pairs, ",")
}

func findingSeqs(findings []domain.ReviewFinding) string {
	seqs := make([]string, 0, len(findings))
	for _, finding := range findings {
		seqs = append(seqs, fmt.Sprint(finding.Seq))
	}
	return strings.Join(seqs, ",")
}

func TestReviewScopeRounds(t *testing.T) {
	plan := domain.TaskPlan{Units: []domain.Unit{{Unit: 1, Criteria: []domain.Criterion{
		{Criterion: 1, Text: "Review source data", Kind: domain.CheckRule},
		{Criterion: 2, Text: "Check totals", Kind: domain.CheckRule},
		{Criterion: 3, Text: "Check sources", Kind: domain.CheckRule},
	}}}}
	inputs := map[int]string{1: "new-input"}
	scope := func(checks []domain.Check, findings []domain.ReviewFinding) string {
		review := ReviewScope(plan, checks, findings, inputs)
		return fmt.Sprintf("round=%d judge=%s carry=%s resolve=%s", review.Round, duePairs(review.Judge), duePairs(review.Carry), findingSeqs(review.Resolve))
	}
	if got, want := scope(nil, nil), "round=1 judge=u1c1,u1c2,u1c3 carry= resolve="; got != want {
		t.Fatalf("fresh scope = %q, want %q", got, want)
	}
	older := []domain.Check{{Name: "u1c2", Unit: 1, Criterion: 2, Kind: domain.CheckRule, Verdict: domain.VerdictPass, Digest: domain.CheckDigest(plan.Units[0].Criteria[1], "old-input"), Batch: 1, Seq: 2}}
	open := []domain.ReviewFinding{{Seq: 1, Unit: 1, Criterion: 1, Title: "Gap", Blocking: true, State: domain.FindingOpen, Round: 1}}
	if got, want := scope(older, open), "round=2 judge=u1c3 carry=u1c2 resolve=1"; got != want {
		t.Fatalf("round 2 scope = %q, want %q", got, want)
	}
	accepted := []domain.ReviewFinding{{Seq: 1, Unit: 1, Criterion: 2, Title: "Gap", Blocking: true, State: domain.FindingAccepted, Round: 1, SettledBy: "owner"}}
	if got, want := scope(nil, accepted), "round=1 judge=u1c1,u1c3 carry= resolve="; got != want {
		t.Fatalf("accepted scope = %q, want %q", got, want)
	}
}
