package domain

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

const distilledAnswer = `{"context":"Tea rules for the Berlin office.","statements":[{"type":"requirement","text":"Order tea before Friday."}]}`

// distilled builds an answer with one fact, so a test can vary either text.
func distilled(t *testing.T, context, text string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"context":    context,
		"statements": []map[string]string{{"type": "fact", "text": text}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func wantDistilled(t *testing.T, answer string, want Distilled) {
	t.Helper()
	got, err := ParseDistilled(answer)
	if err != nil {
		t.Fatalf("err = %v, want accepted", err)
	}
	if got.Context != want.Context || len(got.Statements) != len(want.Statements) ||
		(len(want.Statements) > 0 && !reflect.DeepEqual(got.Statements, want.Statements)) {
		t.Fatalf("got %+q, want %+q", got, want)
	}
}

func wantRefused(t *testing.T, answer string) {
	t.Helper()
	if got, err := ParseDistilled(answer); err == nil || !reflect.DeepEqual(got, Distilled{}) {
		t.Fatalf("got %+q, %v, want refused", got, err)
	}
}

func TestParseDistilled(t *testing.T) {
	// padded grows the answer with white space inside the object, so only its size can refuse it.
	padded := func(size int) string {
		return "{" + strings.Repeat(" ", size-len(distilledAnswer)) + distilledAnswer[1:]
	}
	statement := `{"type":"fact","text":"a"}`
	tea := Distilled{
		Context:    "Tea rules for the Berlin office.",
		Statements: []Statement{{Type: "requirement", Text: "Order tea before Friday."}},
	}
	all := []Statement{{"fact", "a"}, {"procedure", "b"}, {"definition", "c"}}
	for _, tc := range []struct {
		name, answer string
		want         Distilled
	}{
		{"one requirement", distilledAnswer, tea},
		{"white space around", "\n " + distilledAnswer + " \n", tea},
		{"8192 bytes", padded(8192), tea},
		{"no statements", `{"context":"c","statements":[]}`, Distilled{Context: "c"}},
		{"three statements", `{"context":"c","statements":[{"type":"fact","text":"a"},{"type":"procedure","text":"b"},{"type":"definition","text":"c"}]}`, Distilled{"c", all}},
		{"decision", `{"context":"c","statements":[{"type":"decision","text":"a"}]}`, Distilled{"c", []Statement{{"decision", "a"}}}},
		{"400 rune text", distilled(t, "c", strings.Repeat("茶", 400)), Distilled{"c", []Statement{{"fact", strings.Repeat("茶", 400)}}}},
	} {
		t.Run("accepts "+tc.name, func(t *testing.T) { wantDistilled(t, tc.answer, tc.want) })
	}
	for _, tc := range []struct{ name, answer string }{
		{"code fence", "```json\n" + distilledAnswer + "\n```"},
		{"trailing word", distilledAnswer + " ok"},
		{"trailing brace", distilledAnswer + "}"},
		{"not an object", "[" + distilledAnswer + "]"},
		{"null", "null"},
		{"extra key", `{"context":"c","statements":[],"notes":""}`},
		{"key in another case", `{"Context":"c","statements":[]}`},
		{"no statements key", `{"context":"c"}`},
		{"null statements", `{"context":"c","statements":null}`},
		{"statements not an array", `{"context":"c","statements":{}}`},
		{"four statements", `{"context":"c","statements":[` + strings.Repeat(statement+",", 3) + statement + `]}`},
		{"null statement", `{"context":"c","statements":[null]}`},
		{"statement with an extra key", `{"context":"c","statements":[{"type":"fact","text":"a","why":""}]}`},
		{"statement key in another case", `{"context":"c","statements":[{"type":"fact","Text":"a"}]}`},
		{"unknown type", `{"context":"c","statements":[{"type":"note","text":"a"}]}`},
		{"type in another case", `{"context":"c","statements":[{"type":"Fact","text":"a"}]}`},
		{"null context", `{"context":null,"statements":[]}`},
		{"context not a string", `{"context":1,"statements":[]}`},
		{"empty context", `{"context":"","statements":[]}`},
		{"601 rune context", distilled(t, strings.Repeat("c", 601), "a")},
		{"401 rune text", distilled(t, "c", strings.Repeat("a", 401))},
		{"8193 bytes", padded(8193)},
	} {
		t.Run("refuses "+tc.name, func(t *testing.T) { wantRefused(t, tc.answer) })
	}
}

func TestParseDistilledNeedsText(t *testing.T) {
	const joiner = "\u200D"
	t.Run("accepts text among joiners", func(t *testing.T) {
		wantDistilled(t, distilled(t, strings.Repeat(joiner, 267)+"x", "a"), Distilled{"x", []Statement{{"fact", "a"}}})
	})
	t.Run("accepts 600 runes with spaces around", func(t *testing.T) {
		full := strings.Repeat("茶", 600)
		wantDistilled(t, distilled(t, "  "+full+"  ", "a"), Distilled{full, []Statement{{"fact", "a"}}})
	})
	for _, tc := range []struct{ name, blank string }{
		{"joiner space joiner", joiner + " " + joiner},
		{"null character", "\x00"},
		{"zero width space and byte order mark", "\u200B\uFEFF"},
		{"joiner", joiner},
	} {
		t.Run("refuses context of "+tc.name, func(t *testing.T) { wantRefused(t, distilled(t, tc.blank, "a")) })
		t.Run("refuses text of "+tc.name, func(t *testing.T) { wantRefused(t, distilled(t, "c", tc.blank)) })
	}
}
