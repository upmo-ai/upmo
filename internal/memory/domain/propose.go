package domain

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// MaxFacts is the most claims one propose call may return.
const MaxFacts = 5

// Proposal is one model-proposed claim. Unknown JSON fields are rejected.
type Proposal struct {
	Claim           string `json:"claim"`
	ChangesBehavior bool   `json:"changes_behavior"`
	Subject         string `json:"subject"`
	Mention         string `json:"mention"`
	Attribute       string `json:"attribute"`
	Many            bool   `json:"many"`
}

// ParseProposals reads a strict JSON array of proposals. One bad element
// rejects the batch. An empty array is success.
func ParseProposals(raw []byte) ([]Proposal, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('[') {
		return nil, fmt.Errorf("propose: want a JSON array")
	}
	var batch []Proposal
	for dec.More() {
		var obj json.RawMessage
		if err := dec.Decode(&obj); err != nil {
			return nil, fmt.Errorf("propose: %w", err)
		}
		item, err := parseProposal(obj)
		if err != nil {
			return nil, err
		}
		batch = append(batch, item)
		if len(batch) > MaxFacts {
			return nil, fmt.Errorf("propose: more than %d facts", MaxFacts)
		}
	}
	tok, err = dec.Token()
	if err != nil || tok != json.Delim(']') {
		return nil, fmt.Errorf("propose: want a JSON array")
	}
	if dec.More() {
		return nil, fmt.Errorf("propose: trailing data")
	}
	return batch, nil
}

func parseProposal(raw json.RawMessage) (Proposal, error) {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return Proposal{}, fmt.Errorf("propose: %w", err)
	}
	if _, ok := keys["claim"]; !ok {
		return Proposal{}, fmt.Errorf("propose: missing claim")
	}
	if _, ok := keys["changes_behavior"]; !ok {
		return Proposal{}, fmt.Errorf("propose: missing changes_behavior")
	}
	if len(keys) != 6 {
		return Proposal{}, fmt.Errorf("propose: unknown field")
	}
	for _, key := range []string{"subject", "mention", "attribute", "many"} {
		if _, ok := keys[key]; !ok {
			return Proposal{}, fmt.Errorf("propose: missing %s", key)
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var item Proposal
	if err := dec.Decode(&item); err != nil {
		return Proposal{}, fmt.Errorf("propose: %w", err)
	}
	item.Claim = strings.TrimSpace(item.Claim)
	if item.Claim == "" {
		return Proposal{}, fmt.Errorf("propose: empty claim")
	}
	if n := utf8.RuneCountInString(item.Subject); n < 1 || n > 80 || SubjectKey(item.Subject) == "" {
		return Proposal{}, fmt.Errorf("propose: subject length")
	}
	if n := utf8.RuneCountInString(item.Mention); n > 80 {
		return Proposal{}, fmt.Errorf("propose: mention length")
	}
	if n := utf8.RuneCountInString(item.Attribute); n < 1 || n > 40 || strings.TrimSpace(item.Attribute) == "" {
		return Proposal{}, fmt.Errorf("propose: attribute length")
	}
	return item, nil
}
