package app

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

// TestAutoOpenDigestBytes pins the digest to the exact bytes stored
// open_digest rows were made from, HTML escapes included.
func TestAutoOpenDigestBytes(t *testing.T) {
	for _, tc := range []struct {
		goal, agent string
		budget      int64
		bytes       string
	}{
		{"Big budget", "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa", 3000000, `{"auto_run":true,"goal":"Big budget","agent_id":"018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa","budget":3000000}`},
		{"a<b&c>", "x", 1, `{"auto_run":true,"goal":"a\u003cb\u0026c\u003e","agent_id":"x","budget":1}`},
	} {
		sum := sha256.Sum256([]byte(tc.bytes))
		got, err := AutoOpenDigest(tc.goal, tc.agent, tc.budget)
		if err != nil || got != hex.EncodeToString(sum[:]) {
			t.Fatalf("AutoOpenDigest(%q) = %s %v, want sha256 of %s", tc.goal, got, err, tc.bytes)
		}
	}
}
