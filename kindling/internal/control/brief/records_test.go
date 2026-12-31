package brief_test

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/review/ownership"
	"github.com/katl-dev/orchestrator/roles"
)

// Reject forwarding nit handovers, losing ordinary handovers before a nit,
// and writing a heading when every handover is excluded.
func TestHandoversSkipsNits(t *testing.T) {
	delivery := ledger.Attempt{Role: config.RoleImplementer, Outcome: ledger.OutcomeDone}
	ordinary := ledger.Attempt{Role: config.RoleFixer, Outcome: ledger.OutcomeStopped, Need: &ledger.Need{Kind: ledger.NeedHandover, What: "ordinary handover"}}
	nit := ledger.Attempt{Role: config.RoleImplementer, Outcome: ledger.OutcomeStopped, Need: &ledger.Need{Kind: ledger.NeedHandover, What: "nit handover"}}
	nit.Nit = true

	t.Run("ordinary and nit", func(t *testing.T) {
		b := brief.New("")
		b.Handovers(ledger.Ledger{Attempts: []ledger.Attempt{delivery, ordinary, nit}}, config.RoleImplementer)
		if got, _ := b.Turn(); !strings.Contains(got, "ordinary handover") || strings.Contains(got, "nit handover") {
			t.Errorf("want only the ordinary handover, got %q", got)
		}
	})
	t.Run("nit only", func(t *testing.T) {
		b := brief.New("")
		b.Handovers(ledger.Ledger{Attempts: []ledger.Attempt{delivery, nit}}, config.RoleImplementer)
		if got, _ := b.Turn(); strings.Contains(got, "## Handovers") {
			t.Errorf("want no handovers heading, got %q", got)
		}
	})
}

// The implementer's brief carries the plan once it is posted. Rejects a brief
// that omits the plan or invents one when there is none.
func TestPlan(t *testing.T) {
	b := brief.New("")
	b.Plan(&issue.Plan{Text: "  Change package x.  "})
	if got, _ := b.Turn(); !strings.Contains(got, "## Plan\n\nChange package x.\n") {
		t.Errorf("brief lacks the plan: %q", got)
	}

	b = brief.New("")
	b.Plan(nil)
	if got, _ := b.Turn(); got != "# Task\n" {
		t.Errorf("brief without a plan holds %q", got)
	}
}

// Reject a repair heading that ends the optional section or reparses a
// later offer as part of an earlier one.
func TestInstanceRepairsKeepTheirSection(t *testing.T) {
	b := brief.New("")
	b.Section("Optional consolidations")
	b.Subsection("First offer")
	b.Instances([]ledger.Instance{{
		Added:  ledger.Location{Path: "first.go", Line: 10},
		Repair: &roles.OwnershipRepair{Definition: "func first("},
	}})
	b.Subsection("Second offer")
	b.Instances([]ledger.Instance{{
		Added:  ledger.Location{Path: "second.go", Line: 20},
		Repair: &roles.OwnershipRepair{Definition: "func second("},
	}})

	got, _ := b.Turn()
	var headings []string
	for line := range strings.SplitSeq(got, "\n") {
		if strings.HasPrefix(line, "##") {
			headings = append(headings, line)
		}
	}
	const want = "## Optional consolidations\n### First offer\n### Second offer"
	if strings.Join(headings, "\n") != want {
		t.Fatalf("headings = %q, want %q", headings, want)
	}
	first, second, _ := strings.Cut(got, "### Second offer")
	if !strings.Contains(first, `"definition": "func first("`) || !strings.Contains(second, `"definition": "func second("`) {
		t.Errorf("repair details are missing from their offers:\n%s", got)
	}
}

// Reject JSON that hides the exact source text the author and judges search.
func TestOwnershipBriefsPreserveCodeLiterals(t *testing.T) {
	const literal = "<-ctx.Done() && retry"
	account := &ledger.OwnershipAccount{Repairs: []ledger.RepairEvidence{{
		OwnershipRepair: roles.OwnershipRepair{Retire: []roles.RepairRetirement{{Path: "retry.go", Literal: literal}}},
		Observed:        ownership.RepairVerification{Matches: map[string]ownership.LiteralMatches{literal: {Count: 1}}},
	}}}
	author, judge := brief.New(""), brief.New("")
	author.Ownership(account)
	judge.ReviewOwnership(account)

	authored, _ := author.Turn()
	judged, _ := judge.Turn()
	want := `"literal": "` + literal + `"`
	if !strings.Contains(authored, want) || !strings.Contains(judged, want) || !strings.Contains(judged, `"`+literal+`": {`) {
		t.Errorf("briefs must show the source literal verbatim:\nauthor:\n%s\njudge:\n%s", authored, judged)
	}
}
