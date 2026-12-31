package nits

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// Reject clipping or rewrapping a replacement line on its way to the nit
// attempt, dropping a finding that has no edit, or inventing one for it.
func TestNitBriefKeepsReplacementLinesAndEditlessFindings(t *testing.T) {
	tabbed := "\tLine 1"
	long := "Line 2 " + strings.Repeat("word ", 30) + "end"
	at := ledger.Location{Path: "a.go", Line: 1}
	edited := issue.Finding{
		Location:    at,
		Disposition: reviewpolicy.Nit,
		Edits:       []issue.TemplateLineEdit{{At: at, Replace: []string{tabbed, long}}},
	}
	editless := issue.Finding{
		Location:    ledger.Location{Path: "a.go", Line: 2},
		Disposition: reviewpolicy.Nit,
		Body:        "Capitalize the opening word.",
	}

	list := nitBrief("head", []string{"a.go"}, []issue.Finding{edited, editless})

	for _, want := range []string{jobstest.JSON(tabbed), jobstest.JSON(long), editless.Body, "a.go:2"} {
		if !strings.Contains(list, want) {
			t.Errorf("brief lacks %q: %s", want, list)
		}
	}
	if strings.Count(list, `"replace"`) != 1 {
		t.Errorf("want one edit, got %s", list)
	}
}
