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

	now := r.now()
	scope := newCommentScope(r, key, item.Issue, planCommentKind, now)
	for i := range item.Plans {
		if plan := &item.Plans[i]; plan.Attempt != "" {
			scope.posts[attemptKey(item.Issue, plan.Attempt)] = &plan.Post
		}
	}

	var after time.Duration
	var postErr error
	for i := range item.Plans {
		plan := &item.Plans[i]
		if plan.Attempt == "" || (plan.Post.ObjectID != 0 && !plan.Post.Watching(now)) {
			continue
		}
		markerKey := attemptKey(item.Issue, plan.Attempt)
		wait, err := scope.step(ctx, markerKey, &plan.Post, renderPlanComment(*plan, markerKey), func(ctx context.Context) error {
			return r.saveItemProgress(ctx, key, &row, item)
		})
		if errors.Is(err, controlplane.ErrConflict) {
			r.store.Requeue(key)
			return after, postErr
		}
		if err != nil {
			postErr = errors.Join(postErr, fmt.Errorf("post plan from attempt %s: %w", plan.Attempt, err))
		}
		after = controlplane.Sooner(after, wait)
	}
	return after, postErr
}

type commentScope struct {
	r      reconciler
	key    controlplane.Key
	number int
	kind   string
	now    time.Time
	posts  map[string]*github.KeyedCreate
}

func newCommentScope(r reconciler, key controlplane.Key, number int, kind string, now time.Time) commentScope {
	return commentScope{r, key, number, kind, now, make(map[string]*github.KeyedCreate)}
}

func (s commentScope) step(ctx context.Context, marker string, record *github.KeyedCreate, body string, save func(context.Context) error) (time.Duration, error) {
	post := *record
	progress, err := post.Step(ctx, s.now, s.kind, marker, github.Scope{
		Lookup: func(ctx context.Context) ([]github.Keyed, error) {
			return github.MarkedComments(ctx, s.r.repo, s.number, issues.ToolPrefix, s.kind)
		},
		Create: func(ctx context.Context) (int64, error) {
			// An unresolved intent finds this App-authored footer before creating again.
			return s.r.repo.CreateComment(ctx, s.number, body)
		},
		Delete: s.r.repo.DeleteComment,
		Repeat: true,
		Checkpointed: func(_ context.Context, _, marker string) (int64, time.Time, bool, error) {
			if other := s.posts[marker]; other != nil && other.ObjectID != 0 {
				return other.ObjectID, other.IntentAt, true, nil
			}
			return 0, time.Time{}, false, nil
		},
		Retired: func(ctx context.Context, _, _ string, id int64, delay time.Duration) error {
			return s.r.store.RecordEvent(ctx, s.key, fmt.Sprintf("stray %s comment %d retired %s after intent", s.kind, id, delay))
		},
		Save: func(ctx context.Context) error {
			if post.Refused {
				// The intent write wakes the controller before error backoff.
				post.NextAt = s.now.Add(interval)
			}
			previous := *record
			*record = post
			if err := save(ctx); err != nil {
				*record = previous
				return err
			}
			return nil
		},
	})
	return progress.After, err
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
