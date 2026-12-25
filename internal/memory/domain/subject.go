package domain

type Subject struct {
	ID         string
	Name       string
	Aliases    []string
	Attributes []string
	IdentityID string
}

func ResolveSubject(string, string, []Subject, []Subject, string) Subject {
	return Subject{}
}
