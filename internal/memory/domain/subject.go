package domain

import (
	"strings"

	"golang.org/x/text/unicode/norm"
)

type Subject struct {
	ID           string
	Name         string
	Aliases      []string
	Attributes   []string
	IdentityID   string
	IdentityKind string
}

// ResolveSubject chooses an existing subject only when the name is unique.
func ResolveSubject(personID, personName string, subjects, listed []Subject, input string) Subject {
	name := displayName(input)
	key := subjectKey(input)
	if key == "me" {
		for _, subject := range subjects {
			if subject.IdentityID == personID {
				return subject
			}
		}
		return Subject{Name: personName, IdentityID: personID, IdentityKind: "person"}
	}
	if got, matches := oneMatch(subjects, key, false); matches == 1 {
		return got
	} else if matches > 1 {
		return Subject{Name: name}
	}
	candidates := []Subject{{Name: personName, IdentityID: personID, IdentityKind: "person"}}
	for _, subject := range listed {
		if subject.IdentityID == personID {
			candidates[0] = subject
			continue
		}
		candidates = append(candidates, subject)
	}
	if got, matches := oneMatch(candidates, key, true); matches == 1 {
		return got
	}
	return Subject{Name: name}
}

func oneMatch(subjects []Subject, key string, prefix bool) (Subject, int) {
	var matched []Subject
	for _, subject := range subjects {
		if subjectKey(subject.Name) == key || (!prefix && anyAlias(subject.Aliases, key)) || (prefix && prefixName(key, subject.Name)) {
			matched = append(matched, subject)
		}
	}
	if len(matched) != 1 {
		return Subject{}, len(matched)
	}
	return matched[0], 1
}

func anyAlias(aliases []string, key string) bool {
	for _, alias := range aliases {
		if subjectKey(alias) == key {
			return true
		}
	}
	return false
}

func prefixName(key, name string) bool {
	want, full := strings.Fields(key), strings.Fields(subjectKey(name))
	if len(want) == 0 || len(want) > len(full) {
		return false
	}
	for i, word := range want {
		if !strings.HasPrefix(full[i], word) {
			return false
		}
	}
	return true
}

// SubjectKey is the comparison form for names and aliases.
func SubjectKey(s string) string {
	return subjectKey(s)
}

func subjectKey(s string) string {
	s = strings.TrimSpace(norm.NFKC.String(s))
	s = strings.TrimPrefix(s, "@")
	s = strings.TrimRight(s, ".")
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

func displayName(s string) string {
	s = strings.TrimSpace(norm.NFKC.String(s))
	s = strings.TrimPrefix(s, "@")
	return strings.TrimRight(strings.Join(strings.Fields(s), " "), ".")
}
