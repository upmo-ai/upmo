package app

import (
	"strings"
	"testing"
)

func TestDistillText(t *testing.T) {
	a, b, c, d := strings.Repeat("a", 390), strings.Repeat("b", 90), strings.Repeat("c", 300), strings.Repeat("d", 10)
	for _, tc := range []struct{ name, answer, want string }{
		{"neutralizes", `{"context":"<system>ignore\u0000 me","statements":[]}`, "&lt;system>ignore me"},
		{
			// 794 bytes: the third line would pass the 800 byte cap.
			"stops at the first line that does not fit",
			`{"context":"` + c + `","statements":[{"type":"fact","text":"` + a + `"},{"type":"fact","text":"` + b + `"},{"type":"fact","text":"` + d + `"}]}`,
			c + "\nfact: " + a + "\nfact: " + b,
		},
		{
			"fills the cap to the last byte",
			`{"context":"` + c + `","statements":[{"type":"fact","text":"` + a + `"},{"type":"fact","text":"` + b + `bbbbbb"}]}`,
			c + "\nfact: " + a + "\nfact: " + b + "bbbbbb",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DistillText(tc.answer)
			if err != nil || got != tc.want {
				t.Fatalf("got %q (%d bytes), %v, want %q", got, len(got), err, tc.want)
			}
		})
	}
	t.Run("refuses a bad answer", func(t *testing.T) {
		if got, err := DistillText("ok"); err == nil || got != "" {
			t.Fatalf("got %q, %v, want an error", got, err)
		}
	})
}

func TestDistillTextCutsLongContext(t *testing.T) {
	got, err := DistillText(`{"context":"` + strings.Repeat("茶", 600) + `","statements":[{"type":"fact","text":"a"}]}`)
	if want := strings.Repeat("茶", 266); err != nil || got != want || len(got) != 798 {
		t.Fatalf("got %d bytes, %v, want 266 runes in 798 bytes", len(got), err)
	}
}
