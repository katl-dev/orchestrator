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
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/queue"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
)

type Plan struct {
	Generation       int64                   `json:"generation"`
	Attempt          string                  `json:"attempt,omitempty"`
	Head             string                  `json:"head"`
	Text             string                  `json:"text"`
	Risk             []PlanRisk              `json:"risk"`
	Journey          *roles.JourneySpec      `json:"journey,omitempty"`
	Post             github.KeyedCreate      `json:"post"`
	Workflow         *roles.OperatorWorkflow `json:"-"`
	WorkflowRevision string                  `json:"workflow_revision,omitempty"`
	WorkflowBase     string                  `json:"workflow_base,omitempty"`
}

type PlanRisk struct {
	Category string `json:"category"`
	Reason   string `json:"reason"`
}

type Review struct {
	Generation int64          `json:"generation"`
	Head       string         `json:"head"`
	Verdict    review.Verdict `json:"verdict"`
}

type triageDecision struct {
	Generation  int64           `json:"generation"`
	Result      json.RawMessage `json:"result"`
	Replacement string          `json:"replacement,omitempty"`
}

type itemRecord struct {
	Issue           int              `json:"issue"`
	Plans           []Plan           `json:"plans,omitempty"`
	TriageDecisions []triageDecision `json:"triage_decisions,omitempty"`
	NextRole        string           `json:"next_role,omitempty"`
	ClosedObserved  bool             `json:"closed_observed,omitempty"`
	// ClosedMergedPR is the merged PR observed at issue closure, or zero
	// when none was observed. Nil means the observation has not been recorded.
	ClosedMergedPR *int                          `json:"closed_merged_pr,omitempty"`
	PublishedText  *queue.Text                   `json:"published_text,omitempty"`
	Checks         *headChecks                   `json:"checks,omitempty"`
	Opens          map[string]github.KeyedCreate `json:"opens,omitempty"`
	TextEdit       *textEdit                     `json:"text_edit,omitempty"`
	// PreviousEvidence holds publication state by PR/head key, excluding Checks' current key.
	// Entries keep the rendered body while publication or stray retirement is outstanding.
	PreviousEvidence map[string]previousEvidence `json:"previous_evidence,omitempty"`
	OpenLabelled     map[string]bool             `json:"open_labelled,omitempty"`
	OpenLabels       map[string][]string         `json:"open_labels,omitempty"`
	// JourneyRequired is a change-wide requirement, independent of the head or current labels.
	JourneyRequired bool               `json:"journey_required,omitempty"`
	Journey         *journeySelection  `json:"journey,omitempty"`
	JourneyRequest  *materialRequest   `json:"journey_request,omitempty"`
	WorkflowSeeded  bool               `json:"workflow_seeded,omitempty"`
	Workflows       []workflowRevision `json:"workflows,omitempty"`
	WorkflowUse     workflowUse        `json:"workflow_use,omitzero"`
	WorkflowRequest *materialRequest   `json:"workflow_request,omitempty"`
}

// journeySelection identifies the entire spec and the attempt that supplied it.
// SourceHead is the head that supplied the spec, when there was one. A later
// journey binds the selection's generation to the head it actually exercises.
type journeySelection struct {
	Generation       int64             `json:"generation"`
	SourceHead       string            `json:"source_head,omitempty"`
	WorkflowRevision string            `json:"workflow_revision,omitempty"`
	Spec             roles.JourneySpec `json:"spec"`
}

// materialRequest binds a read-only Planner request to the change and plan cycle.
type materialRequest struct {
	Workflow         bool   `json:"workflow,omitempty"`
	Generation       int64  `json:"generation"`
	PlanGeneration   int64  `json:"plan_generation"`
	WorkflowRevision string `json:"workflow_revision,omitempty"`
	PR               int    `json:"pr"`
	Head             string `json:"head"`
}

func (item *itemRecord) journeyGenerationFloor() int64 {
	cycle := latestPlan(item.Plans).Generation
	if rev := item.currentWorkflow(); rev != nil {
		return max(cycle, rev.Generation)
	}
	return cycle
}

func (item *itemRecord) selectJourney(generation int64, head string, spec *roles.JourneySpec) {
	if spec != nil && generation >= item.journeyGenerationFloor() &&
		(item.Journey == nil || generation > item.Journey.Generation) {
		item.Journey = &journeySelection{
			Generation: generation, SourceHead: head, WorkflowRevision: item.WorkflowUse.Revision, Spec: *spec,
		}
		item.JourneyRequest = nil
	}
}

func (item itemRecord) needsJourneySpec(pr *PRFact) bool {
	return item.JourneyRequired && item.Journey == nil && pr != nil &&
		pr.Head != "" && (!pr.Closed || pr.Merged)
}

func (item itemRecord) requestedJourney(pr *PRFact) bool {
	req := item.JourneyRequest
	return req != nil && item.needsJourneySpec(pr) && req.PR == pr.Number &&
		req.Head == pr.Head && req.PlanGeneration == latestPlan(item.Plans).Generation &&
		req.WorkflowRevision == item.WorkflowUse.Revision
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
	return r.saveItemStep(ctx, key, row, item, "")
}

func (r reconciler) saveItemStep(ctx context.Context, key controlplane.Key, row *controlplane.Resource, item itemRecord, step string) error {
	data, err := json.Marshal(item)
	if err != nil {
		return err
	}
	// The revision fences replay against changes since this snapshot.
	written, err := r.store.Write(ctx, key, controlplane.Change{
		ExpectedRevision: row.Revision, Phase: row.Phase, Data: data, Step: step,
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
	_, err = store.Write(ctx, key, controlplane.Change{
		ExpectedRevision: row.Revision, Phase: row.Phase, Data: data,
	})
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
	Observed         time.Time     `json:"observed,omitzero"`
	Cuts             []LogCut      `json:"cuts,omitempty"`
	JudgeGeneration  int64         `json:"judge_generation,omitempty"`
	RebaseGeneration int64         `json:"rebase_generation,omitempty"`
	Verdict          string        `json:"verdict,omitempty"`
	VerdictReason    string        `json:"verdict_reason,omitempty"`
	CauseTitle       string        `json:"cause_title,omitempty"`
	CauseBody        string        `json:"cause_body,omitempty"`
	Cause            int           `json:"cause,omitempty"`
	CauseLinked      bool          `json:"cause_linked,omitempty"`
	CauseFiling      bool          `json:"cause_filing,omitempty"`
	Base             string        `json:"base,omitempty"`
	Checks           []FailedCheck `json:"checks,omitempty"`
	Hold             string        `json:"hold,omitempty"`
	Settled          string        `json:"settled,omitempty"`
	WatchHold        bool          `json:"watch_hold,omitempty"`
}

// LogCut is the excerpt for the check at the same position in Checks.
type LogCut struct {
	CheckID    int64    `json:"check_id,omitempty"`
	Generation int64    `json:"generation,omitempty"`
	LogDigest  string   `json:"log_digest,omitempty"`
	Lines      []string `json:"lines,omitempty"`
	Fallback   bool     `json:"fallback,omitempty"`
	Done       bool     `json:"done,omitempty"`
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
		ExpectedRevision: row.Revision, Phase: phase, Step: step, Cause: cause, RecordEvent: step != "",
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
	if plan.Workflow != nil && plan.Attempt == "" {
		return fmt.Errorf("a workflow revision needs its source attempt")
	}
	return recordItemResult(ctx, store, issue, fmt.Sprintf("plan:%d", plan.Generation), func(item *itemRecord) {
		if plan.Generation > latestPlan(item.Plans).Generation {
			item.acceptWorkflow(plan.Attempt, plan.Generation, plan.Generation, plan.WorkflowBase, plan.Workflow)
			plan.WorkflowRevision = item.WorkflowUse.Revision
			item.WorkflowRequest = nil
			// A new plan starts a new cycle, even if it supplies no spec.
			if item.Journey == nil || item.Journey.Generation < plan.Generation {
				item.Journey = nil
			}
			item.JourneyRequest = nil
		}
		item.Plans = append(item.Plans, plan)
		item.selectJourney(plan.Generation, plan.Head, plan.Journey)
	})
}

func recordTriageDecision(ctx context.Context, store *controlplane.Store, issue int, decision triageDecision) error {
	return recordItemResult(ctx, store, issue, fmt.Sprintf("triage:%d", decision.Generation), func(item *itemRecord) {
		item.TriageDecisions = append(item.TriageDecisions, decision)
	})
}

func recordItemResult(ctx context.Context, store *controlplane.Store, issue int, step string, appendResult func(*itemRecord)) error {
	key := controlplane.IssueKey(issue)
	row, err := store.Get(ctx, key)
	if err != nil {
		return err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return fmt.Errorf("read WorkItem #%d for %s: %w", issue, step, err)
	}
	appendResult(&item)
	data, err := json.Marshal(item)
	if err != nil {
		return err
	}
	// The generation's step fences replay even when a newer result exists.
	_, err = store.Write(ctx, key, controlplane.Change{
		ExpectedRevision: row.Revision, Phase: row.Phase, Data: data,
		Step: step,
	})
	return err
}

// RecordReview records one Review per reviewer generation and wakes its item.
func RecordReview(ctx context.Context, store *controlplane.Store, issue int, generation int64, head string, verdict review.Verdict) error {
	item := controlplane.IssueKey(issue)
	key := controlplane.Key{Kind: controlplane.Review, ID: fmt.Sprintf("%s/%d", item.ID, generation)}
	data, err := json.Marshal(reviewRecord{
		WorkItem: item.ID, Review: Review{Generation: generation, Head: head, Verdict: verdict},
	})
	if err != nil {
		return err
	}
	// The item and generation key and its checkpoint identify a repeated review.
	written, err := store.Write(ctx, key, controlplane.Change{
		Step: "record", Phase: string(verdict), Data: data, Cause: "review recorded",
	})
	if written {
		store.Requeue(item)
	}
	return err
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
		row, err := store.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		var record reviewRecord
		if err := json.Unmarshal(row.Data, &record); err != nil {
			return nil, fmt.Errorf("decode Review %s: %w", key.ID, err)
		}
		reviews = append(reviews, record.Review)
	}
	return reviews, nil
}
