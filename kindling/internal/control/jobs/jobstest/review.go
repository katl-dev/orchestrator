package jobstest

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// Deliberate duplication: templateReview, templateFinding and templateCheck in
// jobs/review/result.go read what these write. The roles' templates validate
// both. Join them if the job's answer is exported.

// ReviewResult is what a finder returns, in its template's shape.
type ReviewResult struct {
	Summary      string          `json:"summary"`
	Findings     []ReviewFinding `json:"findings"`
	OpenDecision *string         `json:"open_decision"`
}

type ReviewFinding struct {
	Question    reviewpolicy.Question    `json:"question"`
	At          ledger.Location          `json:"at"`
	Origin      reviewpolicy.Origin      `json:"origin"`
	Trigger     reviewpolicy.Trigger     `json:"trigger"`
	Consequence reviewpolicy.Consequence `json:"consequence"`
	Effect      string                   `json:"effect"`
	OnMain      string                   `json:"on_main"`
	Elsewhere   []ledger.Location        `json:"elsewhere"`
	Evidence    string                   `json:"evidence"`
	Edit        []issue.TemplateLineEdit `json:"edit"`
	Title       string                   `json:"title"`
	DoneWhen    string                   `json:"done_when"`
	Carries     *string                  `json:"carries"`
}

// ReviewCheck is a checker's verdict on one finding.
type ReviewCheck struct {
	Finding     string                   `json:"finding"`
	Holds       string                   `json:"holds"`
	Reason      string                   `json:"reason"`
	Origin      reviewpolicy.Origin      `json:"origin"`
	Trigger     reviewpolicy.Trigger     `json:"trigger"`
	Consequence reviewpolicy.Consequence `json:"consequence"`
	Confirmed   []ledger.Location        `json:"confirmed"`
	Duplicate   *string                  `json:"duplicate"`
	Group       *string                  `json:"group"`
}

// ReviewEvidence is the evidence of every finding ReviewResultJSON renders.
const ReviewEvidence = "The cited line shows the behaviour."

// JSON is v as an agent would return it. It panics if v does not marshal.
func JSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// ReviewResultJSON renders findings in the finder template's shape.
func ReviewResultJSON(verdict string, findings ...issue.Finding) string {
	entries := make([]ReviewFinding, 0, len(findings))
	for _, f := range findings {
		entry := ReviewFinding{
			At:          f.Location,
			Question:    reviewpolicy.Defect,
			Origin:      reviewpolicy.Change,
			Trigger:     reviewpolicy.Ordinary,
			Consequence: reviewpolicy.WrongResult,
			Effect:      f.Body,
			OnMain:      "The prior behaviour holds.",
			Elsewhere:   []ledger.Location{},
			Evidence:    ReviewEvidence,
			Title:       "Address the finding",
			DoneWhen:    "The cited case works.",
		}
		switch {
		case f.Severity == issue.SeverityFollowUp:
			entry.Trigger = reviewpolicy.Coinciding
			entry.Title = f.Draft.Title
		case f.Severity == issue.SeverityNit:
			entry.Consequence = reviewpolicy.Cosmetic
			line := fmt.Sprintf("line %d", f.Line)
			entry.Edit = []issue.TemplateLineEdit{{At: f.Location, Text: &line, Replace: []string{fmt.Sprintf("Line %d", f.Line)}}}
		case f.Ground == issue.GroundDoneWhen:
			entry.Question = reviewpolicy.DoneWhen
		case f.Ground == issue.GroundRule:
			entry.Question = reviewpolicy.Rule
		}
		if f.Carries != 0 {
			carries := strconv.Itoa(f.Carries)
			entry.Carries = &carries
		}
		entries = append(entries, entry)
	}
	var openDecision *string
	if verdict == ledger.OutcomeDesign {
		decision := "Choose which behaviour the design requires."
		openDecision = &decision
	}
	return JSON(ReviewResult{Summary: "s", Findings: entries, OpenDecision: openDecision})
}

// CheckResultJSON is a checker's result.
func CheckResultJSON(checks ...ReviewCheck) string {
	return JSON(map[string][]ReviewCheck{"checks": checks})
}

// ConfirmReview gives each finding of a finder's result a check that confirms
// its reported facts.
func ConfirmReview(raw string) string { return CheckResultJSON(ReviewChecks(raw)...) }

// ReviewChecks is the checks ConfirmReview returns.
func ReviewChecks(raw string) []ReviewCheck {
	var review ReviewResult
	if err := json.Unmarshal([]byte(raw), &review); err != nil {
		panic(err)
	}
	checks := make([]ReviewCheck, 0, len(review.Findings))
	for i, f := range review.Findings {
		checks = append(checks, ReviewCheck{
			Finding:     strconv.Itoa(i + 1),
			Holds:       "yes",
			Reason:      "The code shows the behaviour.",
			Origin:      f.Origin,
			Trigger:     f.Trigger,
			Consequence: f.Consequence,
			Confirmed:   f.Elsewhere,
		})
	}
	return checks
}

// TrialReviewFinding is a finding that becomes a follow-up, and the check that
// confirms it.
func TrialReviewFinding() (ReviewFinding, ReviewCheck) {
	f := ReviewFinding{
		At:          ledger.Location{Path: "lease.go", Line: 7},
		Title:       "Refresh the expired runner lease",
		Effect:      "The runner stops polling after expiry.",
		Evidence:    "The expired branch exits the poll loop.",
		DoneWhen:    "The runner polls again after an expired lease.",
		OnMain:      "The prior behaviour holds.",
		Question:    reviewpolicy.Defect,
		Origin:      reviewpolicy.Change,
		Trigger:     reviewpolicy.Coinciding,
		Consequence: reviewpolicy.WrongResult,
		Elsewhere:   []ledger.Location{},
	}
	c := ReviewCheck{
		Finding:     "1",
		Holds:       "yes",
		Reason:      "The code shows the behaviour.",
		Origin:      reviewpolicy.Change,
		Trigger:     reviewpolicy.Coinciding,
		Consequence: reviewpolicy.WrongResult,
		Confirmed:   []ledger.Location{},
	}
	return f, c
}

// BlockingAt is a blocking finding of a review.
func BlockingAt(path string, line int, ground string, carries int) issue.Finding {
	return issue.Finding{Location: ledger.Location{Path: path, Line: line}, Severity: issue.SeverityBlocking, Ground: ground, Carries: carries, Body: fmt.Sprintf("defect at %s:%d", path, line)}
}

// FollowUpAt is a follow-up finding that files the draft.
func FollowUpAt(path string, line int, d issue.Draft) issue.Finding {
	return issue.Finding{Location: ledger.Location{Path: path, Line: line}, Severity: issue.SeverityFollowUp, Ground: "none", Body: "worth doing: " + d.Title, Draft: &d}
}

// NitAt is a nit of a review.
func NitAt(path string, line int) issue.Finding {
	return issue.Finding{Location: ledger.Location{Path: path, Line: line}, Severity: issue.SeverityNit, Body: "nit"}
}
