package workitem

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
)

const pullRequestKind = "pull-request"

// publishDelivery reports whether the attempt can settle and when to retry if pending.
func (r reconciler) publishDelivery(ctx context.Context, key controlplane.Key, issue int, attempt controlplane.AttemptRecord) (bool, time.Duration, error) {
	pushes, err := r.store.Pushes(ctx, attempt.ID)
	if err != nil {
		return false, 0, err
	}
	commit, pending := deliveryPushHead(pushes)
	if pending {
		return false, 0, nil
	}
	if commit == "" {
		return true, 0, nil
	}

	message, err := r.deliveryMessage(attempt)
	if err != nil {
		return false, 0, err
	}
	row, err := r.store.Get(ctx, key)
	if err != nil {
		return false, 0, err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return false, 0, fmt.Errorf("read WorkItem %s for pull request publication: %w", key.ID, err)
	}
	markerKey := attemptKey(issue, attempt.ID)
	open := item.Opens[attempt.ID]
	var pr github.PR
	if open.IntentAt.IsZero() || open.Landed && open.ObjectID == 0 {
		// A duplicate refusal can refer to a PR opened by an earlier
		// attempt. Retain the intent so recovery cannot POST again, but
		// update that PR under its own key if our key is absent.
		var pendingKey string
		if open.Landed {
			pendingKey = markerKey
		}
		pr, err = r.openAppPullRequest(ctx, item, pendingKey)
		if err != nil {
			return false, 0, err
		}
		if pr.Number != 0 {
			markerKey = existingPullRequestKey(item, pr, markerKey)
		}
	}

	title := message.Subject()
	body := fmt.Sprintf("%s\n\nRefs #%d\n\n%s", message.Body(), issue,
		issues.Marker(issues.ToolPrefix, pullRequestKind, markerKey))
	number := pr.Number
	if number == 0 {
		var after time.Duration
		number, after, err = r.createPullRequest(ctx, key, row, item, attempt.ID, markerKey, title, body)
		if err != nil || number == 0 {
			return false, after, err
		}
		// The checkpoint identifies the object. Confirm that its live text
		// matches the validated rendering even after a recovered create.
		pr, err = r.issues.RefreshPR(ctx, number)
		if err != nil {
			return false, 0, err
		}
		if err := r.labelOpenedPullRequest(ctx, key, attempt.ID, pr, commit); err != nil {
			return false, 0, err
		}
	}
	if pr.Title != title || pr.Body != body {
		if edit := item.TextEdit; edit != nil && edit.Attempt == attempt.ID && edit.PR == number {
			if now := r.now(); now.Before(edit.NextAt) {
				return false, edit.NextAt.Sub(now), nil
			}
		}
		// Comparing live text with the rendering detects a repeated edit,
		// including one whose response was lost.
		if err := r.repo.EditPullRequest(ctx, number, title, body); err != nil {
			return false, 0, fmt.Errorf("edit pull request #%d: %w", number, err)
		}
		// A successful PATCH alone is insufficient evidence of the text.
		// Read the same PR live before acknowledging the delivery.
		pr, err = r.issues.RefreshPR(ctx, number)
		if err != nil {
			return false, 0, err
		}
	}
	// Record only the validated rendering, once the live read-back matches it.
	if pr.Title != title || pr.Body != body {
		// Creating the PR may have changed the WorkItem since the first read.
		row, err := r.store.Get(ctx, key)
		if err != nil {
			return false, 0, err
		}
		var item itemRecord
		if err := json.Unmarshal(row.Data, &item); err != nil {
			return false, 0, fmt.Errorf("read WorkItem %s for pull request edit: %w", key.ID, err)
		}
		// The next pass detects a repeat from the recorded NextAt deadline.
		item.TextEdit = &textEdit{Attempt: attempt.ID, PR: number, NextAt: r.now().Add(interval)}
		return false, interval, r.saveItemProgress(ctx, key, &row, item)
	}
	err = RecordPullRequestText(ctx, r.store, issue, number, title, body)
	if err != nil {
		return false, 0, err
	}
	var result struct {
		Journey *roles.JourneySpec `json:"journey"`
	}
	// deliveryMessage has validated the result and the passing push has
	// been published. The generation checkpoint makes a replay harmless.
	if err := json.Unmarshal(attempt.Result, &result); err != nil {
		return false, 0, err
	}
	if result.Journey != nil || attempt.WorkflowRevision != "" {
		err = recordItemResult(ctx, r.store, issue, fmt.Sprintf("delivery-journey:%d", attempt.Generation), func(item *itemRecord) {
			if attempt.WorkflowContext == nil || attempt.WorkflowRevision == item.WorkflowUse.Revision {
				item.selectJourney(attempt.Generation, commit, result.Journey)
			}
			if attempt.WorkflowRevision != "" && attempt.WorkflowRevision == item.WorkflowUse.Revision &&
				attempt.WorkflowPlanGeneration == latestPlan(item.Plans).Generation {
				item.acceptWorkflow(attempt.ID, attempt.Generation, attempt.WorkflowPlanGeneration, commit, nil)
			}
		})
	}
	return err == nil, 0, err
}

// Pushes are ordered by number, so the last moved push is the published head.
func deliveryPushHead(pushes []controlplane.PushRecord) (head string, pending bool) {
	for _, push := range pushes {
		if push.Kind == controlplane.PushPassing && push.Outcome == controlplane.PushPending {
			return "", true
		}
		if push.Outcome == controlplane.PushMoved {
			head = push.Commit
		}
	}
	return head, false
}

func (r reconciler) labelOpenedPullRequest(ctx context.Context, key controlplane.Key, attempt string, pr github.PR, commit string) error {
	// The create checkpoint may have advanced the revision.
	row, err := r.store.Get(ctx, key)
	if err != nil {
		return err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return fmt.Errorf("read WorkItem %s for pull request labels: %w", key.ID, err)
	}
	// Once each label's write is recorded, respect its removal until the next head.
	if item.OpenLabelled[attempt] {
		return nil
	}
	cfg, _, configured := r.store.Target()
	if !configured {
		return errors.New("target configuration has not loaded")
	}
	if err := r.ensureGateLabels(ctx, cfg, pr, commit, item.OpenLabels[attempt], func(label string) error {
		if item.OpenLabels == nil {
			item.OpenLabels = make(map[string][]string)
		}
		item.OpenLabels[attempt] = append(item.OpenLabels[attempt], label)
		return r.saveItemProgress(ctx, key, &row, item)
	}); err != nil {
		return err
	}
	if item.OpenLabelled == nil {
		item.OpenLabelled = make(map[string]bool)
	}
	item.OpenLabelled[attempt] = true
	delete(item.OpenLabels, attempt)
	return r.saveItemProgress(ctx, key, &row, item)
}

func (r reconciler) deliveryMessage(attempt controlplane.AttemptRecord) (field.CommitMessage, error) {
	template, err := roles.Load(attempt.Role)
	if err != nil {
		return field.CommitMessage{}, err
	}
	cfg, _, _ := r.store.Target()
	return template.PullRequestMessage(attempt.Result, resultContext(attempt.Grant, cfg.Intake.RequiredSection))
}

// resultContext holds the facts the attempt's grant fixed for validating its
// result. The runner and settlement both check the result under it.
func resultContext(grant controlplane.Grant, requiredSection string) roles.Context {
	if facts := grant.WorkflowContext; facts != nil {
		return roles.Context{
			MarkConfigured: facts.MarkConfigured, Marked: facts.Marked, HasWorkflow: facts.HasWorkflow,
			RequestKind: plannerRequest(grant),
		}
	}
	if grant.Role != investigator {
		return roles.Context{}
	}
	c := roles.Context{SpikeFiledByLoop: grant.SpikeFiledByLoop, RequiredSection: requiredSection}
	for _, dependant := range grant.SpikeDependants {
		c.SpikeDependants = append(c.SpikeDependants, dependant.Number)
	}
	return c
}

// branchPullRequests supplies the same live native facts for phase selection
// and publication, including a previously published PR that the list omits.
func (r reconciler) branchPullRequests(ctx context.Context, item itemRecord) ([]github.PR, error) {
	prs, err := r.repo.BranchPullRequests(ctx, Branch(item.Issue))
	if err != nil {
		return nil, err
	}
	if text := item.PublishedText; text != nil && !slices.ContainsFunc(prs, func(pr github.PR) bool {
		return pr.Number == text.PR
	}) {
		pr, err := r.issues.RefreshPR(ctx, text.PR)
		if err != nil {
			return nil, fmt.Errorf("read published pull request #%d: %w", text.PR, err)
		}
		prs = append(prs, pr)
	}
	return prs, nil
}

func isOpenPullRequest(pr github.PR) bool {
	return pr.State == "OPEN" && !pr.Merged
}

// latestPullRequest prefers an open PR on the branch, including a reopened PR,
// then the highest number within that class.
func latestPullRequest(prs []github.PR) github.PR {
	if len(prs) == 0 {
		return github.PR{}
	}
	return slices.MaxFunc(prs, func(a, b github.PR) int {
		if isOpenPullRequest(a) != isOpenPullRequest(b) {
			if isOpenPullRequest(a) {
				return 1
			}
			return -1
		}
		return cmp.Compare(a.Number, b.Number)
	})
}

func (r reconciler) openAppPullRequest(ctx context.Context, item itemRecord, pendingKey string) (github.PR, error) {
	app, err := r.repo.AppAccountID(ctx)
	if err != nil {
		return github.PR{}, err
	}
	prs, err := r.branchPullRequests(ctx, item)
	if err != nil {
		return github.PR{}, err
	}
	var openPRs []github.PR
	for _, pr := range prs {
		if app <= 0 || pr.Author.ID != app {
			continue
		}
		if pendingKey != "" {
			if key, ok := github.MarkedPullRequestKey(pr, app, issues.ToolPrefix, pullRequestKind); ok && key == pendingKey {
				// KeyedCreate must checkpoint this object, even if closed.
				return github.PR{}, nil
			}
		}
		if isOpenPullRequest(pr) {
			openPRs = append(openPRs, pr)
		}
	}
	return latestPullRequest(openPRs), nil
}

func existingPullRequestKey(item itemRecord, pr github.PR, fallback string) string {
	for attempt, open := range item.Opens {
		if open.ObjectID == int64(pr.Number) {
			return attemptKey(item.Issue, attempt)
		}
	}
	if key, ok := issues.MarkerKey(pr.Body, issues.ToolPrefix, pullRequestKind); ok {
		return key
	}
	return fallback
}

func (r reconciler) createPullRequest(ctx context.Context, key controlplane.Key, row controlplane.Resource, item itemRecord, attempt, markerKey, title, body string) (int, time.Duration, error) {
	if item.Opens == nil {
		item.Opens = make(map[string]github.KeyedCreate)
	}
	open := item.Opens[attempt]
	branch := Branch(item.Issue)
	now := r.now()
	var base string
	progress, err := open.Step(ctx, now, pullRequestKind, markerKey, github.Scope{
		Lookup: func(ctx context.Context) ([]github.Keyed, error) {
			return github.MarkedPullRequests(ctx, r.repo, branch, issues.ToolPrefix, pullRequestKind)
		},
		Prepare: func(ctx context.Context) error {
			var err error
			base, err = r.repo.DefaultBranch(ctx)
			return err
		},
		Create: func(ctx context.Context) (int64, error) {
			// An unresolved intent looks for the marker before another POST.
			return r.repo.CreatePullRequest(ctx, base, branch, title, body)
		},
		Repeat: true,
		Save: func(ctx context.Context) error {
			if open.Refused {
				// Delay retry past the wakeup from saving the intent.
				open.NextAt = now.Add(interval)
			}
			item.Opens[attempt] = open
			return r.saveItemProgress(ctx, key, &row, item)
		},
	})
	if err != nil || !progress.Done {
		return 0, progress.After, err
	}
	return int(open.ObjectID), 0, nil
}
