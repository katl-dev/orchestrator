package issue

import (
	"math"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

type Document struct {
	ReplacementBatch     *ReplacementBatch                 `json:"replacement_batch,omitempty"`
	EpicSplit            *EpicSplit                        `json:"epic_split,omitempty"`
	CompletedEpicSplits  []EpicSplit                       `json:"completed_epic_splits,omitempty"`
	Ingest               *Ingestion                        `json:"ingest,omitempty"`
	Push                 *PendingPush                      `json:"push,omitempty"`
	Running              []ledger.Attempt                  `json:"running,omitempty"`
	Suspended            *SuspendedJob                     `json:"suspended,omitempty"`
	Ledger               ledger.Ledger                     `json:"ledger"`
	LedgerDisplay        *Display                          `json:"ledger_display,omitempty"`
	Plans                []DisplayRecord[Plan]             `json:"plans,omitempty"`
	Drafts               []DisplayRecord[AttemptDrafts]    `json:"drafts,omitempty"`
	Requirements         []DisplayRecord[time.Time]        `json:"requirements,omitempty"`
	Statements           []DisplayRecord[ledger.Statement] `json:"statements,omitempty"`
	PullRequests         map[int]PullRequestRecords        `json:"pull_requests,omitempty"`
	Blocked              *Display                          `json:"blocked,omitempty"`
	Closing              *Display                          `json:"closing,omitempty"`
	Completing           *PendingCompletion                `json:"completing,omitempty"`
	MovedRequirements    *Closing                          `json:"moved_requirements,omitempty"`
	ClosureAssessments   []DisplayRecord[ClosureResult]    `json:"closure_assessments,omitempty"`
	Duplicates           []Display                         `json:"duplicates,omitempty"`
	Filed                map[int]map[string]int            `json:"filed,omitempty"`
	ReviewFilings        map[int]map[string]ReviewFiling   `json:"review_filings,omitempty"`
	FiledReviewFollowUps []FiledReviewFollowUp             `json:"filed_review_follow_ups,omitempty"`
	// SpreadPaths records the original cohort of surviving candidates for
	// each spread correction, indexed by the same source and key as Filed.
	SpreadPaths  map[int]map[string][]string `json:"spread_paths,omitempty"`
	SpreadMerges map[int]SpreadMerge         `json:"spread_merges,omitempty"`
}

type PendingCompletion struct {
	ledger.Completion
	Reopened int `json:"reopened"`
}

// The ledger is append-only. The pending push owns this half-open span and
// identifies the row that carries the head sent to GitHub.
type PendingPush struct {
	Start    int         `json:"start"`
	End      int         `json:"end"`
	Attempt  int         `json:"attempt"`
	Outcome  string      `json:"outcome"`
	Expected string      `json:"expected,omitempty"`
	Error    string      `json:"error,omitempty"`
	Carry    *PushReview `json:"carry,omitempty"`
	// Open is the pull request's text, which settling a landed push moves to
	// the delivered row. Absent on pushes that open no pull request.
	Open *PullRequestText `json:"open,omitempty"`
}

type PullRequestText struct {
	Title   string `json:"title,omitempty"`
	Summary string `json:"summary,omitempty"`
}

type PushReview struct {
	PR     int    `json:"pr"`
	Source Review `json:"source"`
	Note   string `json:"note"`
}

type PullRequestRecords struct {
	Labels                []string                     `json:"labels,omitempty"` // copy intents, recorded before adding
	LegacyClosingRecorded bool                         `json:"legacy_closing_recorded,omitempty"`
	Scouts                []DisplayRecord[ScoutReport] `json:"scouts,omitempty"`
	Architectures         []DisplayRecord[time.Time]   `json:"architectures,omitempty"`
	Reviews               []DisplayRecord[Review]      `json:"reviews,omitempty"`
	MergeRequests         []DisplayRecord[Ready]       `json:"merge_requests,omitempty"`
	ReplanClosures        []DisplayRecord[time.Time]   `json:"replan_closures,omitempty"`
	RequirementLinks      []DisplayRecord[time.Time]   `json:"requirement_links,omitempty"`
	HoldPointers          []DisplayRecord[time.Time]   `json:"hold_pointers,omitempty"`
	Interruptions         []MergeInterruption          `json:"interruptions,omitempty"`
}

type MergeInterruption struct {
	Head  string    `json:"head"`
	Added time.Time `json:"added"`
	Group string    `json:"group"`
	Cause int       `json:"cause"`
}

func (r MergeInterruption) Matches(head string, added time.Time) bool {
	return r.Head == head && r.Added.Equal(added)
}

// LatestPlan finds the most recent plan, or the plan written by a particular
// attempt when a replacement or revision names one.
func (d Document) LatestPlan(identity ...time.Time) *Plan {
	for i := len(d.Plans) - 1; i >= 0; i-- {
		p := &d.Plans[i].Value
		if len(identity) == 0 || p.Started.Equal(identity[0]) {
			return p
		}
	}
	return nil
}

// DeliveryPlan selects the saved plan and the decision it applies, if any.
func (d Document) DeliveryPlan() (plan *Plan, decision *ledger.Attempt) {
	decision, planned := d.Ledger.Replan()
	switch {
	case decision == nil:
		plan = d.LatestPlan()
	case planned != nil:
		plan = d.LatestPlan(planned.Started)
	}
	if plan != nil && d.Ledger.SupersededPlan(plan.Started) {
		plan = nil
	}
	return plan, decision
}

// PendingHead returns the commit the pending push sent to the branch. The
// linked ledger row owns that head and can precede the last row of the push's
// span or the ledger.
func (d Document) PendingHead() (head string, pending bool) {
	if d.Push == nil {
		return "", false
	}
	return d.Ledger.Attempts[d.Push.Attempt].Head, true
}

func (p PullRequestRecords) LatestReview() *Review {
	if len(p.Reviews) == 0 {
		return nil
	}
	return &p.Reviews[len(p.Reviews)-1].Value
}

type DisplayRecord[T any] struct {
	Value   T       `json:"value"`
	Display Display `json:"display"`
}

type Display struct {
	Destination int       `json:"destination"`
	Marker      string    `json:"marker"`
	Body        string    `json:"body"`
	Pending     bool      `json:"pending,omitempty"`
	ID          int64     `json:"id,omitempty"`
	URL         string    `json:"url,omitempty"`
	CreatedAt   time.Time `json:"created_at,omitzero"`
}

func eachDisplay[T any](records []DisplayRecord[T], visit func(*Display)) {
	for i := range records {
		visit(&records[i].Display)
	}
}

func (d *Document) Displays(visit func(*Display)) {
	if d.Ingest != nil && d.Ingest.Asked != nil {
		visit(d.Ingest.Asked)
	}
	for _, single := range []*Display{d.LedgerDisplay, d.Blocked, d.Closing} {
		if single != nil {
			visit(single)
		}
	}
	eachDisplay(d.Plans, visit)
	eachDisplay(d.Drafts, visit)
	eachDisplay(d.Statements, visit)
	eachDisplay(d.Requirements, visit)
	eachDisplay(d.ClosureAssessments, visit)
	for _, pr := range d.PullRequests {
		eachDisplay(pr.Reviews, visit)
		eachDisplay(pr.Scouts, visit)
		eachDisplay(pr.Architectures, visit)
		eachDisplay(pr.MergeRequests, visit)
		eachDisplay(pr.ReplanClosures, visit)
		eachDisplay(pr.HoldPointers, visit)
		eachDisplay(pr.RequirementLinks, visit)
	}
	for i := range d.Duplicates {
		visit(&d.Duplicates[i])
	}
}

func (d *Document) RecordCompletion(c ledger.Completion) bool {
	if d.Ledger.HasCompletion(c) {
		return false
	}
	d.Ledger.Attempts = append(d.Ledger.Attempts, ledger.Attempt{
		Role:       ledger.RoleKindling,
		Outcome:    ledger.OutcomeCompleted,
		Completion: &c,
		Started:    time.Now(),
	})
	return true
}

func (d *Document) Checkpoint(a ledger.Attempt) {
	a.Outcome, a.Detail = "", ""
	i := slices.IndexFunc(d.Running, func(prior ledger.Attempt) bool { return prior.Started.Equal(a.Started) })
	if i < 0 {
		d.Running = append(d.Running, a)
	} else {
		d.Running[i] = a
	}
}

func (d *Document) CompleteAttempt(n int, a ledger.Attempt) bool {
	if slices.ContainsFunc(d.Ledger.Attempts, func(prior ledger.Attempt) bool {
		return !a.Started.IsZero() && prior.Started.Equal(a.Started) ||
			a.Replan != nil && prior.Replan != nil && prior.Replan.TriageStarted.Equal(a.Replan.TriageStarted)
	}) {
		return false
	}
	d.RemoveRunning(a.Started)
	d.Ledger.Attempts = append(d.Ledger.Attempts, a)
	if a.Outcome == ledger.OutcomeReleased {
		d.Ledger.Ceiling = nil
	}
	d.ShowLedger(n)
	return true
}

// HasRunning reports whether the attempt has a launch checkpoint in Running, excluding suspended attempts.
func (d Document) HasRunning(started time.Time) bool {
	return slices.ContainsFunc(d.Running, func(a ledger.Attempt) bool { return a.Started.Equal(started) })
}

func (d *Document) RemoveRunning(started time.Time) {
	d.Running = slices.DeleteFunc(d.Running, func(a ledger.Attempt) bool { return a.Started.Equal(started) })
}

func (d *Document) Settle(n int, owned []time.Time, outcome, detail string) bool {
	remaining := d.Running[:0]
	for _, a := range d.Running {
		if owned != nil && !slices.ContainsFunc(owned, a.Started.Equal) {
			remaining = append(remaining, a)
			continue
		}
		a.Outcome, a.Detail = outcome, detail
		if outcome == ledger.OutcomeAbandoned {
			a.CostIncomplete = true
			a.Session, a.SessionUsage = "", nil
		}
		d.Ledger.Attempts = append(d.Ledger.Attempts, a)
	}
	if len(remaining) == len(d.Running) {
		return false
	}
	d.Running = remaining
	d.ShowLedger(n)
	return true
}

type ReviewFollowUpOrigin struct {
	Head            string            `json:"head"`
	Round           int               `json:"round"`
	Finding         int               `json:"finding"`
	At              ledger.Location   `json:"at"`
	AdditionalSites int               `json:"additional_sites,omitempty"`
	CoveredSites    []ledger.Location `json:"covered_sites,omitempty"`
	Exclusion       string            `json:"exclusion,omitempty"`
}

func (o ReviewFollowUpOrigin) Equal(other ReviewFollowUpOrigin) bool {
	return o.Head == other.Head && o.Round == other.Round && o.Finding == other.Finding && o.At == other.At &&
		o.AdditionalSites == other.AdditionalSites && o.Exclusion == other.Exclusion && slices.Equal(o.CoveredSites, other.CoveredSites)
}

type FiledIssueRevision struct {
	Title string `json:"title"`
	Body  string `json:"body_revision"`
}

// ReviewFiling belongs to the home issue and is written while the filing
// registration holds. It pins either the text about to be sent to create, or
// the existing issue selected by intake matching while it stays open.
type ReviewFiling struct {
	Origin   ReviewFollowUpOrigin `json:"origin"`
	Revision FiledIssueRevision   `json:"revision,omitzero"`
	Matched  int                  `json:"matched,omitempty"`
}

// FiledReviewFollowUp belongs to the resulting issue. Multiple source drafts
// can match it, so an exclusion from one source cannot replace another's record.
type FiledReviewFollowUp struct {
	SourcePR  int                  `json:"source_pr"`
	Key       string               `json:"key"`
	Origin    ReviewFollowUpOrigin `json:"origin"`
	Revision  FiledIssueRevision   `json:"revision"`
	Exclusion string               `json:"exclusion,omitempty"`
}

// The document owns each identity in exactly one of these three locations.
// Moving a checkpoint between them does not change the spend.
func (d Document) chargedAttempts(yield func(ledger.Attempt) bool) {
	for _, a := range d.Ledger.SinceRelease() {
		if !yield(a) {
			return
		}
	}
	for _, a := range d.Running {
		if !yield(a) {
			return
		}
	}
	if d.Suspended != nil {
		for _, entry := range d.Suspended.Attempts {
			if !yield(entry.Attempt) {
				return
			}
		}
	}
}

// RecordedSpend sums the settled and in-flight charges since the last release.
func (d Document) RecordedSpend() float64 {
	var total float64
	for a := range d.chargedAttempts {
		total += a.Cost
	}
	return total
}

// ScopeCharges uses the same attributed charges as the ceiling. A partial
// bill can still reach the ceiling but cannot establish a review share.
func (d Document) ScopeCharges() (review, total *float64) {
	var paid, charged float64
	var incomplete, reviewIncomplete bool
	for a := range d.chargedAttempts {
		_, inexact := a.SpendCoverage()
		unknown := math.IsNaN(a.Cost) || math.IsInf(a.Cost, 0) || a.Cost < 0 ||
			inexact && a.Role != ledger.RoleKindling && !a.FailedPreparation()
		incomplete = incomplete || unknown
		charged += a.Cost
		if ledger.Reviews(a.Role) || slices.Contains([]string{config.RoleScout, config.RoleArchitecture, config.RoleChecker, config.RoleRechecker}, a.Role) {
			paid += a.Cost
			reviewIncomplete = reviewIncomplete || unknown
		}
	}
	if !reviewIncomplete && !math.IsInf(paid, 0) {
		review = &paid
	}
	if !incomplete && !math.IsInf(charged, 0) {
		total = &charged
	}
	return review, total
}

func (d Document) StatementRecord(raised time.Time) *DisplayRecord[ledger.Statement] {
	for i := range d.Statements {
		if d.Statements[i].Value.Raised.Equal(raised) {
			return &d.Statements[i]
		}
	}
	return nil
}

func (d Document) Statement(raised time.Time) *ledger.Statement {
	r := d.StatementRecord(raised)
	if r == nil {
		return nil
	}
	st := r.Value
	st.URL = r.Display.URL
	return &st
}
