package domain

import (
	"strings"
	"testing"
)

func TestParseProposals(t *testing.T) {
	got, err := ParseProposals([]byte(`[{"claim":"Ada prefers tea","changes_behavior":true,"subject":"me","mention":"Ada","attribute":"drink","many":false},{"claim":"Lee lives in Leeds","changes_behavior":false,"subject":"Lee","mention":"Lee","attribute":"home city","many":false}]`))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Claim != "Ada prefers tea" || !got[0].ChangesBehavior || got[0].Subject != "me" || got[0].Mention != "Ada" || got[0].Attribute != "drink" || got[0].Many || got[1].ChangesBehavior {
		t.Fatalf("parsed %+v", got)
	}

	if _, err := ParseProposals([]byte(`[]`)); err != nil {
		t.Fatal(err)
	}

	for _, raw := range []string{
		`[{"claim":"Ada prefers tea","changes_behavior":true,"subject":"me","mention":"Ada","attribute":"drink","many":false,"extra":1}]`,
		`[{"claim":"Ada prefers tea","subject":"me","mention":"Ada","attribute":"drink","many":false}]`,
		`[{"claim":"Ada prefers tea","changes_behavior":true,"subject":"me","mention":"Ada","attribute":"drink","many":false},{"claim":"b","changes_behavior":true,"subject":"me","mention":"b","attribute":"drink","many":false},{"claim":"c","changes_behavior":true,"subject":"me","mention":"c","attribute":"drink","many":false},{"claim":"d","changes_behavior":true,"subject":"me","mention":"d","attribute":"drink","many":false},{"claim":"e","changes_behavior":true,"subject":"me","mention":"e","attribute":"drink","many":false},{"claim":"f","changes_behavior":true,"subject":"me","mention":"f","attribute":"drink","many":false}]`,
		`[{"claim":"   ","changes_behavior":true,"subject":"me","mention":"Ada","attribute":"drink","many":false}]`,
		`[{"claim":"Ada prefers tea","changes_behavior":true,"subject":"me","mention":"Ada","attribute":"drink","many":false}] trailing`,
		`[{"claim":"Ada prefers tea","changes_behavior":"yes","subject":"me","mention":"Ada","attribute":"drink","many":false}]`,
		`[{"claim":"Ada prefers tea","changes_behavior":true,"subject":"me","mention":"Ada","attribute":"drink"}]`,
		`[{"claim":"Ada prefers tea","changes_behavior":true,"subject":"` + strings.Repeat("a", 81) + `","mention":"Ada","attribute":"drink","many":false}]`,
		`[{"claim":"Ada prefers tea","changes_behavior":true,"subject":"@","mention":"Ada","attribute":"drink","many":false}]`,
		`[{"claim":"Ada prefers tea","changes_behavior":true,"subject":"   ","mention":"Ada","attribute":"drink","many":false}]`,
		`[{"claim":"Ada prefers tea","changes_behavior":true,"subject":"me","mention":"Ada","attribute":"   ","many":false}]`,
	} {
		if _, err := ParseProposals([]byte(raw)); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}
