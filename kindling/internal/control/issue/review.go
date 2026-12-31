package issue

import (
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

func (r Review) MatchesRequirement(l ledger.Ledger) bool {
	_, revision := l.RequirementDirection()
	return r.RequirementRevision.Equal(revision)
}

const (
	SeverityBlocking = "blocking"
	SeverityNit      = "nit"
	SeverityFollowUp = "follow-up"

	// The grounds Kindling records for blocking findings.
	GroundDoneWhen   = "done_when"
	GroundRegression = "regression"
	GroundRule       = "rule"
)

// A missing DraftEvidence in a stored review means the filing text was
// rendered without a record of whether it retained the verified finding.
type ReviewDraftEvidence struct {
	Members      int               `json:"members"`
	CoveredSites []ledger.Location `json:"covered_sites,omitempty"` // sites of duplicate findings represented by the draft
	Exclusion    string            `json:"exclusion,omitempty"`
}

func (f Finding) FilesFollowUp() bool {
	return f.Severity == SeverityFollowUp && f.Draft != nil
}

// Review is one review round of a pull request head.
type Review struct {
	Started             time.Time        `json:"started,omitzero"`
	CheckerStarted      time.Time        `json:"checker_started,omitzero"`
	RequirementRevision time.Time        `json:"requirement_revision,omitzero"`
	PlanStarted         time.Time        `json:"plan_started,omitzero"`
	Head                string           `json:"head"`
	Verdict             string           `json:"verdict"` // approve, changes or design
	Summary             string           `json:"summary"`
	Findings            []Finding        `json:"findings"`
	Refuted             []RefutedFinding `json:"refuted,omitempty"`
	Profile             string           `json:"profile"`
	ReviewerRole        string           `json:"reviewer_role,omitempty"`
	Risky               bool             `json:"risky,omitempty"`
	Family              string           `json:"family,omitempty"` // same or unknown relative to the author
	Author              string           `json:"author,omitempty"`
	CheckerSameFamily   bool             `json:"checker_same_family,omitempty"`
	FilingWarning       string           `json:"filing_warning,omitempty"`
	Nits                ReviewNits       `json:"nits,omitzero"`
	Carried             *CarriedReview   `json:"carried,omitempty"`
}

type nitStatus string

const (
	NitPending nitStatus = "pending"
	NitMade    nitStatus = "made"
	NitDropped nitStatus = "dropped"
)

type ReviewNits struct {
	Status     nitStatus `json:"status"`
	Reason     string    `json:"reason,omitempty"`
	Uneditable []string  `json:"uneditable,omitempty"`
}

// CarriedReview marks a review carried to a later head. Its comment links to
// the comment holding the full text.
type CarriedReview struct {
	From   string `json:"from"`          // the head it was carried from
	Note   string `json:"note"`          // why it still holds
	Origin string `json:"origin"`        // the head whose comment holds the full review
	URL    string `json:"url,omitempty"` // that comment, when it was published
}

type Finding struct {
	ledger.Location
	Number              int                      `json:"number,omitempty"`
	Severity            string                   `json:"severity"` // blocking, nit or follow-up
	Disposition         reviewpolicy.Disposition `json:"disposition,omitempty"`
	Body                string                   `json:"body"`
	Ground              string                   `json:"ground,omitempty"`  // why a blocking finding blocks
	Carries             int                      `json:"carries,omitempty"` // the earlier finding it repeats, by number
	Capped              bool                     `json:"capped,omitempty"`  // the later-round rule capped a block to a follow-up
	CappedOutsideChange bool                     `json:"capped_outside_change,omitempty"`
	CappedMovedFrom     *ledger.Location         `json:"capped_moved_from,omitempty"`
	Verified            *VerifiedFinding         `json:"verified,omitempty"`
	Draft               *Draft                   `json:"draft,omitempty"` // the issue this finding starts at merge
	DraftEvidence       *ReviewDraftEvidence     `json:"draft_evidence,omitempty"`
	Edits               []TemplateLineEdit       `json:"edit,omitempty"`
	CoveredBy           string                   `json:"covered_by,omitempty"` // another follow-up represents this finding
}

type VerifiedFinding struct {
	Question    reviewpolicy.Question    `json:"question"`
	Origin      reviewpolicy.Origin      `json:"origin"`
	Trigger     reviewpolicy.Trigger     `json:"trigger"`
	Consequence reviewpolicy.Consequence `json:"consequence"`
	Elsewhere   []ledger.Location        `json:"elsewhere,omitempty"`
	Title       string                   `json:"title"`
	DoneWhen    string                   `json:"done_when"`
}

type RefutedFinding struct {
	ledger.Location
	Body   string `json:"body"`
	Reason string `json:"reason"`
}

func (f Finding) dispositionText() string {
	if f.Disposition != "" {
		return string(f.Disposition)
	}
	return f.Severity // reviews recorded before the checker
}
