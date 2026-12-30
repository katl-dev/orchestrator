package issue

import "testing"

func TestDoneWhenRendering(t *testing.T) {
	if got := DoneWhen("A\n\n**Done when:** x\n**Design:** y"); got != "**Done when:** x" {
		t.Fatalf("doneWhen = %q, want %q", got, "**Done when:** x")
	}
}
