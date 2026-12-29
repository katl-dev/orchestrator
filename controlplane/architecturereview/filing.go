package architecturereview

import (
	"context"
	"errors"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
)

// SpreadFiler reconciles a measured review through found-work intake.
type SpreadFiler interface {
	FileSpread(context.Context, int, github.Issue, filing.SpreadReview) (map[string]filing.SpreadOutcome, time.Duration, error)
}

// FileHead files the answers that still have supporting evidence at merge.
// The caller supplies the merged PR's WorkItem and the surviving citations.
func FileHead(ctx context.Context, filer SpreadFiler, pr github.PR, item github.Issue, review filing.SpreadReview) (map[string]filing.SpreadOutcome, time.Duration, error) {
	if !pr.Merged && pr.State != "MERGED" || review.Evidence == nil || review.Evidence.Window {
		return nil, 0, errors.New("head spread filing requires a merged PR and a head review")
	}
	return filer.FileSpread(ctx, pr.Number, item, review)
}

// FileWindow files from Scope's checkpointed control issue. Its parent,
// labels and milestone have no bearing on the correction's placement.
func FileWindow(ctx context.Context, store *controlplane.Store, filer *filing.Filer, review filing.SpreadReview) (map[string]filing.SpreadOutcome, time.Duration, error) {
	if review.Evidence == nil || !review.Evidence.Window {
		return nil, 0, errors.New("window spread filing requires a window review")
	}
	record, err := control.Read(ctx, store)
	if err != nil {
		return nil, 0, err
	}
	if record.Issue.ObjectID == 0 {
		return nil, 0, errors.New("window spread filing is waiting for the control issue checkpoint")
	}
	return filer.FileSpread(ctx, int(record.Issue.ObjectID), github.Issue{}, review)
}
