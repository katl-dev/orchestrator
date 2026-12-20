package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
)

const planCommentKind = "plan"

func (r reconciler) postPlans(ctx context.Context, key controlplane.Key) (time.Duration, error) {
	row, err := r.store.Get(ctx, key)
	// A finished item's issue is closed and its plans are no longer news.
	if err != nil || row.Revision == 0 || row.Phase == controlplane.WorkItemDone {
		return 0, err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return 0, fmt.Errorf("read WorkItem %s for plan posts: %w", key.ID, err)
	}

	// Plans recorded before comment posting identify their attempt by generation.
	if slices.ContainsFunc(item.Plans, func(p Plan) bool { return p.Attempt == "" }) {
		attempts, err := r.store.WorkItemAttempts(ctx, key.ID)
		if err != nil {
			return 0, err
		}
		for i := range item.Plans {
			plan := &item.Plans[i]
			if plan.Attempt != "" {
				continue
			}
			if j := slices.IndexFunc(attempts, func(a controlplane.AttemptRecord) bool {
				return a.Role == planner && a.Generation == plan.Generation
			}); j >= 0 {
				plan.Attempt = attempts[j].ID
			}
		}
	}

	plans := make(map[string]*Plan)
	for i := range item.Plans {
		if plan := &item.Plans[i]; plan.Attempt != "" {
			plans[planCommentKey(item.Issue, plan.Attempt)] = plan
		}
	}

	now := r.now()
	var after time.Duration
	var postErr error
	for i := range item.Plans {
		plan := &item.Plans[i]
		if plan.Attempt == "" || (plan.Post.ObjectID != 0 && !plan.Post.Watching(now)) {
			continue
		}
		markerKey := planCommentKey(item.Issue, plan.Attempt)
		post := plan.Post
		progress, err := post.Step(ctx, now, planCommentKind, markerKey, github.Scope{
			Lookup: func(ctx context.Context) ([]github.Keyed, error) {
				return github.MarkedComments(ctx, r.repo, item.Issue, issues.ToolPrefix, planCommentKind)
			},
			Create: func(ctx context.Context) (int64, error) {
				// An unresolved intent finds this App-authored footer before creating again.
				return r.repo.CreateComment(ctx, item.Issue, renderPlanComment(*plan, markerKey))
			},
			Delete: r.repo.DeleteComment,
			Repeat: true,
			Checkpointed: func(_ context.Context, _, markerKey string) (int64, time.Time, bool, error) {
				if other := plans[markerKey]; other != nil && other.Post.ObjectID != 0 {
					return other.Post.ObjectID, other.Post.IntentAt, true, nil
				}
				return 0, time.Time{}, false, nil
			},
			Retired: func(ctx context.Context, _, _ string, id int64, delay time.Duration) error {
				return r.store.RecordEvent(ctx, key, fmt.Sprintf("stray plan comment %d retired %s after intent", id, delay))
			},
			Save: func(ctx context.Context) error {
				previous := plan.Post
				if post.Refused {
					// The intent write wakes the controller. Delay another
					// create even if that wakeup arrives before error backoff.
					post.NextAt = now.Add(interval)
				}
				plan.Post = post
				data, err := json.Marshal(item)
				if err == nil {
					// The revision fences replay against changes since this snapshot.
					var written bool
					written, err = r.store.Write(ctx, key, controlplane.Change{
						ExpectedRevision: row.Revision, Phase: row.Phase, Data: data,
					})
					if written {
						row.Revision++
					}
				}
				if err != nil {
					plan.Post = previous
				}
				return err
			},
		})
		if errors.Is(err, controlplane.ErrConflict) {
			r.store.Requeue(key)
			return after, postErr
		}
		if err != nil {
			postErr = errors.Join(postErr, fmt.Errorf("post plan from attempt %s: %w", plan.Attempt, err))
		}
		if progress.After > 0 && (after == 0 || progress.After < after) {
			after = progress.After
		}
	}
	return after, postErr
}

func planCommentKey(issue int, attempt string) string {
	return fmt.Sprintf("%d/%s", issue, attempt)
}

func renderPlanComment(plan Plan, key string) string {
	heading := fmt.Sprintf("**Plan** from generation %d\n\n", plan.Generation)
	footer := "\n\n" + issues.Marker(issues.ToolPrefix, planCommentKind, key)
	body := field.Neutralise(plan.Text)
	if len(heading)+len(body)+len(footer) > github.TextLimit {
		const note = "\n\nThe plan was truncated. The store holds the full text."
		end := github.TextLimit - len(heading) - len(note) - len(footer)
		for !utf8.RuneStart(body[end]) {
			end--
		}
		body = body[:end] + note
	}
	return heading + body + footer
}
