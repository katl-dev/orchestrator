package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/selection"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
)

type statusRecord struct {
	// Issue-level checkpoints survive the creation and closure of a WorkItem.
	Comment    github.KeyedCreate            `json:"comment"`
	Statements map[string]github.KeyedCreate `json:"statements,omitempty"`
}

func (r reconciler) postStatus(ctx context.Context, key controlplane.Key) (time.Duration, error) {
	number, err := strconv.Atoi(key.ID)
	if err != nil || r.store.DependencyGraphPending() {
		return 0, nil
	}
	generation := r.store.DependencyGraphGeneration()
	fact := r.store.Dependencies(number)
	if !fact.Selected || fact.Held {
		return 0, nil
	}
	cfg, _, configured := r.store.Target()
	if !configured {
		return 0, nil
	}
	clear, err := r.displayPublicationClear(ctx, key)
	if err != nil || !clear {
		return 0, err
	}
	snapshot, err := r.issues.RefreshIssue(ctx, number)
	if errors.Is(err, github.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	labels := slices.Collect(maps.Keys(snapshot.Labels))
	if snapshot.State != "OPEN" || cfg.Labels.Read(labels, snapshot.Type).Excluded ||
		issues.HasLabel(slices.Values(labels), selection.SkipLabel) || slices.ContainsFunc(labels, isActionNeeded) {
		return 0, nil
	}
	item, err := r.statusItem(ctx, number)
	if err != nil {
		return 0, err
	}
	prs, err := r.branchPullRequests(ctx, item)
	if err != nil || actionNeededPR(prs) != 0 {
		return 0, err
	}
	blockers, err := r.statusBlockers(ctx, item, fact)
	if err != nil {
		return 0, err
	}
	attempts, err := r.store.ChargedAttempts(ctx, number)
	if err != nil {
		return 0, err
	}
	if r.store.DependencyGraphPending() || r.store.DependencyGraphGeneration() != generation {
		return 0, nil
	}

	statusKey := controlplane.Key{Kind: controlplane.IssueStatus, ID: key.ID}
	row, err := r.store.Get(ctx, statusKey)
	if err != nil {
		return 0, err
	}
	record := statusRecord{Statements: make(map[string]github.KeyedCreate)}
	if row.Revision != 0 {
		if err := json.Unmarshal(row.Data, &record); err != nil {
			return 0, err
		}
	}
	save := func(ctx context.Context) error {
		data, err := json.Marshal(record)
		if err != nil {
			return err
		}
		written, err := r.store.Write(ctx, statusKey, controlplane.Change{
			ExpectedRevision: row.Revision,
			Phase:            "tracking",
			Data:             data,
			Cause:            "issue status publication",
		})
		if written {
			row.Revision++
		}
		return err
	}

	status := issues.Status{Prefix: issues.ToolPrefix, Key: key.ID, Blockers: blockers, InCycle: len(fact.Cycle.Members) != 0}
	now := r.now()
	var after time.Duration
	var statementErr error
	for _, attempt := range attempts {
		a := attempt.Measure()
		spend, pricing := measures.Spend(a, nil)
		entry := issues.Attempt{Attempt: a, Spend: spend, Share: budget.ChargedShare(attempt), Pricing: pricing}
		entry.Need = ""
		if a.Outcome == measures.OutcomeStopped && a.Need != "" {
			// A runner stop or an invalid result still has a row, without a statement.
			if need, err := validateStop(attempt); err == nil {
				link, next, err := r.stopStatement(ctx, now, statusKey, number, attempt, need, &record, save)
				after = controlplane.Sooner(after, next)
				entry.Need, entry.Link = need.Kind, link
				entry.StatementPending = link == ""
				if err != nil {
					statementErr = errors.Join(statementErr, fmt.Errorf("post statement for attempt %s: %w", attempt.ID, err))
				}
			}
		}
		status.Attempts = append(status.Attempts, entry)
	}
	body, err := issues.RenderStatus(status)
	if err != nil {
		return 0, errors.Join(statementErr, err)
	}
	next, err := r.keepStatusComment(ctx, now, statusKey, number, body, &record.Comment, save)
	return controlplane.Sooner(after, next), errors.Join(statementErr, err)
}

func (r reconciler) keepStatusComment(ctx context.Context, now time.Time, key controlplane.Key, issue int, body string, post *github.KeyedCreate, save func(context.Context) error) (time.Duration, error) {
	if post.ObjectID != 0 {
		comment, err := r.repo.IssueComment(ctx, post.ObjectID)
		switch {
		case errors.Is(err, github.ErrNotFound):
			// A direct 404 establishes deletion. Keep a repeated create's
			// watch alive across the replacement in case a stray lands.
			repeatedAt := post.RepeatedAt
			*post = github.KeyedCreate{RepeatedAt: repeatedAt}
		case err != nil:
			return 0, err
		default:
			app, err := r.repo.AppAccountID(ctx)
			if err != nil {
				return 0, err
			}
			if app <= 0 || comment.Author.ID != app {
				return 0, fmt.Errorf("issue #%d status checkpoint %d is not App-authored", issue, post.ObjectID)
			}
			if comment.Body != body {
				// Read back on retry to detect a PATCH whose response was lost.
				if err := r.repo.UpdateComment(ctx, post.ObjectID, body); err != nil {
					return 0, err
				}
			}
		}
	}
	hadComment := post.ObjectID != 0
	scope := r.commentScope(key, issue, issues.StatusKind, body, func(ctx context.Context) error {
		post.DelayRefusal(now, interval)
		return save(ctx)
	})
	progress, err := post.Step(ctx, now, issues.StatusKind, key.ID, scope)
	if progress.Done && !hadComment {
		// The body of a recovered create may predate the current observation.
		return time.Millisecond, err
	}
	return progress.After, err
}

const stopStatementKind = "stopped-attempt"

func (r reconciler) stopStatement(ctx context.Context, now time.Time, key controlplane.Key, issue int, a controlplane.AttemptRecord, need typedNeed, record *statusRecord, save func(context.Context) error) (string, time.Duration, error) {
	repo := r.store.Identity().Repository
	if source, err := strconv.Atoi(a.WorkItem); err == nil && source > 0 {
		statement, err := decisions.StopStatementID(ctx, r.store, source, a.ID)
		if err != nil {
			return "", 0, err
		}
		if statement != 0 {
			return github.IssueCommentHTMLURL(repo, source, statement), 0, nil
		}
	}
	markerKey := attemptKey(issue, a.ID)
	post := record.Statements[markerKey]
	scope := r.commentScope(key, issue, stopStatementKind, renderStopStatement(need, markerKey), func(ctx context.Context) error {
		post.DelayRefusal(now, interval)
		record.Statements[markerKey] = post
		return save(ctx)
	})
	scope.Checkpointed = func(_ context.Context, _, markerKey string) (int64, time.Time, bool, error) {
		other := record.Statements[markerKey]
		return other.ObjectID, other.IntentAt, other.ObjectID != 0, nil
	}
	progress, err := post.Step(ctx, now, stopStatementKind, markerKey, scope)
	if err != nil || !progress.Done {
		return "", progress.After, err
	}
	return github.IssueCommentHTMLURL(repo, issue, post.ObjectID), progress.After, nil
}

func renderStopStatement(need typedNeed, key string) string {
	var body strings.Builder
	fmt.Fprintf(&body, "## Stopped attempt: %s\n\n%s\n", need.Kind, field.Neutralise(need.Missing))
	for _, section := range []struct{ heading, text string }{
		{"What is blocked", need.Blocks},
		{"Why", need.Why},
		{"What was tried", need.Tried},
		{"Worktree state", need.State},
		{"Conclusion", need.Concluded},
		{"Suggested next step", need.Suggest},
		{"Category", need.Category},
		{"Scope", need.Scope},
		{"What to do", need.Steps},
		{"Required commands", strings.Join(need.Commands, ", ")},
	} {
		if section.text != "" {
			fmt.Fprintf(&body, "\n**%s**\n\n%s\n", section.heading, field.Neutralise(section.text))
		}
	}
	if need.Issue != "" {
		fmt.Fprintf(&body, "\nRelated issue #%s.\n", need.Issue)
	}
	body.WriteByte('\n')
	body.WriteString(issues.Marker(issues.ToolPrefix, stopStatementKind, key))
	return body.String()
}

func (r reconciler) statusItem(ctx context.Context, issue int) (itemRecord, error) {
	item := itemRecord{Issue: issue}
	row, err := r.store.Get(ctx, controlplane.IssueKey(issue))
	if err == nil && row.Revision != 0 {
		err = json.Unmarshal(row.Data, &item)
	}
	return item, err
}
