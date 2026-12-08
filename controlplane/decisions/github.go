package decisions

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/issues"
)

type postRecord struct {
	IntentAt  time.Time `json:"intent_at"`
	CommentID int64     `json:"comment_id,omitempty"`
}

func (d *Decisions) post(ctx context.Context, key controlplane.Key, row *controlplane.Resource, record any, posts *map[string]postRecord, number int, kind, markerKey, body string) error {
	post, hasIntent := (*posts)[kind]
	if post.CommentID != 0 {
		return nil
	}
	if hasIntent {
		comments, err := d.gh.Comments(ctx, number)
		if err != nil {
			return err
		}
		for _, comment := range comments {
			if found, ok := issues.MarkerKey(comment.Body, d.cfg.Prefix, kind); ok && found == markerKey {
				post.CommentID = comment.ID
				break
			}
		}
	} else {
		if *posts == nil {
			*posts = make(map[string]postRecord)
		}
		post.IntentAt = d.cfg.Now()
		(*posts)[kind] = post
		if err := d.write(ctx, key, *row, row.Phase, "", "", record); err != nil {
			return err
		}
		row.Revision++
	}

	if post.CommentID == 0 {
		// A retry with an intent and no checkpoint finds the App's comment
		// by its footer before trying another create.
		id, err := d.gh.CreateComment(ctx, number, body+"\n\n"+issues.Marker(d.cfg.Prefix, kind, markerKey))
		if err != nil {
			return err
		}
		if id <= 0 {
			return fmt.Errorf("GitHub returned invalid ID %d for %s comment", id, kind)
		}
		post.CommentID = id
	}
	(*posts)[kind] = post
	if err := d.write(ctx, key, *row, row.Phase, "", "post:"+kind, record); err != nil {
		return err
	}
	row.Revision++
	return nil
}

func (d *Decisions) label() string {
	return d.cfg.Prefix + "/action-needed"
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
