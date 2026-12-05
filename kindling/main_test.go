package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control"
)

func TestPrintStalls(t *testing.T) {
	var out bytes.Buffer
	printStalls(&out, control.Status{})
	if out.Len() != 0 {
		t.Errorf("with nothing stalled: %q", &out)
	}
	printStalls(&out, control.Status{
		Stalled:  true,
		DeadEnds: []control.DeadEndState{{Number: 13, Title: "Later", Reason: "is skipped", Action: "unskip it", Holds: []int{25, 30}, Raise: 25}},
		Cycles:   []control.CycleState{{Text: "#3 is blocked by #5; #5 is blocked by #3"}},
	})
	for _, want := range []string{
		"Stalled: no selected issue is ready and nothing is in flight.",
		"Dead ends:\n#13 Later: is skipped. Holds up #25, #30. To clear it: unskip it. Raised on #25.\n",
		"Cycles:\n#3 is blocked by #5; #5 is blocked by #3\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, &out)
		}
	}
}
