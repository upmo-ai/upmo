package app

import (
	"testing"
	"time"
)

// A person keeps at most five sign-ins pending, each person on their own, and
// every start forgets the sign-ins that expired.
func TestOpenRouterSweepDropsExpiredSignIns(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	signIn := &OpenRouter{PublicURL: "https://upmo.test", Now: func() time.Time { return now }}

	var oldest string
	for range 6 {
		started, err := signIn.Start("ada")
		if err != nil {
			t.Fatal(err)
		}
		if oldest == "" {
			oldest = started.State
		}
		// A second between starts, so the first is the one that expires first.
		now = now.Add(time.Second)
	}
	if len(signIn.pending) != openRouterPendingMost {
		t.Fatalf("%d sign-ins are pending, want %d", len(signIn.pending), openRouterPendingMost)
	}
	if _, kept := signIn.pending[oldest]; kept {
		t.Fatal("the oldest sign-in is still pending")
	}

	// Another person's sign-ins are counted on their own.
	if _, err := signIn.Start("bob"); err != nil {
		t.Fatal(err)
	}
	if len(signIn.pending) != openRouterPendingMost+1 {
		t.Fatalf("%d sign-ins are pending, want %d", len(signIn.pending), openRouterPendingMost+1)
	}

	// Eleven minutes on, everything has expired. The next start forgets it.
	now = now.Add(openRouterStateTTL + time.Minute)
	if _, err := signIn.Start("ada"); err != nil {
		t.Fatal(err)
	}
	if len(signIn.pending) != 1 {
		t.Fatalf("%d sign-ins are pending after the sweep, want 1", len(signIn.pending))
	}
}

// A sign-in is spent by the owner alone: another person's attempt is refused
// and leaves it, and a spent or expired one is gone.
func TestOpenRouterSignInsAreSpentOnce(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	signIn := &OpenRouter{PublicURL: "https://upmo.test", Now: func() time.Time { return now }}
	started, err := signIn.Start("ada")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := signIn.take("bob", started.State); err != ErrOpenRouterExpired {
		t.Fatalf("bob's attempt = %v, want expired", err)
	}
	if _, kept := signIn.pending[started.State]; !kept {
		t.Fatal("another person's attempt removed the sign-in")
	}
	sign, err := signIn.take("ada", started.State)
	if err != nil || sign.user != "ada" || sign.verifier == "" {
		t.Fatalf("ada's attempt = %+v, %v", sign, err)
	}
	if _, err := signIn.take("ada", started.State); err != ErrOpenRouterExpired {
		t.Fatalf("a second attempt by ada = %v, want expired", err)
	}

	// Started before the clock moves, so it is not born expired.
	started, err = signIn.Start("ada")
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(openRouterStateTTL + time.Second)
	if _, err := signIn.take("ada", started.State); err != ErrOpenRouterExpired {
		t.Fatalf("an expired sign-in = %v, want expired", err)
	}
	if _, kept := signIn.pending[started.State]; kept {
		t.Fatal("an expired sign-in stayed pending")
	}

	// A server with no public URL cannot start one.
	if _, err := (&OpenRouter{}).Start("ada"); err != ErrOpenRouterNotSetUp {
		t.Fatalf("start without a public URL = %v, want not set up", err)
	}
}
