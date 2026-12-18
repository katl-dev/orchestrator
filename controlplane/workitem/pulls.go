package workitem

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
)

const pullRequestKind = "pull-request"

// publishDelivery reports whether the attempt can settle.
func (r reconciler) publishDelivery(ctx context.Context, key controlplane.Key, issue int, attempt controlplane.AttemptRecord) (bool, error) {
	pushes, err := r.store.Pushes(ctx, attempt.ID)
	if err != nil {
		return false, err
	}
	moved := false
	for _, push := range pushes {
		if push.Kind == controlplane.PushPassing && push.Outcome == controlplane.PushPending {
			return false, nil
		}
		moved = moved || push.Outcome == controlplane.PushMoved
	}
	if !moved {
		return true, nil
	}

	message, err := deliveryMessage(attempt)
	if err != nil {
		return false, err
	}
	row, err := r.store.Get(ctx, key)
	if err != nil {
		return false, err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return false, fmt.Errorf("read WorkItem %s for pull request publication: %w", key.ID, err)
	}
	branch := Branch(issue)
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
		pr, err = r.openAppPullRequest(ctx, branch, pendingKey)
		if err != nil {
			return false, err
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
		number, err = r.createPullRequest(ctx, key, row, item, attempt.ID, markerKey, title, body)
		if err != nil || number == 0 {
			return false, err
		}
	} else if pr.Title != title || pr.Body != body {
		// A fresh branch read detects an edit whose response was lost.
		if err := r.repo.EditPullRequest(ctx, number, title, body); err != nil {
			return false, fmt.Errorf("edit pull request #%d: %w", number, err)
		}
		// A successful PATCH alone is insufficient evidence of the text.
		// Read the same PR live before acknowledging the delivery.
		updated, err := r.issues.RefreshPR(ctx, number)
		if err != nil {
			return false, err
		}
		if updated.Title != title || updated.Body != body {
			return false, nil
		}
	}
	// Creation has its own durable checkpoint before recording text or settling.
	err = RecordPullRequestText(ctx, r.store, issue, number, title, body)
	return err == nil, err
}

func deliveryMessage(attempt controlplane.AttemptRecord) (field.CommitMessage, error) {
	template, err := roles.Load(attempt.Role)
	if err != nil {
		return field.CommitMessage{}, err
	}
	if err := template.Validate(attempt.Result, roles.Context{}); err != nil {
		return field.CommitMessage{}, err
	}
	var result struct {
		Status string `json:"status"`
		Commit struct {
			Subject string `json:"subject"`
			Body    string `json:"body"`
		} `json:"commit"`
		Summary string   `json:"summary"`
		Risks   []string `json:"risks"`
	}
	if err := json.Unmarshal(attempt.Result, &result); err != nil {
		return field.CommitMessage{}, err
	}
	if result.Status != "done" {
		return field.CommitMessage{}, &roles.Invalid{Problems: []roles.Problem{{Path: "status", Message: "expected done"}}}
	}
	if strings.TrimSpace(result.Commit.Subject) == "" {
		return field.CommitMessage{}, &roles.Invalid{Problems: []roles.Problem{{Path: "commit.subject", Message: "pull request title must not be blank"}}}
	}
	if attempt.Role == debugger {
		return field.NewCommitMessage(result.Commit.Subject, result.Commit.Body)
	}
	body := result.Summary
	if len(result.Risks) > 0 {
		body += "\n\nRisks:\n\n- " + strings.Join(result.Risks, "\n- ")
	}
	message, err := field.NewCommitMessage(result.Commit.Subject, body)
	if err != nil {
		return field.CommitMessage{}, &roles.Invalid{Problems: []roles.Problem{{Path: "summary/risks", Message: err.Error()}}}
	}
	return message, nil
}

func (r reconciler) openAppPullRequest(ctx context.Context, branch, pendingKey string) (github.PR, error) {
	app, err := r.repo.AppAccountID(ctx)
	if err != nil {
		return github.PR{}, err
	}
	prs, err := r.repo.BranchPullRequests(ctx, branch)
	if err != nil {
		return github.PR{}, err
	}
	var latest github.PR
	for _, pr := range prs {
		if app <= 0 || pr.Author.ID != app {
			continue
		}
		if pendingKey != "" {
			if key, ok := issues.MarkerKey(pr.Body, issues.ToolPrefix, pullRequestKind); ok && key == pendingKey {
				// KeyedCreate must checkpoint this object, even if closed.
				return github.PR{}, nil
			}
		}
		if pr.State == "OPEN" && !pr.Merged && pr.Number > latest.Number {
			latest = pr
		}
	}
	return latest, nil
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

func (r reconciler) createPullRequest(ctx context.Context, key controlplane.Key, row controlplane.Resource, item itemRecord, attempt, markerKey, title, body string) (int, error) {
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
		return 0, err
	}
	return int(open.ObjectID), nil
}
