package decisions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
)

type Action string

const ActionMergeProtectedSection Action = "merge-protected-section"

type ApprovalRequest struct {
	Action    Action
	Number    int
	Head      string
	Requester string
	Quote     string
}

type approvalRecord struct {
	Request ApprovalRequest               `json:"request"`
	Posts   map[string]github.KeyedCreate `json:"posts,omitempty"`
}

func (d *Decisions) Approve(ctx context.Context, r ApprovalRequest) (state ApprovalState, after time.Duration, err error) {
	if r.Action != ActionMergeProtectedSection || r.Number <= 0 ||
		strings.TrimSpace(r.Head) == "" || strings.Contains(r.Head, "/") ||
		strings.TrimSpace(r.Requester) == "" || strings.TrimSpace(r.Quote) == "" {
		return "", 0, errors.New("invalid approval request")
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	key := controlplane.Key{Kind: controlplane.Approval, ID: fmt.Sprintf("%d/%s/%s", r.Number, r.Action, r.Head)}
	var record approvalRecord
	row, err := d.load(ctx, key, &record)
	if err != nil {
		return Pending, 0, err
	}
	if row.Revision == 0 {
		record.Request = r
		return Pending, nextPass, d.write(ctx, key, row, "requested", "requested", "", &record)
	}
	now := d.cfg.Now()
	if err := d.watchPosts(ctx, key, &row, &record, &record.Posts, now, record.Request.Number, ""); err != nil {
		return Pending, 0, err
	}
	defer func() {
		if err == nil {
			after = watchRequeue(after, record.Posts, now)
		}
	}()

	switch row.Phase {
	case "requested":
		if record.Posts["approval"].ObjectID == 0 {
			if after, err := d.post(ctx, key, &row, &record, &record.Posts, now, record.Request.Number, "approval", key.ID, d.renderApproval(record.Request)); after > 0 || err != nil {
				return Pending, after, err
			}
			return Pending, nextPass, nil
		}
		if err := d.ensureLabel(ctx, record.Request.Number); err != nil {
			return Pending, 0, err
		}
		return Pending, nextPass, d.write(ctx, key, row, "open", "action-needed label set", "", &record)
	case "open":
		present, err := d.hasLabel(ctx, record.Request.Number)
		if err != nil {
			return Pending, 0, err
		}
		if present {
			return Pending, time.Minute, nil
		}
		if err := d.write(ctx, key, row, "granted", "label removed", "", &record); err != nil {
			return Pending, 0, err
		}
		return Granted, 0, nil
	case "granted":
		return Granted, 0, nil
	default:
		return "", 0, fmt.Errorf("approval %q has unexpected phase %q", key.ID, row.Phase)
	}
}
