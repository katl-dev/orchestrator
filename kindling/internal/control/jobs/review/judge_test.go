package review

import (
	"fmt"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
)

func loadTemplate(t *testing.T, name string) *roles.Template {
	t.Helper()
	tmpl, err := roles.Load(name)
	if err != nil {
		t.Fatal(err)
	}
	return tmpl
}

// Deliberate duplication: jobstest.TrialReviewFinding builds
// the same finding in the templates' shape. Join them if these types are shared.
func trialFinding() (finderFinding, findingCheck) {
	f := finderFinding{
		templateFinding: templateFinding{
			At:       ledger.Location{Path: "lease.go", Line: 7},
			Title:    "Refresh the expired runner lease",
			Effect:   "The runner stops polling after expiry.",
			Evidence: "The expired branch exits the poll loop.",
			DoneWhen: "The runner polls again after an expired lease.",
		},
		Facts: reviewpolicy.Facts{Question: reviewpolicy.Defect},
	}
	c := findingCheck{
		Holds: true,
		Check: reviewpolicy.Check{Origin: reviewpolicy.Change, Trigger: reviewpolicy.Coinciding, Consequence: reviewpolicy.WrongResult},
	}
	return f, c
}

// Rejects storing a draft as intact when its text was cut or never given, which
// filing would then take for a complete one.
func TestJudgedDraftEvidenceNamesLostText(t *testing.T) {
	for name, tc := range map[string]struct {
		lose      func(*finderFinding)
		exclusion string
	}{
		"intact":             {func(*finderFinding) {}, ""},
		"truncated evidence": {func(f *finderFinding) { f.Evidence = strings.Repeat("e", issue.MaxDraftBody) }, "truncated-finding-text"},
		"missing effect":     {func(f *finderFinding) { f.Effect = " " }, "missing-finding-text"},
		"missing evidence":   {func(f *finderFinding) { f.Evidence = "" }, "missing-finding-text"},
		"missing criteria":   {func(f *finderFinding) { f.DoneWhen = "" }, "missing-finding-text"},
	} {
		t.Run(name, func(t *testing.T) {
			finding, check := trialFinding()
			tc.lose(&finding)
			r := judgeReview(reviewerResult{Findings: []finderFinding{finding}}, []findingCheck{check}, nil, nil, nil, true, nil)
			if got := r.Findings[0].DraftEvidence; got == nil || got.Members != 1 || got.Exclusion != tc.exclusion {
				t.Errorf("evidence = %+v, want exclusion %q", got, tc.exclusion)
			}
		})
	}
}

// Oversized evidence must leave space for all group members' criteria and
// sites. Filing copies only the Done-when to an issue that already stands for
// the draft, so the sites belong there.
func TestGroupedDraftKeepsEverySiteInItsCriteria(t *testing.T) {
	var members []draftFinding
	for i := 1; i <= 9; i++ {
		members = append(members, draftFinding{
			number: i,
			finding: templateFinding{
				At:       ledger.Location{Path: "primary.go", Line: i},
				Title:    "Repair lease failure",
				DoneWhen: fmt.Sprintf("Lease case %d succeeds.", i),
				Effect:   strings.Repeat("e", 4000),
				Evidence: strings.Repeat("v", 4000),
			},
			elsewhere: []ledger.Location{{Path: "confirmed.go", Line: i}},
		})
	}

	d, evidence := findingDraft(members...)

	_, criteria, ok := strings.Cut(d.Body, issue.DoneWhenHeading)
	if !ok || len(d.Body) > issue.MaxDraftBody || evidence.Members != 9 {
		t.Fatalf("body size=%d, criteria found=%t, evidence %+v", len(d.Body), ok, evidence)
	}
	var missing []string
	for i := 1; i <= 9; i++ {
		for _, want := range []string{fmt.Sprintf("primary.go:%d", i), fmt.Sprintf("confirmed.go:%d", i), fmt.Sprintf("Lease case %d succeeds.", i)} {
			if !strings.Contains(criteria, want) {
				missing = append(missing, want)
			}
		}
	}
	if len(missing) > 0 {
		t.Errorf("criteria dropped %q", missing)
	}
}
