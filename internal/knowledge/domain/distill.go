package domain

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/upmo-ai/upmo/internal/platform/trustfence"
)

const (
	maxAnswerBytes    = 8192
	maxStatements     = 3
	maxContextRunes   = 600
	maxStatementRunes = 400
)

var statementTypes = []string{"fact", "procedure", "definition", "requirement", "decision"}

// Statement is one typed sentence a model drew from a passage.
type Statement struct{ Type, Text string }

// Distilled is a model answer that passed every check, normalized.
type Distilled struct {
	Context    string
	Statements []Statement
}

// ParseDistilled reads the strict JSON answer of the distill route. Anything
// but the exact schema, or a value with nothing to read in it, is refused.
func ParseDistilled(answer string) (Distilled, error) {
	if len(answer) > maxAnswerBytes {
		return Distilled{}, fmt.Errorf("distill: more than %d bytes", maxAnswerBytes)
	}
	dec := json.NewDecoder(strings.NewReader(answer))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return Distilled{}, fmt.Errorf("distill: %w", err)
	}
	// dec.More would miss a stray closing brace or bracket.
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return Distilled{}, errors.New("distill: trailing data")
	}
	body, err := exactObject(raw, "context", "statements")
	if err != nil {
		return Distilled{}, err
	}
	var items []json.RawMessage
	if err := json.Unmarshal(body["statements"], &items); err != nil || items == nil {
		return Distilled{}, errors.New("distill: statements want an array")
	}
	if len(items) > maxStatements {
		return Distilled{}, fmt.Errorf("distill: more than %d statements", maxStatements)
	}
	var out Distilled
	for _, item := range items {
		statement, err := parseStatement(item)
		if err != nil {
			return Distilled{}, err
		}
		out.Statements = append(out.Statements, statement)
	}
	if out.Context, err = readableText(body["context"], maxContextRunes); err != nil {
		return Distilled{}, err
	}
	return out, nil
}

func parseStatement(raw json.RawMessage) (Statement, error) {
	body, err := exactObject(raw, "type", "text")
	if err != nil {
		return Statement{}, err
	}
	var kind string
	if err := json.Unmarshal(body["type"], &kind); err != nil || !slices.Contains(statementTypes, kind) {
		return Statement{}, errors.New("distill: unknown statement type")
	}
	text, err := readableText(body["text"], maxStatementRunes)
	if err != nil {
		return Statement{}, err
	}
	return Statement{Type: kind, Text: text}, nil
}

// exactObject reads raw as an object with exactly these keys. Decoding into a
// struct would match keys in any case and turn null into empty values.
func exactObject(raw json.RawMessage, keys ...string) (map[string]json.RawMessage, error) {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, errors.New("distill: want a JSON object")
	}
	for _, key := range keys {
		if _, ok := body[key]; !ok {
			return nil, fmt.Errorf("distill: missing %s", key)
		}
	}
	if len(body) != len(keys) {
		return nil, errors.New("distill: unknown field")
	}
	return body, nil
}

// readableText reads raw as a string, normalizes it to one safe line and
// refuses it when nothing or more than limit runes are left.
func readableText(raw json.RawMessage, limit int) (string, error) {
	if !bytes.HasPrefix(raw, []byte(`"`)) {
		return "", errors.New("distill: want a string")
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return "", fmt.Errorf("distill: %w", err)
	}
	text = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r):
			return ' '
		case r == '\u200D':
			// trustfence keeps the joiner, so a value of joiners only would pass as text.
			return -1
		}
		return r
	}, text)
	text = strings.Join(strings.Fields(trustfence.NeutralizeSlot(text)), " ")
	if n := utf8.RuneCountInString(text); n < 1 || n > limit {
		return "", fmt.Errorf("distill: text outside 1 to %d runes", limit)
	}
	return text, nil
}
