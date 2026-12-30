package filing_test

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/review/reviewtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Oversized evidence must leave space for all group members' criteria and
// sites. An existing issue standing for the draft must also get those sites.
func TestGroupedReviewDraftFitsFilingAndNamesSitesOnMatches(t *testing.T) {
	findings, checks := []jobstest.ReviewFinding{}, []jobstest.ReviewCheck{}
	group := "lease failure"
	for i := 1; i <= 9; i++ {
		finding, check := jobstest.TrialReviewFinding()
		finding.At = ledger.Location{Path: "primary.go", Line: i}
		finding.Title = "Repair lease failure"
		finding.DoneWhen = fmt.Sprintf("Lease case %d succeeds.", i)
		finding.Effect, finding.Evidence = strings.Repeat("e", 4000), strings.Repeat("v", 4000)
		finding.Elsewhere = []ledger.Location{{Path: "confirmed.go", Line: i}}
		check.Finding, check.Group, check.Confirmed = strconv.Itoa(i), &group, finding.Elsewhere
		findings, checks = append(findings, finding), append(checks, check)
	}
	d := *reviewtest.Stored(t, findings, checks, nil).Findings[0].Draft
	for _, match := range []bool{false, true} {
		t.Run(fmt.Sprintf("match=%t", match), func(t *testing.T) {
			f := newFiling(t)
			if match {
				f.add(github.Issue{Number: 50, Title: d.Title, User: github.User{Login: "me"}, Body: strings.ReplaceAll(d.Body, ", confirmed.go:", ", existing.go:")})
			}
			stood := f.mustFile(d)[0]
			body := stood.Issue.Body
			if match {
				comments := controltest.Load(t, f.store, 7).Duplicates
				if len(comments) != 1 || comments[0].Destination != 50 {
					t.Fatalf("want one match comment, got %d", len(comments))
				}
				body = comments[0].Body
			}
			if stood.Matched != match || len(body) > issue.MaxCommentBody || strings.Count(body, issue.DoneWhenHeading) != 1 {
				t.Fatalf("match=%t, body size=%d, Done-when headings=%d", stood.Matched, len(body), strings.Count(body, issue.DoneWhenHeading))
			}
			for i := 1; i <= 9; i++ {
				for _, want := range []string{fmt.Sprintf("primary.go:%d", i), fmt.Sprintf("confirmed.go:%d", i), fmt.Sprintf("Lease case %d succeeds.", i)} {
					if !strings.Contains(body, want) {
						t.Errorf("filing dropped %q", want)
					}
				}
			}
		})
	}
}
