package domain

import (
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const (
	citeU1 = "018f3b2c-7a10-7c4a-8e11-111111111111"
	citeU9 = "018f3b2c-7a10-7c4a-8e11-999999999999"
)

func allowedOf(title string, ids ...[3]any) map[string]Citation {
	allowed := map[string]Citation{}
	for _, id := range ids {
		c := Citation{SourceID: id[0].(string), Revision: id[1].(int), Seq: id[2].(int), Title: title}
		c.ID = FormatCitationID(c.SourceID, c.Revision, c.Seq)
		allowed[c.ID] = c
	}
	return allowed
}

func citedIDs(cited []Citation) []string {
	ids := []string{}
	for _, c := range cited {
		ids = append(ids, c.ID)
	}
	return ids
}

// UPM-337 2.a
func TestVerifyCitationsRejectsWrongRevisionOrSeq(t *testing.T) {
	allowed := allowedOf("Policy", [3]any{citeU1, 2, 4})
	got, cited := VerifyCitations("Old rev ["+citeU1+":1:4]. Wrong seq ["+citeU1+":2:5].", allowed)
	if want := "Old rev [unsourced]. Wrong seq [unsourced]."; got != want || len(cited) != 0 {
		t.Fatalf("cleaned = %q cited = %v, want %q and none", got, cited, want)
	}
}

// UPM-337 3.a
func TestVerifyCitationsDropsUnreadAndMarksSentenceUnsourced(t *testing.T) {
	allowed := allowedOf("Review Policy", [3]any{citeU1, 1, 0})
	got, cited := VerifyCitations("The policy requires two reviewers ["+citeU1+":1:0]. Backups run hourly ["+citeU9+":1:0].", allowed)
	if want := "The policy requires two reviewers [" + citeU1 + ":1:0]. Backups run hourly [unsourced]."; got != want {
		t.Fatalf("cleaned = %q, want %q", got, want)
	}
	want := []Citation{{ID: citeU1 + ":1:0", SourceID: citeU1, Revision: 1, Seq: 0, Title: "Review Policy"}}
	if !reflect.DeepEqual(cited, want) {
		t.Fatalf("cited = %+v, want %+v", cited, want)
	}
}

// UPM-337 3.b
func TestVerifyCitationsSentenceBoundaryEdgeCases(t *testing.T) {
	const (
		u2 = "018f3b2c-7a10-7c4a-8e11-222222222222"
		u3 = "018f3b2c-7a10-7c4a-8e11-333333333333"
	)
	allowed := allowedOf("Policy", [3]any{citeU1, 1, 0})
	kept := "[" + citeU1 + ":1:0]"
	for _, tc := range []struct {
		name, in, want string
		cited          []string
	}{
		{"empty", "", "", []string{}},
		{"mixed", "See " + kept + " and [" + citeU9 + ":1:0].", "See " + kept + " and [unsourced].", []string{citeU1 + ":1:0"}},
		{"two invalid", "Both [" + u2 + ":1:0] and [" + u3 + ":1:0] fail.", "Both and fail [unsourced].", []string{}},
		{"newline split", "- Item A [" + citeU9 + ":1:0]\n- Item B " + kept, "- Item A [unsourced]\n- Item B " + kept, []string{citeU1 + ":1:0"}},
		{"only a citation", "[" + citeU9 + ":1:0]", "[unsourced]", []string{}},
		{"already marked", "Claim [" + citeU9 + ":1:0] [unsourced].", "Claim [unsourced].", []string{}},
		{"uppercase", "Policy [018F3B2C-7A10-7C4A-8E11-111111111111:1:0].", "Policy " + kept + ".", []string{citeU1 + ":1:0"}},
		{"malformed numbers", "Zero rev [" + citeU1 + ":0:0]. Padded [" + citeU1 + ":1:00]. Padded rev [" + citeU1 + ":01:0].", "Zero rev [unsourced]. Padded [unsourced]. Padded rev [unsourced].", []string{}},
		{"non-uuid brackets", "See [1], [notes], and [not-a-uuid:1:0].", "See [1], [notes], and [not-a-uuid:1:0].", []string{}},
		{"nested forgery of a read chunk", "Real " + kept + " fake [" + citeU1 + ":1:[" + u2 + ":1:0]0].", "Real " + kept + " fake [unsourced].", []string{citeU1 + ":1:0"}},
		{"adjacent unread", "A [" + u2 + ":1:0][" + u3 + ":1:0] B.", "A B [unsourced].", []string{}},
		{"unread before kept", "See [" + citeU9 + ":1:0]" + kept + ".", "See " + kept + " [unsourced].", []string{citeU1 + ":1:0"}},
		{"unread after kept", "See " + kept + "[" + citeU9 + ":1:0][" + u2 + ":1:0].", "See " + kept + " [unsourced].", []string{citeU1 + ":1:0"}},
		{"marked before the drop", "Claim [unsourced] continues [" + citeU9 + ":1:0].", "Claim continues [unsourced].", []string{}},
		{"marked twice", "Claim [" + citeU9 + ":1:0] [unsourced] [unsourced].", "Claim [unsourced].", []string{}},
		{"marks of an unaffected sentence", "Kept [unsourced] [unsourced]. Drop [" + citeU9 + ":1:0].", "Kept [unsourced] [unsourced]. Drop [unsourced].", []string{}},
		{"token joined by a dropped mark", "Claim [" + u2 + ":1:[unsourced]0] and [" + citeU9 + ":1:0].", "Claim and [unsourced].", []string{}},
		{"no-break space", "Claim [" + citeU9 + ":1:0].\u00a0Next sentence.", "Claim [unsourced].\u00a0Next sentence.", []string{}},
	} {
		got, cited := VerifyCitations(tc.in, allowed)
		if got != tc.want || !reflect.DeepEqual(citedIDs(cited), tc.cited) {
			t.Errorf("%s: cleaned = %q cited = %v, want %q %v", tc.name, got, citedIDs(cited), tc.want, tc.cited)
		}
	}
}

// Dropping the inner token must not leave the outer one behind.
func TestVerifyCitationsNestedForgeryWithNothingRead(t *testing.T) {
	got, cited := VerifyCitations("["+citeU1+":1:[018f3b2c-7a10-7c4a-8e11-222222222222:1:0]0]", nil)
	if got != "[unsourced]" || len(cited) != 0 {
		t.Fatalf("cleaned = %q cited = %v, want [unsourced] and none", got, cited)
	}
}

// UPM-337 11.a
func TestVerifyCitationsHostileInputIsLinear(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"nested", strings.Repeat("["+citeU1+":1:", 1520) + strings.Repeat("0]", 1600), strings.Repeat("0]", 80) + " [unsourced]"},
		{"adjacent", strings.Repeat("a", 33) + strings.Repeat("["+citeU9+":1:0]", 1523) + ".", strings.Repeat("a", 33) + " [unsourced]."},
		{"many sentences", strings.Repeat("x. ", 21319) + "[" + citeU9 + ":1:0].", strings.Repeat("x. ", 21319) + "[unsourced]."}, // 13.a
	} {
		t.Run(tc.name, func(t *testing.T) {
			if n := utf8.RuneCountInString(tc.in); n != 64000 {
				t.Fatalf("input = %d runes, want 64000", n)
			}
			start := time.Now()
			got, cited := VerifyCitations(tc.in, nil)
			took := time.Since(start)
			t.Logf("took %v", took)
			if got != tc.want || len(cited) != 0 {
				t.Errorf("cleaned = %.80q (%d bytes) cited = %d, want %.80q (%d bytes) and none", got, len(got), len(cited), tc.want, len(tc.want))
			}
			if took >= 500*time.Millisecond {
				t.Errorf("took %v, want under 500ms", took)
			}
		})
	}
}

// UPM-337 4.a
func TestVerifyCitationsFiveReadTwoCitedListsOnlyTwoInOrder(t *testing.T) {
	allowed := allowedOf("Handbook", [3]any{citeU1, 1, 0}, [3]any{citeU1, 1, 1}, [3]any{citeU1, 1, 2}, [3]any{citeU1, 1, 3}, [3]any{citeU1, 1, 4})
	in := "First [" + citeU1 + ":1:3]. Second [" + citeU1 + ":1:1]. Again [" + citeU1 + ":1:3]."
	got, cited := VerifyCitations(in, allowed)
	if got != in {
		t.Fatalf("cleaned = %q, want it unchanged", got)
	}
	if want := []string{citeU1 + ":1:3", citeU1 + ":1:1"}; !reflect.DeepEqual(citedIDs(cited), want) {
		t.Fatalf("cited = %v, want %v", citedIDs(cited), want)
	}
}

// UPM-337 5.a
func TestBytesCoveredPagingIntervals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ranges []ByteRange
		want   bool
	}{
		{"empty", nil, false},
		{"partial", []ByteRange{{0, 60}}, false},
		{"gap", []ByteRange{{0, 40}, {50, 100}}, false},
		{"out of order", []ByteRange{{50, 100}, {0, 50}}, true},
		{"overlapping", []ByteRange{{0, 60}, {40, 100}}, true},
		{"single shot", []ByteRange{{0, 100}}, true},
	} {
		if got := BytesCovered(tc.ranges, 100); got != tc.want {
			t.Errorf("%s: covered = %v, want %v", tc.name, got, tc.want)
		}
	}
}
