package app

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/upmo-ai/upmo/internal/platform/trustfence"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// Review is the work of one verifier turn: Judge gets a verdict, Carry keeps
// an earlier rule pass, Resolve gets fixed true or false.
type Review struct {
	Round   int
	Judge   []domain.DueCheck
	Carry   []domain.DueCheck
	Resolve []domain.ReviewFinding
}

// ReviewScope splits the due model-judged criteria of plan, in plan order.
// Round 1 judges every one. Rounds 2+ resolve open blocking findings, carry
// rule criteria that passed before and judge the rest.
func ReviewScope(plan domain.TaskPlan, checks []domain.Check, findings []domain.ReviewFinding, inputs map[int]string) Review {
	type pair struct{ unit, criterion int }
	due := map[pair]domain.DueCheck{}
	for _, item := range domain.Due(plan, checks, findings, inputs) {
		if ModelJudged(item.Kind) {
			due[pair{item.Unit, item.Criterion}] = item
		}
	}
	review := Review{Round: 1}
	open := map[pair][]domain.ReviewFinding{}
	for _, finding := range findings {
		if finding.State == domain.FindingOpen && finding.Blocking {
			open[pair{finding.Unit, finding.Criterion}] = append(open[pair{finding.Unit, finding.Criterion}], finding)
			review.Round = max(review.Round, finding.Round+1)
		}
	}
	for _, unit := range plan.Units {
		for _, criterion := range unit.Criteria {
			item, ok := due[pair{unit.Unit, criterion.Criterion}]
			if !ok {
				continue
			}
			switch {
			case criterion.Kind != domain.CheckRule || review.Round == 1:
				review.Judge = append(review.Judge, item)
			case len(open[pair{unit.Unit, criterion.Criterion}]) > 0:
				review.Resolve = append(review.Resolve, open[pair{unit.Unit, criterion.Criterion}]...)
			case item.PriorPassed:
				review.Carry = append(review.Carry, item)
			default:
				review.Judge = append(review.Judge, item)
			}
		}
	}
	return review
}

// GateFindings keeps a finding blocking only when its evidence, at least
// domain.MinQuoteRunes runes, is a verbatim quote of the stored result or of
// a result field as the verifier prompt rendered it. It never sets Blocking.
func GateFindings(findings []domain.ReviewFinding, result domain.Result) []domain.ReviewFinding {
	fields := []string{result.Summary, result.Detail}
	sources := make([]string, 0, 2*len(fields))
	for _, field := range fields {
		sources = append(sources, crlf(field), crlf(trustfence.Escape(trustfence.TagUntrust, jsonStringInner(field))))
	}
	out := make([]domain.ReviewFinding, len(findings))
	for i, finding := range findings {
		finding.Evidence = normalizeEvidence(finding.Evidence)
		quoted := false
		if utf8.RuneCountInString(finding.Evidence) >= domain.MinQuoteRunes {
			for _, source := range sources {
				if strings.Contains(source, finding.Evidence) {
					quoted = true
					break
				}
			}
		}
		if !quoted {
			finding.Blocking = false
		}
		out[i] = finding
	}
	return out
}

func normalizeEvidence(evidence string) string {
	return crlf(strings.TrimSpace(trustfence.NeutralizeSlot(evidence)))
}

func crlf(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

// jsonStringInner is s as json.Marshal writes it inside a JSON string, without
// the quotes: the form the verifier prompt shows.
func jsonStringInner(s string) string {
	b, err := json.Marshal(s)
	if err != nil || len(b) < 2 {
		return ""
	}
	return string(b[1 : len(b)-1])
}
