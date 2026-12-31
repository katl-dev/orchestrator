package issue_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/review/reviewtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// mergedFollowUps is what merging the reviewed head files from its review.
func mergedFollowUps(r issue.Review) []issue.Draft {
	pr := &github.PR{Number: 70, State: "closed", Merged: true}
	pr.Head.SHA = r.Head
	return issue.Snapshot{PR: pr, Reviews: []issue.Review{r}}.ReviewFollowUps()
}

// Drafting every verified finding as a task is insufficient evidence that it
// was an ordinary, single-site follow-up with all the finding text intact.
func TestReviewFollowUpProvenance(t *testing.T) {
	site := ledger.Location{Path: "lease_test.go", Line: 3}
	for _, tc := range []struct {
		name, exclusion string
		additionalSites int
	}{
		{name: "intact"},
		{name: "grouped", exclusion: "grouped-findings"},
		{name: "architectural with an additional site", exclusion: "architectural-finding", additionalSites: 1},
		{name: "capped blocker", exclusion: "capped-blocker"},
		{name: "risky review", exclusion: "risky-review"},
		{name: "non-ordinary source review", exclusion: "non-ordinary-review"},
		{name: "truncated evidence", exclusion: "truncated-finding-text"},
		{name: "missing effect", exclusion: "missing-finding-text"},
		{name: "legacy review", exclusion: "missing-review-provenance"},
		{name: "legacy draft", exclusion: "missing-review-provenance"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			finding, check := jobstest.TrialReviewFinding()
			var earlier *issue.Review
			switch tc.name {
			case "architectural with an additional site":
				finding.Elsewhere, check.Confirmed = []ledger.Location{site}, []ledger.Location{site}
			case "capped blocker":
				check.Trigger = reviewpolicy.Ordinary
				earlier = &issue.Review{}
			}
			findings, checks := []jobstest.ReviewFinding{finding}, []jobstest.ReviewCheck{check}
			if tc.name == "grouped" {
				finding.At.Line++
				group := "lease expiry"
				checks[0].Group, check.Group, check.Finding = &group, &group, "2"
				findings, checks = append(findings, finding), append(checks, check)
			}
			r := reviewtest.Stored(t, findings, checks, earlier)
			r.Head, r.ReviewerRole = "merged-head", config.RoleReviewer
			switch tc.name {
			case "risky review":
				r.ReviewerRole, r.Risky = config.RoleRiskyReviewer, true
			case "non-ordinary source review":
				r.ReviewerRole = config.RoleDesignReviewer
			case "legacy review":
				r.ReviewerRole = ""
			case "legacy draft":
				r.Findings[0].DraftEvidence = nil
			// jobs/review marks these as it judges. What is tested here is
			// that filing keeps the mark.
			case "truncated evidence", "missing effect":
				r.Findings[0].DraftEvidence.Exclusion = tc.exclusion
			}

			drafts := mergedFollowUps(r)

			if len(drafts) != 1 || drafts[0].NoPlan {
				t.Fatalf("drafts = %+v, want one to be planned", drafts)
			}
			got := drafts[0].ReviewOrigin
			if got.Head != r.Head || got.Round != 1 || got.Finding != 1 || got.At != findings[0].At ||
				got.AdditionalSites != tc.additionalSites || got.Exclusion != tc.exclusion {
				t.Fatalf("provenance = %+v, want exclusion %q and %d additional sites", got, tc.exclusion, tc.additionalSites)
			}
			if tc.exclusion == "" {
				for _, want := range []string{finding.Effect, finding.Evidence, finding.DoneWhen} {
					if !strings.Contains(drafts[0].Body, want) {
						t.Errorf("eligible draft lost %q", want)
					}
				}
			}
		})
	}
}

// A representative draft can have one rendered finding and still cover other
// verified findings. Counting only the rendered findings admits that draft.
func TestCoveredReviewFindingsExcludeTheFollowUp(t *testing.T) {
	confirmed := ledger.Location{Path: "lease_test.go", Line: 3}
	for _, mode := range []string{"architectural", "same site"} {
		t.Run(mode, func(t *testing.T) {
			finding, check := jobstest.TrialReviewFinding()
			duplicate, duplicateCheck := finding, check
			if mode != "same site" {
				duplicate.At.Line++
			}
			first := "1"
			duplicateCheck.Finding, duplicateCheck.Duplicate = "2", &first
			wantSites := []ledger.Location{duplicate.At}
			if mode == "architectural" {
				duplicate.Elsewhere, duplicateCheck.Confirmed = []ledger.Location{confirmed}, []ledger.Location{confirmed}
				wantSites = append(wantSites, confirmed)
			}
			r := reviewtest.Stored(t, []jobstest.ReviewFinding{finding, duplicate}, []jobstest.ReviewCheck{check, duplicateCheck}, nil)
			r.Head, r.ReviewerRole = "merged-head", config.RoleReviewer

			drafts := mergedFollowUps(r)

			if len(drafts) != 1 || r.Verdict != ledger.OutcomeApprove {
				t.Fatalf("drafts = %d, verdict %s, want one draft and approval", len(drafts), r.Verdict)
			}
			wantAdditional := len(wantSites)
			if mode == "same site" {
				wantAdditional = 0
			}
			got := drafts[0].ReviewOrigin
			if got.Exclusion != "covered-findings" || got.At != finding.At || got.AdditionalSites != wantAdditional ||
				!slices.Equal(got.CoveredSites, wantSites) {
				t.Fatalf("provenance = %+v, want covered-findings with sites %v and %d additional sites", got, wantSites, wantAdditional)
			}
		})
	}
}

// Each row keeps the rate and charge it was recorded with. Rejects repricing
// earlier rows at the latest rate when the ledger is shown again.
func TestLedgerKeepsHistoricalSpend(t *testing.T) {
	body := issue.RenderLedger(ledger.Ledger{Attempts: []ledger.Attempt{
		{Role: config.RoleReviewer, Cost: 3, Usage: []ledger.ModelUsage{{}}},
		{Role: config.RoleReviewer, Cost: 6, Usage: []ledger.ModelUsage{{}}},
	}})

	for _, want := range []string{"$3.00 |", "$6.00 |", "Total recorded spend: $9.00"} {
		if !strings.Contains(body, want) {
			t.Errorf("ledger lacks %q:\n%s", want, body)
		}
	}
}

func nitReview() issue.Review {
	at := func(path string) ledger.Location { return ledger.Location{Path: path, Line: 1} }
	return issue.Review{
		Head:    "approved",
		Verdict: ledger.OutcomeApprove,
		Findings: []issue.Finding{
			{Location: at("a.go"), Disposition: reviewpolicy.Nit, Severity: issue.SeverityNit, Body: "Capitalize the opening word."},
			{Location: at("b.go"), Disposition: reviewpolicy.Nit, Severity: issue.SeverityNit, Body: "Reword the first line."},
		},
		Nits: issue.ReviewNits{Status: issue.NitPending},
	}
}

func nitDelivery(source issue.Review) (issue.Document, issue.Delivery) {
	var doc issue.Document
	doc.EditPR(70, func(p *issue.PullRequestRecords) {
		issue.AddRecord(&p.Reviews, source, 70, "approval", "approval")
	})
	made := source
	made.Nits = issue.ReviewNits{Status: issue.NitMade, Uneditable: []string{"b.go"}, Reason: "These nits are outside the approved change."}
	return doc, issue.Delivery{
		Batch:    []ledger.Attempt{{Role: config.RoleImplementer, Nit: true, From: source.Head, Head: "edited", Outcome: ledger.OutcomeDone}},
		Expected: source.Head,
		Carry:    &issue.PushReview{PR: 70, Source: made, Note: "The implementer made the nits."},
	}
}

// The carried approval lists only the nits the edit could not make. A push that
// never reaches the branch drops them on the approved head instead.
func TestNitDeliveryPushSettles(t *testing.T) {
	for _, landed := range []bool{true, false} {
		doc, delivery := nitDelivery(nitReview())
		if err := delivery.Apply(7, &doc); err != nil {
			t.Fatal(err)
		}

		doc.SettlePush(7, landed)

		reviews := doc.PullRequests[70].Reviews
		if !landed {
			got := reviews[0].Value.Nits
			if len(reviews) != 1 || got.Status != issue.NitDropped || !strings.Contains(got.Reason, "did not land") {
				t.Errorf("missed push: reviews = %d, nits %+v, want them dropped on the approved head", len(reviews), got)
			}
			continue
		}
		if len(reviews) != 2 || reviews[1].Value.Head != "edited" || reviews[1].Value.Nits.Status != issue.NitMade {
			t.Fatalf("landed push: reviews = %+v, want the approval carried", reviews)
		}
		_, dropped, found := strings.Cut(issue.RenderReview(reviews[1].Value), "### Dropped nits")
		if !found || !strings.Contains(dropped, "`b.go:1`") || !strings.Contains(dropped, "Reword the first line.") || strings.Contains(dropped, "`a.go:1`") {
			t.Errorf("dropped nits = %q, want only the uneditable one", dropped)
		}
	}
}

// The head is on the branch before anything after the push is recorded, so its
// writer must be known from the staged delivery alone.
func TestStagedDeliveryNamesTheWriter(t *testing.T) {
	var doc issue.Document
	err := issue.Delivery{Batch: []ledger.Attempt{{Role: config.RoleImplementer, Profile: "two/c/low", Head: "pushed", Outcome: ledger.OutcomeDone}}}.Apply(7, &doc)
	if err != nil {
		t.Fatal(err)
	}

	if got := doc.Ledger.Writer("pushed"); got == nil || *got != "two/c/low" {
		t.Errorf("writer at push = %v, want two/c/low", got)
	}
	if got := doc.Ledger.Writer("pushed by the maintainer"); got != nil {
		t.Errorf("writer of an unrecorded head = %q", *got)
	}
}

// The author's fix round reads the review as rendered. Rejects losing the nit
// without an edit, or the quoted and replacement lines of one with an edit.
func TestRenderedReviewCarriesNitsToAFixRound(t *testing.T) {
	at := ledger.Location{Path: "a.go", Line: 2}
	text := "line 2"
	r := nitReview()
	r.Verdict = ledger.OutcomeChanges
	r.Findings[1] = issue.Finding{
		Location:    at,
		Disposition: reviewpolicy.Nit,
		Severity:    issue.SeverityNit,
		Body:        "nit",
		Edits:       []issue.TemplateLineEdit{{At: at, Text: &text, Replace: []string{"Line 2"}}},
	}

	var b strings.Builder
	issue.WriteReview(&b, &r)
	got := b.String()

	for _, want := range []string{"Capitalize the opening word.", "a.go:1", `"text":"line 2"`, `"replace":["Line 2"]`} {
		if !strings.Contains(got, want) {
			t.Errorf("review lacks %q:\n%s", want, got)
		}
	}
}
