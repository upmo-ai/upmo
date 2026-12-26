package app

import (
	"strings"

	"github.com/upmo-ai/upmo/internal/memory/domain"
	"github.com/upmo-ai/upmo/internal/platform/trustfence"
)

func subjectPrompt(me, subjects, listed []domain.Subject) string {
	me, subjects = limitedSubjects(me, subjects)
	var body strings.Builder
	for _, subject := range me {
		writeSubject(&body, "me", subject)
	}
	for _, subject := range subjects {
		writeSubject(&body, "subject", subject)
	}
	for _, subject := range listed {
		writeSubject(&body, "name", subject)
	}
	return trustfence.Wrap(trustfence.TagMemory, "subjects", body.String())
}

func limitedSubjects(me, subjects []domain.Subject) ([]domain.Subject, []domain.Subject) {
	me = append([]domain.Subject(nil), me...)
	subjects = append([]domain.Subject(nil), subjects...)
	if len(subjects) > 30 {
		subjects = subjects[:30]
	}
	left := 100
	for i := range me {
		me[i].Attributes = me[i].Attributes[:min(len(me[i].Attributes), left)]
		left -= len(me[i].Attributes)
	}
	for i := range subjects {
		subjects[i].Attributes = subjects[i].Attributes[:min(len(subjects[i].Attributes), left)]
		left -= len(subjects[i].Attributes)
	}
	return me, subjects
}

func writeSubject(body *strings.Builder, label string, subject domain.Subject) {
	body.WriteString(label + ": " + subjectSlot(subject.Name))
	if len(subject.Aliases) > 0 {
		body.WriteString("; aliases: ")
		for i, alias := range subject.Aliases {
			if i > 0 {
				body.WriteString(", ")
			}
			body.WriteString(subjectSlot(alias))
		}
	}
	if len(subject.Attributes) > 0 {
		body.WriteString("; attributes: ")
		for i, attribute := range subject.Attributes {
			if i > 0 {
				body.WriteString(", ")
			}
			body.WriteString(subjectSlot(attribute))
		}
	}
	body.WriteByte('\n')
}

func subjectSlot(value string) string {
	return trustfence.NeutralizeSlot(strings.Join(strings.Fields(value), " "))
}
