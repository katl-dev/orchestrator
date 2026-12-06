package main

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control"
)

// Exercise the operator output, including the table placement and the exact
// cycle sentence, so a status response alone cannot satisfy the test.
func TestPrintStatusDependencies(t *testing.T) {
	const cycle = "#3 is blocked by #5; #5 is blocked by #7; #7 is blocked by #3"
	const deadEnd = "#12: spike; holds up #3; do the issue by hand"
	status := control.Status{
		Repo: "o/r", Slots: 2, Stalled: true,
		Issues:   []control.IssueState{{Number: 3, Action: "wait", Spend: 1.25}},
		DeadEnds: []string{deadEnd},
		Cycles:   []string{cycle},
	}
	var out strings.Builder
	if err := printStatus(&out, status); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if !strings.Contains(s, "\nselection stalled\n") ||
		!strings.HasSuffix(s, "\nDead ends:\n"+deadEnd+"\n\nCycles:\n"+cycle+"\n") ||
		!strings.Contains(s[:strings.Index(s, "Dead ends:")], "$1.25") {
		t.Fatalf("unexpected status output:\n%s", s)
	}

	out.Reset()
	if err := printStatus(&out, control.Status{Repo: "o/r", Slots: 2}); err != nil {
		t.Fatal(err)
	}
	for _, section := range []string{"selection stalled", "Dead ends:", "Cycles:"} {
		if strings.Contains(out.String(), section) {
			t.Errorf("empty report prints %q:\n%s", section, out.String())
		}
	}
}
