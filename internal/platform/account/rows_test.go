package account

import (
	"context"
	"testing"
)

// TestAccountRowsOrder: tasks change, then notifications, then tasks again,
// each read by a fast stream between two reads of a slow one. The slow
// stream's next read names both lists, oldest change first, with rising ids
// above its cursor, so the hub, which skips an id at or below the cursor it
// has reached, loses neither.
func TestAccountRowsOrder(t *testing.T) {
	ctx := context.Background()
	version := map[string]int{}
	reader := func(list string) Reader[string] {
		return Reader[string]{List: list, Read: func(context.Context, string) (any, error) { return version[list], nil }}
	}
	r := newRows([]Reader[string]{reader("tasks"), reader("approvals"), reader("notifications")})
	read := func(after string) []Change {
		t.Helper()
		tail, err := r.Tail(ctx, "access", "ann", after, 500)
		if err != nil {
			t.Fatal(err)
		}
		if tail.More || tail.Finished || tail.HasSummary {
			t.Fatalf("tail = %+v, want no More, Finished or HasSummary", tail)
		}
		return tail.Events
	}
	names := func(changes []Change) []string {
		out := make([]string, len(changes))
		for i, c := range changes {
			out[i] = c.List
		}
		return out
	}
	want := func(label string, got []Change, after string, lists ...string) {
		t.Helper()
		if len(got) != len(lists) {
			t.Fatalf("%s: lists = %v, want %v", label, names(got), lists)
		}
		prev := after
		for i, c := range got {
			if c.List != lists[i] || c.ID <= prev || (after != "" && len(c.ID) != len(after)) {
				t.Fatalf("%s: changes = %+v after %q, want %v in rising order of fixed-width ids", label, got, after, lists)
			}
			prev = c.ID
		}
	}

	opened := read("")
	want("open", opened, "", "tasks", "approvals", "notifications")
	slow := opened[len(opened)-1].ID
	if again := read(""); len(again) != 3 || again[2].ID != slow {
		t.Fatalf("a second open = %+v, want the same three ids", again)
	}
	want("nothing changed", read(slow), slow)

	fast := slow
	for _, list := range []string{"tasks", "notifications", "tasks"} {
		version[list]++
		got := read(fast)
		want("fast after "+list, got, fast, list)
		fast = got[0].ID
	}
	want("slow", read(slow), slow, "notifications", "tasks")
}
