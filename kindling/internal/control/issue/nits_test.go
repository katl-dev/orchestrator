package issue

import (
	"fmt"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

func TestRenderReviewWithAllNitsMade(t *testing.T) {
	finding := nitAt("a.go", 1)
	finding.Disposition = reviewpolicy.Nit
	r := Review{
		Verdict:  ledger.OutcomeApprove,
		Findings: []Finding{finding},
		Nits:     ReviewNits{Status: NitMade},
		Carried:  &CarriedReview{},
	}
	if body := RenderReview(r); strings.Contains(body, "### Dropped nits") {
		t.Fatalf("all nits were made, got %q", body)
	}
}

// Reject leaving a cut fence open, appending a closer beyond the nit's share,
// or changing a short body whose fence is already balanced.
func TestRenderReviewClosesFenceInCutNit(t *testing.T) {
	r := Review{
		Verdict: ledger.OutcomeApprove,
		Nits:    ReviewNits{Status: NitDropped},
		Carried: &CarriedReview{},
	}
	code := strings.Repeat("example()\n", 500)
	addNit := func(path, body string) string {
		nit := nitAt(path, len(r.Findings)+1)
		nit.Body = body
		nit.Disposition = reviewpolicy.Nit
		r.Findings = append(r.Findings, nit)
		return fmt.Sprintf("\n- `%s:%d`\n", nit.Path, nit.Line)
	}
	for range 30 {
		addNit("example.go", "Simplify this example.\n```go\n"+code+"```")
	}
	const closed = "Keep this example.\n```go\nexample()\n```"
	closedLocation := addNit("closed.go", closed)
	const short = "Simplify this short example.\n```go\nexample()"
	shortLocation := addNit("short.go", short)
	const longPrefix = "Simplify this long example.\n"
	longFence := strings.Repeat("`", 300)
	longLocation := addNit("long.go", longPrefix+longFence+"go\n"+code+longFence)
	addNit("last.go", "Simplify the final example.\n```go\n"+code+"```")

	rendered := RenderReview(r)
	for _, nit := range r.Findings {
		location := fmt.Sprintf("\n- `%s:%d`\n", nit.Path, nit.Line)
		before, _, found := strings.Cut(rendered, location)
		if !found {
			t.Errorf("missing dropped-nit location %q", location)
			continue
		}
		if _, _, open := field.OpenFence(before); open {
			t.Errorf("dropped-nit location %q is inside a fence", location)
		}
	}
	if _, _, open := field.OpenFence(rendered); open {
		t.Error("rendered review ends inside a fence")
	}
	if len(rendered) > MaxCommentBody {
		t.Errorf("rendered review is %d bytes, limit is %d", len(rendered), MaxCommentBody)
	}
	if !strings.Contains(rendered, closedLocation+"\n"+closed+"\n"+shortLocation) {
		t.Error("short balanced nit body changed")
	}
	if !strings.Contains(rendered, shortLocation+"\n"+short+"\n```\n"+longLocation) {
		t.Error("short open nit body is missing its closing fence")
	}
	if !strings.Contains(rendered, longLocation+"\n"+longPrefix+"…\n") {
		t.Error("long open fence was retained beyond the nit's share")
	}
}

func nitAt(path string, line int) Finding {
	return Finding{Location: ledger.Location{Path: path, Line: line}, Severity: SeverityNit, Body: "nit"}
}
