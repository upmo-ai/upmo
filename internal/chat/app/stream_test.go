package app

import (
	"reflect"
	"testing"

	"github.com/upmo-ai/upmo/internal/chat/domain"
)

func TestMaskStreamEvent(t *testing.T) {
	const (
		author  = "018f3b2c-7a10-7c4a-8e11-111111111111"
		viewer  = "018f3b2c-7a10-7c4a-8e11-222222222222"
		account = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa01"
		agent   = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa03"
	)
	str := func(s string) *string { return &s }
	// One shared line, as the hub hands the same event to every stream.
	authorID, accountID, agentID, route, model := str(author), str(account), str(agent), str("fast"), str("gpt-x")
	line := func(by *string) StreamEvent {
		return StreamEvent{ID: "e1", Kind: EventLine, Line: Line{
			ID: "l1", Seq: 1, Role: "user", Body: "hi", AuthorID: by,
			Route: route, PinAccount: accountID, PinModel: model, AgentID: agentID,
		}}
	}
	masked := func(e StreamEvent) StreamEvent {
		e.Line.PinAccount, e.Line.AgentID = nil, nil
		return e
	}

	cases := []struct {
		name   string
		in     StreamEvent
		viewer string
		want   StreamEvent
	}{
		{"author keeps the picks", line(authorID), author, line(authorID)},
		{"other viewer loses account and agent", line(authorID), viewer, masked(line(authorID))},
		{"empty viewer", line(authorID), "", masked(line(authorID))},
		{"nil author", line(nil), viewer, masked(line(nil))},
		{"nil author and empty viewer", line(nil), "", masked(line(nil))},
		{"empty author", line(str("")), viewer, masked(line(str("")))},
		{"empty author and empty viewer", line(str("")), "", masked(line(str("")))},
		{"delta passes", StreamEvent{ID: "d1", Kind: EventDelta, LineID: "l1", Seq: 2, Body: "x"}, viewer,
			StreamEvent{ID: "d1", Kind: EventDelta, LineID: "l1", Seq: 2, Body: "x"}},
		{"status passes", StreamEvent{ID: "s1", Kind: EventStatus, LineID: "l1", Notice: Notice{}}, "",
			StreamEvent{ID: "s1", Kind: EventStatus, LineID: "l1", Notice: Notice{}}},
		{"empty event passes", StreamEvent{}, viewer, StreamEvent{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := c.in
			got := MaskStreamEvent(in, c.viewer)
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("got %+v, want %+v", got.Line, c.want.Line)
			}
			if !reflect.DeepEqual(in, c.in) {
				t.Fatalf("input changed: %+v", in.Line)
			}
		})
	}

	// Route and model stay for a non-author, as GET /api/chats/{id} sends them.
	other := MaskStreamEvent(line(authorID), viewer)
	if other.Line.Route != route || *other.Line.Route != "fast" || other.Line.PinModel != model || *other.Line.PinModel != "gpt-x" {
		t.Fatalf("route %v model %v", other.Line.Route, other.Line.PinModel)
	}
	// Masking for one viewer never writes through the shared pointers.
	shared := line(authorID)
	_ = MaskStreamEvent(shared, viewer)
	mine := MaskStreamEvent(shared, author)
	if *accountID != account || *agentID != agent || *authorID != author || *route != "fast" || *model != "gpt-x" {
		t.Fatalf("shared targets changed: %s %s %s %s %s", *accountID, *agentID, *authorID, *route, *model)
	}
	if mine.Line.PinAccount == nil || *mine.Line.PinAccount != account || mine.Line.AgentID == nil || *mine.Line.AgentID != agent {
		t.Fatalf("author after another viewer: %v %v", mine.Line.PinAccount, mine.Line.AgentID)
	}
}

func TestLimitFactsAreMaskedForAnyoneButTheAsker(t *testing.T) {
	const (
		asker = "018f3b2c-7a10-7c4a-8e11-111111111111"
		other = "018f3b2c-7a10-7c4a-8e11-222222222222"
	)
	facts := []domain.Attempt{{Model: "m1", Class: "timeout"}, {Model: "m2", Class: "limit_reached", Limit: "person", ResetsOn: "2027-01-01"}}
	bare := []domain.Attempt{{Model: "m1", Class: "timeout"}, {Model: "m2", Class: "limit_reached"}}
	reply := func(askerID string) StreamEvent {
		return StreamEvent{ID: "e1", Kind: EventLine, Line: Line{ID: "l2", Role: "assistant", Status: "failed", AskerID: askerID, Attempts: facts}}
	}
	for _, c := range []struct {
		name, asker, viewer string
		want                []domain.Attempt
	}{
		{"asker", asker, asker, facts},
		{"other viewer", asker, other, bare},
		{"empty viewer", asker, "", bare},
		{"empty asker", "", other, bare},
		{"empty asker and viewer", "", "", bare},
	} {
		got := MaskStreamEvent(reply(c.asker), c.viewer)
		if !reflect.DeepEqual(got.Line.Attempts, c.want) {
			t.Fatalf("%s: SSE attempts = %+v, want %+v", c.name, got.Line.Attempts, c.want)
		}
		if line := MaskLimitFacts(reply(c.asker).Line, c.viewer); !reflect.DeepEqual(line.Attempts, c.want) {
			t.Fatalf("%s: GET attempts = %+v, want %+v", c.name, line.Attempts, c.want)
		}
	}
	// Viewers share one event: masking it for one leaves the next one's intact.
	shared := reply(asker)
	_ = MaskStreamEvent(shared, other)
	if mine := MaskStreamEvent(shared, asker); !reflect.DeepEqual(mine.Line.Attempts, facts) || facts[1].Limit != "person" {
		t.Fatalf("asker after another viewer = %+v", mine.Line.Attempts)
	}
	// A line with no attempts keeps its nil slice.
	if got := MaskLimitFacts(Line{ID: "l1"}, other); got.Attempts != nil {
		t.Fatalf("attempts = %#v", got.Attempts)
	}
}
