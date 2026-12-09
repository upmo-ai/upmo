package agentloop

import (
	"strings"
	"testing"
)

func TestScopedCallIDDisjoint(t *testing.T) {
	long := strings.Repeat("a", 200)
	hashed := ScopedCallID(1, long)
	if !strings.HasPrefix(hashed, "t1:sha256:") || len(hashed) != len("t1:sha256:")+64 {
		t.Fatalf("ScopedCallID(1, long) = %q", hashed)
	}
	// A provider id that equals the hashed form of another id is hashed too.
	if got := ScopedCallID(1, strings.TrimPrefix(hashed, "t1:")); got == hashed || !strings.HasPrefix(got, "t1:sha256:") {
		t.Fatalf("ScopedCallID of a sha256: id = %q, collides with or differs in form from %q", got, hashed)
	}
	if got := ScopedCallID(1, "c1"); got != "t1:c1" {
		t.Fatalf("ScopedCallID(1, c1) = %q, want t1:c1", got)
	}
	if got := ScopedCallID(3, " sha256-like "); got != "t3:sha256-like" {
		t.Fatalf("ScopedCallID(3, sha256-like) = %q, want t3:sha256-like", got)
	}
}
