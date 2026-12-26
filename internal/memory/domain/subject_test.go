package domain

import "testing"

func TestResolveSubject(t *testing.T) {
	me := Subject{ID: "me", Name: "Ada Lovelace", IdentityID: "ada"}
	rana := Subject{ID: "rana", Name: "Rana Ahmed", Aliases: []string{"Rana A."}, IdentityID: "rana"}
	aziz := Subject{ID: "aziz", Name: "Rana Aziz", IdentityID: "aziz"}
	sameNameMember := Subject{ID: "same-name-member", Name: "Rana Ahmed", IdentityID: "same-name-member"}
	storedRana := Subject{ID: "stored-rana", Name: "Rana Ahmed"}
	otherStoredRana := Subject{ID: "other-stored-rana", Name: "Rana Ahmed"}
	for _, tc := range []struct {
		name         string
		input        string
		subjects     []Subject
		listed       []Subject
		wantID       string
		wantName     string
		wantIdentity string
	}{
		{"me", "me", []Subject{me}, nil, "me", "Ada Lovelace", "ada"},
		{"stored name", "Ada Lovelace", []Subject{me}, nil, "me", "Ada Lovelace", "ada"},
		{"alias", "Rana A.", []Subject{rana}, nil, "rana", "Rana Ahmed", "rana"},
		{"stored name ignores case and spacing", "  rAnA   aHmEd  ", []Subject{rana}, nil, "rana", "Rana Ahmed", "rana"},
		{"member prefix", "Rana", nil, []Subject{rana}, "rana", "Rana Ahmed", "rana"},
		{"member initials", "Rana A.", nil, []Subject{rana}, "rana", "Rana Ahmed", "rana"},
		{"member mention", "@rana", nil, []Subject{rana}, "rana", "Rana Ahmed", "rana"},
		{"own full name", "Ada Lovelace", nil, nil, "", "Ada Lovelace", "ada"},
		{"own first name", "Ada", nil, nil, "", "Ada Lovelace", "ada"},
		{"own first name is ambiguous", "Ada", nil, []Subject{{ID: "byron", Name: "Ada Byron", IdentityID: "byron"}}, "", "Ada", ""},
		{"ambiguous listed members", "Rana", nil, []Subject{rana, aziz}, "", "Rana", ""},
		{"ambiguous stored subjects do not use listed member", "Rana Ahmed", []Subject{storedRana, otherStoredRana}, []Subject{rana}, "", "Rana Ahmed", ""},
		{"identical listed members", "Rana Ahmed", nil, []Subject{rana, sameNameMember}, "", "Rana Ahmed", ""},
		{"identical stored subjects", "Rana Ahmed", []Subject{storedRana, otherStoredRana}, nil, "", "Rana Ahmed", ""},
		{"not a member suffix", "Ahmed", nil, []Subject{rana}, "", "Ahmed", ""},
		{"unknown", "Acme Ltd", nil, nil, "", "Acme Ltd", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveSubject("ada", "Ada Lovelace", tc.subjects, tc.listed, tc.input)
			if got.ID != tc.wantID || got.Name != tc.wantName || got.IdentityID != tc.wantIdentity {
				t.Fatalf("ResolveSubject(%q) = %+v, want id=%q name=%q identity=%q", tc.input, got, tc.wantID, tc.wantName, tc.wantIdentity)
			}
		})
	}
}
