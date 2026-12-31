package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

const resetCommentKind = "counter-reset"

func (r reconciler) postResets(ctx context.Context, key controlplane.Key) (time.Duration, error) {
	row, err := r.store.Get(ctx, key)
	if err != nil || row.Revision == 0 {
		return 0, err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return 0, fmt.Errorf("read WorkItem %s for reset posts: %w", key.ID, err)
	}
	resets, err := r.store.CounterResets(ctx, item.Issue)
	if err != nil || len(resets) == 0 {
		return 0, err
	}
	if item.ResetPosts == nil {
		item.ResetPosts = make(map[int64]github.KeyedCreate)
	}

	now := r.now()
	prefix := key.ID + "/"
	var after time.Duration
	var postErr error
	for _, reset := range resets {
		post := item.ResetPosts[reset.Sequence]
		if post.ObjectID != 0 && !post.Watching(now) {
			continue
		}
		markerKey := prefix + strconv.FormatInt(reset.Sequence, 10)
		progress, err := post.Step(ctx, now, resetCommentKind, markerKey, github.Scope{
			Lookup: func(ctx context.Context) ([]github.Keyed, error) {
				return github.MarkedComments(ctx, r.repo, item.Issue, issues.ToolPrefix, resetCommentKind)
			},
			Create: func(ctx context.Context) (int64, error) {
				body := fmt.Sprintf("WorkItem counters reset at %s. An open hold still requires removing the `%s` label on GitHub.",
					reset.At.Format(time.RFC3339Nano), issues.ActionNeededLabel)
				// On an uncertain response, look for this App marker before repeating the create.
				return r.repo.CreateComment(ctx, item.Issue, body+"\n\n"+issues.Marker(issues.ToolPrefix, resetCommentKind, markerKey))
			},
			Delete: r.repo.DeleteComment,
			Repeat: true,
			Checkpointed: func(_ context.Context, _, marker string) (int64, time.Time, bool, error) {
				suffix, ok := strings.CutPrefix(marker, prefix)
				if !ok {
					return 0, time.Time{}, false, nil
				}
				sequence, err := strconv.ParseInt(suffix, 10, 64)
				if err != nil {
					return 0, time.Time{}, false, nil
				}
				other := item.ResetPosts[sequence]
				return other.ObjectID, other.IntentAt, other.ObjectID != 0, nil
			},
			Retired: func(ctx context.Context, _, _ string, id int64, delay time.Duration) error {
				return r.store.RecordEvent(ctx, key, fmt.Sprintf("stray counter reset comment %d retired %s after intent", id, delay))
			},
			Save: func(ctx context.Context) error {
				previous := item.ResetPosts[reset.Sequence]
				post.DelayRefusal(now, interval)
				item.ResetPosts[reset.Sequence] = post
				err := r.saveItemProgress(ctx, key, &row, item)
				if err != nil {
					item.ResetPosts[reset.Sequence] = previous
				}
				return err
			},
		})
		if errors.Is(err, controlplane.ErrConflict) {
			r.store.Requeue(key)
			return after, postErr
		}
		if err != nil {
			postErr = errors.Join(postErr, fmt.Errorf("post counter reset %d: %w", reset.Sequence, err))
		}
		after = controlplane.Sooner(after, progress.After)
	}
	return after, postErr
}
