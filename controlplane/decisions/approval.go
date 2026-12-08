package decisions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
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
	Request ApprovalRequest       `json:"request"`
	Posts   map[string]postRecord `json:"posts,omitempty"`
}

func (d *Decisions) Approve(ctx context.Context, r ApprovalRequest) (ApprovalState, time.Duration, error) {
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

	switch row.Phase {
	case "requested":
		if record.Posts["approval"].CommentID == 0 {
			err := d.post(ctx, key, &row, &record, &record.Posts, record.Request.Number, "approval", key.ID, d.renderApproval(record.Request))
			return Pending, nextPass, err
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
