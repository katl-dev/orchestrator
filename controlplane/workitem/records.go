package workitem

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/logread"
	"github.com/katl-dev/orchestrator/queue"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

type Plan struct {
	Generation       int64                   `json:"generation"`
	Attempt          string                  `json:"attempt,omitempty"`
	Head             string                  `json:"head"`
	Text             string                  `json:"text"`
	Risk             []PlanRisk              `json:"risk"`
	Journey          *roles.JourneySpec      `json:"journey,omitempty"`
	Post             github.KeyedCreate      `json:"post"`
	WorkflowRevision string                  `json:"workflow_revision,omitempty"`
	WorkflowBase     string                  `json:"workflow_base,omitempty"`
	Workflow         *roles.OperatorWorkflow `json:"-"`
}

type PlanRisk struct {
	Category string `json:"category"`
	Reason   string `json:"reason"`
}

type Review struct {
	Generation   int64                `json:"generation"`
	PR           int                  `json:"pr,omitempty"`
	Head         string               `json:"head"`
	Reviewer     string               `json:"reviewer,omitempty"`
	Checker      string               `json:"checker,omitempty"`
	Verdict      review.Verdict       `json:"verdict"`
	Risky        bool                 `json:"risky"`
	Spike        bool                 `json:"spike,omitempty"`
	Dispositions []review.Disposition `json:"dispositions,omitempty"`
	Capped       []int                `json:"capped,omitempty"`
	Post         github.ReviewRecord  `json:"post"`
	Concluded    bool                 `json:"concluded,omitempty"`
	CarriedFrom  int64                `json:"carried_from,omitempty"` // Generation of the direct review.

	// OpenIssuesAtFiling freezes cited issue openness before the batch starts.
	// Nil means it has not been observed. A non-nil empty list means none are open.
	OpenIssuesAtFiling []int `json:"open_issues_at_filing,omitzero"`

	// Findings are in the reviewer's order, so entry i is finding i+1.
	// An empty non-nil slice means the review had no findings. Nil means the
	// record has no entries, as in an older review or a carried approval.
	Findings []recordedFinding `json:"findings,omitzero"`
}

type recordedFinding struct {
	Reported            reportedFindingFacts `json:"reported"`
	ReportedDisposition review.Disposition   `json:"reported_disposition"`
	Holds               bool                 `json:"holds"`
	Checked             *checkedFindingFacts `json:"checked,omitempty"`
	CheckedDisposition  review.Disposition   `json:"checked_disposition,omitempty"`
}

type reportedFindingFacts struct {
	Question    review.Question    `json:"question"`
	Origin      review.Origin      `json:"origin"`
	Trigger     review.Trigger     `json:"trigger"`
	Consequence review.Consequence `json:"consequence"`
	HasEdit     bool               `json:"has_edit"`
	Elsewhere   []resultSite       `json:"elsewhere"`
}

type checkedFindingFacts struct {
	Origin      review.Origin      `json:"origin"`
	Trigger     review.Trigger     `json:"trigger"`
	Consequence review.Consequence `json:"consequence"`
	Confirmed   []resultSite       `json:"confirmed"`
}

type triageDecision struct {
	Generation               int64                     `json:"generation"`
	Result                   json.RawMessage           `json:"result"`
	SplitParts               []checkedTriagePart       `json:"split_parts,omitempty"`
	Replacement              string                    `json:"replacement,omitempty"`
	Input                    *controlplane.TriageInput `json:"input,omitempty"`
	PR                       int                       `json:"pr,omitempty"`
	Head                     string                    `json:"head,omitempty"`
	Progress                 triageProgress            `json:"progress,omitzero"`
	JourneyRequestGeneration int64                     `json:"journey_request_generation,omitempty"`
}

type triageProgress struct {
	Disposal   *triageDisposal     `json:"disposal,omitempty"`
	Releases   []triageRelease     `json:"releases,omitempty"`
	Transfers  []triageTransfer    `json:"transfers,omitempty"`
	Parts      []checkedTriagePart `json:"parts,omitempty"`
	Refusal    string              `json:"refusal,omitempty"`
	HoldRound  int                 `json:"hold_round,omitempty"`
	Completed  bool                `json:"completed,omitempty"`
	Superseded bool                `json:"superseded,omitempty"`
}

type itemRecord struct {
	admission.IssueRewriteHistory
	Groom           *groomRecord                 `json:"groom,omitempty"`
	Issue           int                          `json:"issue"`
	Plans           []Plan                       `json:"plans,omitempty"`
	ResetPosts      map[int64]github.KeyedCreate `json:"reset_posts,omitempty"`
	TriageDecisions []triageDecision             `json:"triage_decisions,omitempty"`
	NextRole        string                       `json:"next_role,omitempty"`
	HeadRisk        *headRisk                    `json:"head_risk,omitempty"`
	ClosedObserved  bool                         `json:"closed_observed,omitempty"`
	// ClosedMergedPR is the merged PR observed at issue closure, or zero
	// when none was observed. Nil means the observation has not been recorded.
	ClosedMergedPR   *int                          `json:"closed_merged_pr,omitempty"`
	ClosedMergedHead string                        `json:"closed_merged_head,omitempty"`
	PublishedText    *queue.Text                   `json:"published_text,omitempty"`
	Checks           *headChecks                   `json:"checks,omitempty"`
	Opens            map[string]github.KeyedCreate `json:"opens,omitempty"`
	TextEdit         *textEdit                     `json:"text_edit,omitempty"`
	// PreviousEvidence holds publication state by PR/head key, excluding Checks' current key.
	// Entries keep the rendered body while publication or stray retirement is outstanding.
	PreviousEvidence map[string]previousEvidence `json:"previous_evidence,omitempty"`
	OpenLabelled     map[string]bool             `json:"open_labelled,omitempty"`
	OpenLabels       map[string][]string         `json:"open_labels,omitempty"`
	// JourneyRequired is a change-wide requirement, independent of the head or current labels.
	JourneyRequired bool              `json:"journey_required,omitempty"`
	Journey         *journeySelection `json:"journey,omitempty"`
	JourneyRequest  *journeyRequest   `json:"journey_request,omitempty"`
	JourneyRuns     []journeyRun      `json:"journey_runs,omitempty"`

	Prerequisites  *prerequisiteRound  `json:"prerequisites,omitempty"`
	FilingOrigin   *filing.IssueOrigin `json:"filing_origin,omitempty"`
	WorkflowSeeded bool                `json:"workflow_seeded,omitempty"`
	Workflows      []workflowRevision  `json:"workflows,omitempty"`
	WorkflowUse    workflowUse         `json:"workflow_use,omitzero"`
}

func (item itemRecord) issueRewrite(generation int64) *admission.IssueRewrite {
	for i := range item.IssueRewrites {
		if item.IssueRewrites[i].Decision == generation {
			return &item.IssueRewrites[i]
		}
	}
	return nil
}

// journeySelection identifies the entire spec and the attempt that supplied it.
// SourceHead is the head that supplied the spec, when there was one. A later
// journey binds the selection's generation to the head it actually exercises.
type journeySelection struct {
	Generation int64             `json:"generation"`
	SourceHead string            `json:"source_head,omitempty"`
	Spec       roles.JourneySpec `json:"spec"`
}

// journeyRequest binds a spec-only Planner to the change and plan cycle.
type journeyRequest struct {
	Generation     int64  `json:"generation"`
	PlanGeneration int64  `json:"plan_generation"`
	PR             int    `json:"pr"`
	Head           string `json:"head"`
}

func (item *itemRecord) selectJourney(generation int64, head string, spec *roles.JourneySpec) {
	if spec != nil && generation >= latestPlan(item.Plans).Generation &&
		(item.Journey == nil || generation > item.Journey.Generation) {
		item.Journey = &journeySelection{Generation: generation, SourceHead: head, Spec: *spec}
		item.JourneyRequest = nil
	}
}

func (item itemRecord) journeyOutstandingAtClose(cfg target.Journeys, reset int64) bool {
	if !item.JourneyRequired || item.ClosedMergedPR != nil && *item.ClosedMergedPR == 0 {
		return false
	}
	// Older closed records need a live observation to learn the PR and head.
	if item.ClosedMergedPR == nil || item.ClosedMergedHead == "" || item.Journey == nil {
		return true
	}
	pr, head := *item.ClosedMergedPR, item.ClosedMergedHead
	if slices.ContainsFunc(item.JourneyRuns, func(run journeyRun) bool {
		return run.PR == pr && run.Head == head && run.needsJudge()
	}) {
		return true
	}
	return len(cfg.Up) != 0 && item.journeyCanProgress(pr, head, true, reset)
}

func (item itemRecord) needsJourneySpec(pr *PRFact) bool {
	return item.JourneyRequired && item.Journey == nil && pr != nil &&
		pr.Head != "" && (!pr.Closed || pr.Merged)
}

// A merged change can still need a planner after the issue closes, including
// when a live label first marks the change as user-facing on this pass.
func (item itemRecord) mergedJourneyMayNeedOrigin(f Facts) bool {
	return f.PR != nil && f.PR.Merged && item.Journey == nil &&
		(item.JourneyRequired || f.IssueUserFacing || f.PR.UserFacing)
}

func (item itemRecord) requestedJourney(pr *PRFact) bool {
	req := item.JourneyRequest
	return req != nil && item.needsJourneySpec(pr) && req.PR == pr.Number &&
		req.Head == pr.Head && req.PlanGeneration == latestPlan(item.Plans).Generation
}

// textEdit holds the earliest time another edit of an attempt's text on its PR
// may be sent after a failed read-back.
type textEdit struct {
	Attempt string    `json:"attempt"`
	PR      int       `json:"pr"`
	NextAt  time.Time `json:"next_at"`
}

type previousEvidence struct {
	evidencePublication
	PR   int    `json:"pr,omitempty"`
	Body string `json:"body,omitempty"`
}

func attemptKey(issue int, attempt string) string {
	return fmt.Sprintf("%d/%s", issue, attempt)
}

func (r reconciler) saveItemProgress(ctx context.Context, key controlplane.Key, row *controlplane.Resource, item itemRecord) error {
	data, err := json.Marshal(item)
	if err != nil {
		return err
	}
	// The revision fences replay against changes since this snapshot.
	written, err := r.store.Write(ctx, key, controlplane.Change{
		ExpectedRevision: row.Revision,
		Phase:            row.Phase,
		Data:             data,
	})
	if written {
		row.Revision++
	}
	return err
}

type reviewRecord struct {
	WorkItem string `json:"work_item"`
	Review
}

const branchPrefix = "seter/issue-"

// Branch names the WorkItem's pull request branch.
func Branch(n int) string { return branchPrefix + strconv.Itoa(n) }

// BranchIssue is the inverse of Branch for webhook head refs.
func BranchIssue(branch string) (int, bool) {
	number, ok := strings.CutPrefix(branch, branchPrefix)
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(number)
	return n, err == nil && n > 0 && Branch(n) == branch
}

// RecordPullRequestText records the observed text published on a WorkItem's PR.
func RecordPullRequestText(ctx context.Context, store *controlplane.Store, issue, pr int, title, body string) error {
	if issue <= 0 || pr <= 0 {
		return fmt.Errorf("invalid issue or pull request number")
	}
	key := controlplane.IssueKey(issue)
	row, err := store.Get(ctx, key)
	if err != nil {
		return err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return fmt.Errorf("read WorkItem #%d for pull request text: %w", issue, err)
	}
	text := queue.Text{PR: pr, Title: title, Body: body}
	if item.PublishedText != nil && *item.PublishedText == text {
		return nil
	}
	item.PublishedText = &text
	data, err := json.Marshal(item)
	if err != nil {
		return err
	}
	// The revision fences changes since the read, and identical text is a no-op.
	_, err = store.Write(ctx, key, controlplane.Change{ExpectedRevision: row.Revision, Phase: row.Phase, Data: data})
	return err
}

// PullRequestText reads the published text from a WorkItem snapshot.
func PullRequestText(row controlplane.Resource) (queue.Text, error) {
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return queue.Text{}, err
	}
	if item.PublishedText == nil {
		return queue.Text{}, nil
	}
	return *item.PublishedText, nil
}

const (
	MergeEnqueueing = "enqueueing"
	MergeQueued     = "queued"
	MergeRemoved    = "removed"
	MergeSquashing  = "squashing"
	MergeMerged     = "merged"
)

type MergeRecord struct {
	ReadySince   time.Time      `json:"ready_since,omitzero"`
	PastMerges   []MergedHead   `json:"past_merges,omitempty"`
	Merged       time.Time      `json:"merged,omitzero"`
	Enqueues     int            `json:"enqueues,omitempty"`
	PR           int            `json:"pr,omitempty"`
	Head         string         `json:"head,omitempty"`
	TargetBranch string         `json:"target_branch,omitempty"`
	Baseline     string         `json:"baseline,omitempty"`
	Removals     []MergeRemoval `json:"removals,omitempty"`
	Hold         string         `json:"hold,omitempty"`
	HoldSequence int            `json:"hold_sequence,omitempty"`
	HoldWatches  []int          `json:"hold_watches,omitempty"`
}

type MergedHead struct {
	PR       int       `json:"pr"`
	Ready    time.Time `json:"ready,omitzero"`
	Merged   time.Time `json:"merged"`
	Enqueues int       `json:"enqueues,omitempty"`
}

// HasUnsettledRemoval reports whether a removal holds this PR and head.
func (m MergeRecord) HasUnsettledRemoval(pr int, head string) bool {
	return slices.ContainsFunc(m.Removals, func(removal MergeRemoval) bool {
		return removal.PR == pr && removal.Head == head && removal.Settled == ""
	})
}

type MergeRemoval struct {
	PR   int    `json:"pr"`
	Head string `json:"head"`
	queue.RemovalEvent
	Observed         time.Time        `json:"observed,omitzero"`
	Cuts             []logread.LogCut `json:"cuts,omitempty"`
	JudgeGeneration  int64            `json:"judge_generation,omitempty"`
	RebaseGeneration int64            `json:"rebase_generation,omitempty"`
	Verdict          string           `json:"verdict,omitempty"`
	VerdictReason    string           `json:"verdict_reason,omitempty"`
	CauseTitle       string           `json:"cause_title,omitempty"`
	CauseBody        string           `json:"cause_body,omitempty"`
	Cause            int              `json:"cause,omitempty"`
	CauseLinked      bool             `json:"cause_linked,omitempty"`
	CauseFiling      bool             `json:"cause_filing,omitempty"`
	Base             string           `json:"base,omitempty"`
	Checks           []FailedCheck    `json:"checks,omitempty"`
	Hold             string           `json:"hold,omitempty"`
	Settled          string           `json:"settled,omitempty"`
	WatchHold        bool             `json:"watch_hold,omitempty"`
}

type FailedCheck struct {
	ID         int64  `json:"id,omitempty"`
	Name       string `json:"name"`
	URL        string `json:"url"`
	Conclusion string `json:"conclusion"`
}

func LoadMerge(ctx context.Context, store *controlplane.Store, item controlplane.Key) (MergeRecord, controlplane.Resource, error) {
	key := controlplane.Key{Kind: controlplane.Merge, ID: item.ID}
	row, err := store.Get(ctx, key)
	var record MergeRecord
	if err == nil && row.Revision != 0 {
		if err := json.Unmarshal(row.Data, &record); err != nil {
			return MergeRecord{}, row, fmt.Errorf("decode merge record for WorkItem %s: %w", item.ID, err)
		}
	}
	return record, row, err
}

func WriteMerge(ctx context.Context, store *controlplane.Store, item controlplane.Key, row controlplane.Resource, record MergeRecord, phase, step, cause string) error {
	return writeMerge(ctx, store, item, record, controlplane.Change{
		ExpectedRevision: row.Revision,
		Phase:            phase,
		Step:             step,
		Cause:            cause,
		RecordEvent:      step != "",
	})
}

func writeMerge(ctx context.Context, store *controlplane.Store, item controlplane.Key, record MergeRecord, change controlplane.Change) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	change.Data = data
	written, err := store.Write(ctx, controlplane.Key{Kind: controlplane.Merge, ID: item.ID}, change)
	if written {
		store.Requeue(item)
	}
	return err
}

// RecordPlan records one plan per Planner generation.
func RecordPlan(ctx context.Context, store *controlplane.Store, issue int, plan Plan) error {
	return recordPlan(ctx, store, issue, plan.Generation, func(*itemRecord) (Plan, error) {
		return plan, nil
	})
}

func recordPlan(ctx context.Context, store *controlplane.Store, issue int, generation int64, answer func(*itemRecord) (Plan, error)) error {
	return recordItemResult(ctx, store, issue, fmt.Sprintf("plan:%d", generation), func(item *itemRecord) error {
		plan, err := answer(item)
		if err != nil {
			return err
		}
		if plan.Workflow != nil && plan.Attempt == "" {
			return invalidStop("workflow", "a workflow replacement requires a source attempt")
		}
		if plan.Generation > latestPlan(item.Plans).Generation {
			plan.WorkflowRevision = item.acceptWorkflow(plan.Attempt, plan.Generation, plan.Generation, plan.WorkflowBase, plan.Workflow)
			// A new plan starts a new cycle, even if it supplies no spec.
			if item.Journey == nil || item.Journey.Generation < plan.Generation {
				item.Journey = nil
			}
			item.JourneyRequest = nil
		}
		item.Plans = append(item.Plans, plan)
		item.selectJourney(plan.Generation, plan.Head, plan.Journey)
		return nil
	})
}

func recordTriageDecision(ctx context.Context, store *controlplane.Store, issue int, decision triageDecision) error {
	return recordItemResult(ctx, store, issue, triageStep(decision.Generation), func(item *itemRecord) error {
		item.TriageDecisions = append(item.TriageDecisions, decision)
		return nil
	})
}

func triageStep(generation int64) string { return fmt.Sprintf("triage:%d", generation) }

func pendingTriage(decisions []triageDecision, sourceClosed bool) *triageDecision {
	var pending *triageDecision
	for i := range decisions {
		d := &decisions[i]
		// Only a staged replacement batch carries work through source closure.
		if sourceClosed && len(d.Progress.Parts) == 0 {
			continue
		}
		if d.Input != nil && d.JourneyRequestGeneration == 0 && !d.Progress.Completed && !d.Progress.Superseded &&
			(pending == nil || d.Generation < pending.Generation) {
			pending = d
		}
	}
	return pending
}

// checkpointTriage writes the state and its generation's checkpoint together.
// An empty step saves a retry observation for a still-pending write.
func (r reconciler) checkpointTriage(ctx context.Context, row *controlplane.Resource, item itemRecord, d *triageDecision, step string) error {
	key := controlplane.IssueKey(item.Issue)
	if step == "" {
		return r.saveItemProgress(ctx, key, row, item)
	}
	data, err := json.Marshal(item)
	if err != nil {
		return err
	}
	written, err := r.store.Write(ctx, key, controlplane.Change{
		ExpectedRevision: row.Revision,
		Phase:            row.Phase,
		Data:             data,
		Step:             triageStep(d.Generation) + ":" + step,
	})
	if written {
		row.Revision++
	}
	return err
}

func recordItemResult(ctx context.Context, store *controlplane.Store, issue int, step string, apply func(*itemRecord) error) error {
	key := controlplane.IssueKey(issue)
	row, err := store.Get(ctx, key)
	if err != nil {
		return err
	}
	// A result committed before a crash remains accepted even if the
	// issue, head or admission changes before attempt settlement retries.
	if recorded, err := store.StepRecorded(ctx, key, step); err != nil || recorded {
		return err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return fmt.Errorf("read WorkItem #%d for %s: %w", issue, step, err)
	}
	if err := apply(&item); err != nil {
		return err
	}
	data, err := json.Marshal(item)
	if err != nil {
		return err
	}
	// The generation's step fences replay even when a newer result exists.
	_, err = store.Write(ctx, key, controlplane.Change{
		ExpectedRevision: row.Revision,
		Phase:            row.Phase,
		Data:             data,
		Step:             step,
	})
	return err
}

// RecordReview records one Review per attempt generation and wakes its item.
func RecordReview(ctx context.Context, store *controlplane.Store, issue int, result Review) error {
	item := controlplane.IssueKey(issue)
	key := reviewKey(item, result.Generation)
	data, err := json.Marshal(reviewRecord{WorkItem: item.ID, Review: result})
	if err != nil {
		return err
	}
	// The item and generation key and its checkpoint identify a repeated review.
	written, err := store.Write(ctx, key, controlplane.Change{
		Step:  "record",
		Phase: string(result.Verdict),
		Data:  data,
		Cause: "review recorded",
	})
	if written {
		store.Requeue(item)
	}
	return err
}

func reviewKey(item controlplane.Key, generation int64) controlplane.Key {
	return controlplane.Key{Kind: controlplane.Review, ID: fmt.Sprintf("%s/%d", item.ID, generation)}
}

func itemReviews(ctx context.Context, store *controlplane.Store, item controlplane.Key) ([]Review, error) {
	keys, err := store.List(ctx, controlplane.Review)
	if err != nil {
		return nil, err
	}
	var reviews []Review
	for _, key := range keys {
		if !strings.HasPrefix(key.ID, item.ID+"/") {
			continue
		}
		record, err := loadReview(ctx, store, key)
		if err != nil {
			return nil, err
		}
		reviews = append(reviews, record.Review)
	}
	return reviews, nil
}

func loadReview(ctx context.Context, store *controlplane.Store, key controlplane.Key) (reviewRecord, error) {
	row, err := store.Get(ctx, key)
	if err != nil {
		return reviewRecord{}, err
	}
	var record reviewRecord
	if err := json.Unmarshal(row.Data, &record); err != nil {
		return reviewRecord{}, fmt.Errorf("decode Review %s: %w", key.ID, err)
	}
	return record, nil
}
