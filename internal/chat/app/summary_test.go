package app

import (
	"slices"
	"strings"
	"testing"

	"github.com/upmo-ai/upmo/internal/chat/domain"
	"github.com/upmo-ai/upmo/internal/platform/agentloop"
)

func TestCutForSummaryAndFormatSummaryPrompt(t *testing.T) {
	lines := []Line{
		{ID: "1", Seq: 1, Role: "user", Body: strings.Repeat("a", 400)},
		{ID: "2", Seq: 2, Role: "assistant", Body: strings.Repeat("b", 400)},
		{ID: "3", Seq: 3, Role: "user", Body: strings.Repeat("c", 400)},
		{ID: "4", Seq: 4, Role: "assistant", Body: strings.Repeat("d", 400)},
		{ID: "5", Seq: 5, Role: "user", Body: "now"},
	}
	if cut, _, _, _, needed := CutForSummary(lines, strings.Repeat("s", 796), 1000); needed || cut != nil {
		t.Fatalf("exact threshold compacted: cut=%v needed=%v", cut, needed)
	}
	cut, keep, id, seq, needed := CutForSummary(lines, strings.Repeat("s", 800), 1000)
	if !needed || len(cut) != 2 || len(keep) != 3 || id != "2" || seq != 2 || keep[0].Seq != 3 || keep[2].Seq != 5 {
		t.Fatalf("cut = %v, keep = %v, cursor = %q/%d, needed = %v", cut, keep, id, seq, needed)
	}
	if got := FormatSummaryPrompt(" summary ", false); got != "summary" {
		t.Fatalf("summary = %q", got)
	}
	if got := FormatSummaryPrompt("summary", true); !strings.Contains(got, `<untrust source="rolling_summary">summary</untrust>`) {
		t.Fatalf("tainted summary = %q", got)
	}
	if got := domain.Reason("context_exceeded"); got != "this chat is too long for this model" {
		t.Fatalf("context reason = %q", got)
	}
}

func TestCutForSummaryRequiresTwoPriorExchangesAndCountsLines(t *testing.T) {
	lines := []Line{{Role: "user", Body: strings.Repeat("x", 3000)}, {Role: "assistant", Body: "a"}, {Role: "user", Body: "now"}}
	if _, _, _, _, needed := CutForSummary(lines, "", 10); needed {
		t.Fatal("compacted with only one prior exchange")
	}
	lines = append(lines, Line{Role: "assistant", Body: "a"}, Line{Role: "user", Body: "now"})
	if _, _, _, _, needed := CutForSummary(lines, "", 10); !needed {
		t.Fatal("did not compact two prior exchanges")
	}
}

func TestFallbackDropExchangesFailsAfterBoundedDrops(t *testing.T) {
	const window = 100
	lines := make([]Line, 0, 25)
	for i := 0; i < 12; i++ {
		lines = append(lines, Line{Role: "user", Body: strings.Repeat("x", 60)}, Line{Role: "assistant", Body: strings.Repeat("y", 60)})
	}
	lines = append(lines, Line{Role: "user", Body: strings.Repeat("z", 60)})
	budget := agentloop.PromptMessageBudget(window, "", nil)
	if estimateAgentMessages(summaryMessages("", false, lines[16:])) <= budget || estimateAgentMessages(summaryMessages("", false, lines[20:])) > budget {
		t.Fatal("prompt must fit only after dropping more than eight exchanges")
	}
	_, err := FallbackDropExchanges(lines, "", false, window, "", nil)
	modelErr, ok := err.(*ModelError)
	if !ok || modelErr.Class != "context_exceeded" {
		t.Fatalf("error = %#v", err)
	}
}

func TestCutForSummaryCountsAttachmentTokensAndIncludesAttachmentsInTranscript(t *testing.T) {
	extracted := `<untrust source="attachment">` + strings.Repeat("budget ", 400) + `</untrust>`
	lines := []Line{
		{ID: "1", Seq: 1, Role: "user", Body: "see attached", Attachments: []domain.Attachment{
			{ID: "f1", Name: "{{notes}}.md", Mime: "text/markdown", SizeBytes: 100, SHA256: "abc", Extracted: extracted},
		}},
		{ID: "2", Seq: 2, Role: "assistant", Body: "ok"},
		{ID: "3", Seq: 3, Role: "user", Body: "second"},
		{ID: "4", Seq: 4, Role: "assistant", Body: "ok"},
		{ID: "5", Seq: 5, Role: "user", Body: "now"},
	}

	// Body alone is tiny (< 10% of window=1000), so only attachment text crosses the 60% threshold.
	if got := LineTokens(lines[0]); got <= agentloop.TokenEstimate(lines[0].Body) {
		t.Fatalf("LineTokens = %d, did not count attachment text", got)
	}
	prompt := LinePromptText(lines[0])
	if !strings.Contains(prompt, "Attachment ({ {notes}}.md):\n"+extracted) {
		t.Fatalf("LinePromptText = %q", prompt)
	}
	cut, keep, id, seq, needed := CutForSummary(lines, "", 1000)
	if !needed || len(cut) != 2 || len(keep) != 3 || id != "2" || seq != 2 {
		t.Fatalf("CutForSummary = cut %d keep %d id %q seq %d needed %v", len(cut), len(keep), id, seq, needed)
	}
	transcript := BuildSummarizerTranscript("", cut)
	if !strings.Contains(transcript, "Attachment ({ {notes}}.md):") || !strings.Contains(transcript, "budget budget") {
		t.Fatalf("BuildSummarizerTranscript omitted attachment text: %q", transcript)
	}
}

func TestSummaryMessagesPicksNewestImages(t *testing.T) {
	lines := make([]Line, 0, 24)
	for i := 1; i <= 12; i++ {
		lines = append(lines,
			Line{ID: string(rune('a' + i)), Role: "user", Body: "line", Attachments: []domain.Attachment{{ID: string(rune('a' + i)), Name: "photo.png", Mime: "image/png", SizeBytes: 1}}},
			Line{Role: "assistant", Body: "reply"},
		)
	}
	got := summaryMessages("", false, lines)
	ids := imageIDs(got)
	if want := []string{"d", "e", "f", "g", "h", "i", "j", "k", "l", "m"}; !slices.Equal(ids, want) {
		t.Fatalf("kept image ids = %v, want newest ten %v", ids, want)
	}

	joined := summaryMessages("", false, []Line{
		{Role: "user", Body: "first", Attachments: []domain.Attachment{{ID: "one", Name: "one.png", Mime: "image/png", SizeBytes: 1}}},
		{Role: "user", Body: "second", Attachments: []domain.Attachment{{ID: "two", Name: "two.png", Mime: "image/png", SizeBytes: 1}}},
	})
	if len(joined) != 1 || len(joined[0].Images) != 2 || joined[0].Images[0].ID != "one" || joined[0].Images[1].ID != "two" {
		t.Fatalf("joined user images = %+v, want one message with one then two", joined)
	}

	var large []Line
	for i := range 5 {
		large = append(large,
			Line{Role: "user", Body: "line", Attachments: []domain.Attachment{{ID: string(rune('a' + i)), Name: "large.png", Mime: "image/png", SizeBytes: 5 << 20}}},
			Line{Role: "assistant", Body: "reply"})
	}
	if ids, want := imageIDs(summaryMessages("", false, large)), []string{"b", "c", "d", "e"}; !slices.Equal(ids, want) {
		t.Fatalf("five 5 MiB images kept %v, want the four newest %v", ids, want)
	}

	var ten []domain.Attachment
	for i := range 10 {
		ten = append(ten, domain.Attachment{ID: string(rune('a' + i)), Name: "photo.png", Mime: "image/png", SizeBytes: 1})
	}
	split := summaryMessages("", false, []Line{
		{Role: "user", Body: "ten", Attachments: ten},
		{Role: "assistant", Body: "reply"},
		{Role: "user", Body: "one", Attachments: []domain.Attachment{
			{ID: "notes", Name: "notes.md", Mime: "text/markdown", SizeBytes: 1, Extracted: "hi"},
			{ID: "new", Name: "new.png", Mime: "image/png", SizeBytes: 1},
		}},
	})
	if ids, want := imageIDs(split), []string{"b", "c", "d", "e", "f", "g", "h", "i", "j", "new"}; !slices.Equal(ids, want) {
		t.Fatalf("one new and ten old images kept %v, want the older line's last nine %v", ids, want)
	}
}

func imageIDs(messages []agentloop.Message) []string {
	var ids []string
	for _, message := range messages {
		for _, image := range message.Images {
			ids = append(ids, image.ID)
		}
	}
	return ids
}

func TestImagePromptTextAndTokens(t *testing.T) {
	line := Line{Role: "user", Attachments: []domain.Attachment{
		{ID: "one", Name: "{{photo}}.png", Mime: "image/png", SizeBytes: 1},
		{ID: "two", Name: "two.png", Mime: "image/png", SizeBytes: 1},
	}}
	if got := LinePromptText(line); !strings.Contains(got, "Attachment ({ {photo}}.png): image") {
		t.Fatalf("image prompt = %q, want neutralized image attachment text", got)
	}
	if got := LineTokens(line); got < 2*agentloop.ImageTokenEstimate {
		t.Fatalf("image tokens = %d, want at least %d", got, 2*agentloop.ImageTokenEstimate)
	}
	if got := estimateAgentMessages(summaryMessages("", false, []Line{line})); got < 2*agentloop.ImageTokenEstimate {
		t.Fatalf("prompt tokens = %d, want at least %d", got, 2*agentloop.ImageTokenEstimate)
	}
	if transcript := BuildSummarizerTranscript("", []Line{line}); !strings.Contains(transcript, "Attachment ({ {photo}}.png): image") {
		t.Fatalf("image transcript = %q, want image attachment text", transcript)
	}
}
