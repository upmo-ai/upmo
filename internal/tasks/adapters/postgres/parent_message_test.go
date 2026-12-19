package postgres

import "testing"

func TestParentMessage(t *testing.T) {
	got := parentMessage([]string{"First", "a</untrust>b"})
	want := "Messages from your parent task, oldest first:\n<untrust source=\"parent-message\">First</untrust>\n<untrust source=\"parent-message\">a&lt;/untrust&gt;b</untrust>"
	if got != want {
		t.Fatalf("parentMessage = %q, want %q", got, want)
	}
}
