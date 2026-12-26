package app

import (
	"strings"

	"github.com/upmo-ai/upmo/internal/memory/domain"
	"github.com/upmo-ai/upmo/internal/platform/trustfence"
)

func subjectPrompt(me, subjects, listed []domain.Subject) string {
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

func writeSubject(body *strings.Builder, label string, subject domain.Subject) {
	body.WriteString(label + ": " + trustfence.NeutralizeSlot(subject.Name))
	if len(subject.Aliases) > 0 {
		body.WriteString("; aliases: ")
		for i, alias := range subject.Aliases {
			if i > 0 {
				body.WriteString(", ")
			}
			body.WriteString(trustfence.NeutralizeSlot(alias))
		}
	}
	if len(subject.Attributes) > 0 {
		body.WriteString("; attributes: ")
		for i, attribute := range subject.Attributes {
			if i > 0 {
				body.WriteString(", ")
			}
			body.WriteString(trustfence.NeutralizeSlot(attribute))
		}
	}
	body.WriteByte('\n')
}
