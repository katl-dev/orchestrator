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
	Request ApprovalRequest `json:"request"`
	// PR is the WorkItem's open pull request when the approval was raised, or 0.
	PR int `json:"pr,omitempty"`
	// AdditionalHoldPRs records later pull requests seen open with the label.
	AdditionalHoldPRs []int                         `json:"additional_hold_prs,omitempty"`
	Posts             map[string]github.KeyedCreate `json:"posts,omitempty"`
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
		if record.PR, err = d.gh.OpenPullRequest(ctx, r.Number); err != nil {
			return Pending, 0, err
		}
		return Pending, nextPass, d.write(ctx, key, row, "requested", "requested", "", &record)
	}
	finished, after, err := d.stepLabelGate(ctx, key, row, &record, &record.Posts, labelGate{
		number:            record.Request.Number,
		pr:                record.PR,
		kind:              "approval",
		pointerKind:       approvalPointer,
		terminal:          "granted",
		body:              d.renderApproval(record.Request, record.PR),
		additionalHoldPRs: &record.AdditionalHoldPRs,
	})
	if finished {
		return Granted, after, err
	}
	return Pending, after, err
}
