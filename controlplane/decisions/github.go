package decisions

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

var postKinds = [...]string{"decision", "action-needed", "decision-choice", "decision-answer", "approval", holdPost, holdPointer, approvalPointer}

func answerKey(id, answeredBy string) string { return id + "/" + answeredBy }

func (d *Decisions) post(ctx context.Context, key controlplane.Key, row *controlplane.Resource, record any, posts *map[string]github.KeyedCreate, now time.Time, number int, kind, markerKey, body string) (time.Duration, error) {
	post := (*posts)[kind]
	progress, err := post.Step(ctx, now, kind, markerKey, github.Scope{
		Lookup: func(ctx context.Context) ([]github.Keyed, error) {
			comments, err := d.gh.Comments(ctx, number)
			if err != nil {
				return nil, err
			}
			var objects []github.Keyed
			for _, comment := range comments {
				for _, kind := range postKinds {
					if key, ok := issues.MarkerKey(comment.Body, d.cfg.Prefix, kind); ok {
						objects = append(objects, github.Keyed{ID: comment.ID, Kind: kind, Key: key})
						break
					}
				}
			}
			return objects, nil
		},
		Create: func(ctx context.Context) (int64, error) {
			return d.gh.CreateComment(ctx, number, body+"\n\n"+issues.Marker(d.cfg.Prefix, kind, markerKey))
		},
		Delete: func(ctx context.Context, id int64) error {
			return d.gh.DeleteComment(ctx, number, id)
		},
		Repeat: true,
		Checkpointed: func(ctx context.Context, kind, markerKey string) (int64, time.Time, bool, error) {
			checkpoint, err := d.commentCheckpoint(ctx, number, kind, markerKey)
			return checkpoint.ObjectID, checkpoint.IntentAt, checkpoint.ObjectID != 0, err
		},
		Retired: func(ctx context.Context, kind, markerKey string, id int64, delay time.Duration) error {
			owner := postOwner(kind, markerKey)
			return d.store.RecordEvent(ctx, owner, fmt.Sprintf("stray %s comment %d retired %s after intent", kind, id, delay))
		},
		Save: func(ctx context.Context) error {
			var step string
			if post.ObjectID != 0 && (*posts)[kind].ObjectID == 0 {
				step = "post:" + kind
			}
			if *posts == nil {
				*posts = make(map[string]github.KeyedCreate)
			}
			(*posts)[kind] = post
			if err := d.write(ctx, key, *row, row.Phase, "", step, record); err != nil {
				return err
			}
			row.Revision++
			return nil
		},
	})
	if progress.Done {
		return 0, err
	}
	return progress.After, err
}

func postOwner(kind, markerKey string) controlplane.Key {
	if kind == "approval" || kind == approvalPointer {
		return controlplane.Key{Kind: controlplane.Approval, ID: markerKey}
	}
	if kind == "decision-answer" {
		// A Decision ID is target/rule/cause. The suffix can be a batch ID,
		// which itself contains slashes.
		parts := strings.SplitN(markerKey, "/", 4)
		if len(parts) != 4 {
			return controlplane.Key{}
		}
		markerKey = strings.Join(parts[:3], "/")
	}
	// Hold markers also own a Decision row keyed by the full marker key.
	return controlplane.Key{Kind: controlplane.Decision, ID: markerKey}
}

func (d *Decisions) commentCheckpoint(ctx context.Context, number int, kind, markerKey string) (github.KeyedCreate, error) {
	owner := postOwner(kind, markerKey)
	if owner.ID == "" {
		return github.KeyedCreate{}, nil
	}
	if owner.Kind == controlplane.Approval {
		var record approvalRecord
		_, err := d.load(ctx, owner, &record)
		if err != nil || !commentsOn(kind, number, record.Request.Number, record.PR) {
			return github.KeyedCreate{}, err
		}
		return record.Posts[kind], nil
	}
	if kind == holdPost || kind == holdPointer {
		var record holdRecord
		_, err := d.load(ctx, owner, &record)
		if err != nil || !commentsOn(kind, number, record.Request.Number, record.PR) {
			return github.KeyedCreate{}, err
		}
		return record.Posts[kind], nil
	}
	var record decisionRecord
	_, err := d.load(ctx, owner, &record)
	if err != nil || record.Question.Target != number ||
		kind == "decision-answer" && markerKey != answerKey(owner.ID, record.AnsweredBy) {
		return github.KeyedCreate{}, err
	}
	return record.Posts[kind], nil
}

// commentsOn reports whether a checkpoint of kind applies to a comment on
// number: a pointer lives on the pull request, every other post on the issue.
func commentsOn(kind string, number, issue, pr int) bool {
	if isPointer(kind) {
		return pr != 0 && number == pr
	}
	return number == issue
}

func isPointer(kind string) bool { return kind == holdPointer || kind == approvalPointer }

// watchPosts watches each recorded post on the issue, and each pointer on pr.
func (d *Decisions) watchPosts(ctx context.Context, key controlplane.Key, row *controlplane.Resource, record any, posts *map[string]github.KeyedCreate, now time.Time, number, pr int, answeredBy string) error {
	for _, kind := range postKinds {
		post := (*posts)[kind]
		if !post.Watching(now) || now.Before(post.NextAt) {
			continue
		}
		target := number
		if isPointer(kind) {
			if pr == 0 {
				continue
			}
			target = pr
		}
		markerKey := key.ID
		if kind == "decision-answer" {
			markerKey = answerKey(key.ID, answeredBy)
		}
		if _, err := d.post(ctx, key, row, record, posts, now, target, kind, markerKey, ""); err != nil {
			return err
		}
	}
	return nil
}

func watchRequeue(after time.Duration, posts map[string]github.KeyedCreate, now time.Time) time.Duration {
	for _, post := range posts {
		if post.Watching(now) {
			watchAfter := max(nextPass, post.NextAt.Sub(now))
			if after <= 0 || watchAfter < after {
				after = watchAfter
			}
		}
	}
	return after
}

func (d *Decisions) label() string {
	return d.cfg.Prefix + issues.ActionNeededSuffix
}

func (d *Decisions) hasLabel(ctx context.Context, number int) (bool, error) {
	labels, err := d.gh.Labels(ctx, number)
	return slices.Contains(labels, d.label()), err
}

func (d *Decisions) ensureLabel(ctx context.Context, number int) error {
	present, err := d.hasLabel(ctx, number)
	if err != nil || present {
		return err
	}
	// The label is a set value. On retry, a fresh read detects a write
	// whose response or checkpoint was lost.
	return d.gh.AddLabel(ctx, number, d.label())
}
