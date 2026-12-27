package domain

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestValidateShare(t *testing.T) {
	const owner = "018f3b2c-7a10-7c4a-8e11-111111111111"
	const other = "018f3b2c-7a10-7c4a-8e11-222222222222"
	own := ShareGrant{SubjectType: SharePerson, SubjectID: owner, Role: ShareOwner}
	cases := []struct {
		name   string
		update ShareUpdate
		want   []ShareGrant
		refuse string
	}{
		{"keeps every grant but the owner", ShareUpdate{Visibility: VisibilityTeam, Grants: []ShareGrant{own, {SharePerson, strings.ToUpper(other), ShareViewer}}},
			[]ShareGrant{{SharePerson, other, ShareViewer}}, ""},
		{"unknown visibility", ShareUpdate{Visibility: "world", Grants: []ShareGrant{own}}, nil, "unknown visibility"},
		{"owner missing", ShareUpdate{Visibility: VisibilityPrivate}, nil, "the owner cannot be removed"},
		{"owner demoted", ShareUpdate{Visibility: VisibilityPrivate, Grants: []ShareGrant{{SharePerson, owner, ShareEditor}}}, nil, "the owner cannot be changed"},
		{"second owner", ShareUpdate{Visibility: VisibilityPrivate, Grants: []ShareGrant{own, {SharePerson, other, ShareOwner}}}, nil, "a role must be editor or viewer"},
		{"listed twice", ShareUpdate{Visibility: VisibilityPrivate, Grants: []ShareGrant{own, {ShareTeam, other, ShareViewer}, {ShareTeam, other, ShareEditor}}}, nil, "that access is listed twice"},
		{"role subject", ShareUpdate{Visibility: VisibilityPrivate, Grants: []ShareGrant{own, {"role", other, ShareViewer}}}, nil, "share with a person or a team"},
	}
	for _, c := range cases {
		got, err := ValidateShare(c.update, owner)
		if c.refuse != "" {
			var refusal ShareRefusal
			if !errors.As(err, &refusal) || refusal.Text != c.refuse {
				t.Fatalf("%s: err = %v, want %q", c.name, err, c.refuse)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Fatalf("%s: = %+v, %v, want %+v", c.name, got, err, c.want)
		}
	}
}
