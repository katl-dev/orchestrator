package release

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

type cutMoves struct {
	Issues  []int              `json:"issues,omitempty"`
	Done    bool               `json:"done,omitempty"`
	Comment github.KeyedCreate `json:"comment"`
}

// A saved plan identifies a legacy cut of the release in work even after
// its milestone has been renamed. Existing move progress always takes precedence.
func (rec *storedRelease) enrollCutMoves(wasInWork bool) bool {
	if rec.CutMoves != nil || (!wasInWork && rec.Plan == nil) {
		return false
	}
	rec.CutMoves = &cutMoves{}
	return true
}

func (r reconciler) openMilestoneWork(ctx context.Context, rec *storedRelease) ([]github.Issue, error) {
	numbers, err := r.client.OpenMilestoneIssueNumbers(ctx, rec.Milestone)
	if err != nil {
		return nil, fmt.Errorf("list open issues in release milestone %d: %w", rec.Milestone, err)
	}
	slices.Sort(numbers)
	var open []github.Issue
	for _, n := range numbers {
		if n == int(rec.Issue.ObjectID) {
			continue
		}
		issue, err := r.cache.RefreshIssue(ctx, n)
		if errors.Is(err, github.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read open issue #%d for release %s: %w", n, rec.Key, err)
		}
		if issue.State == "OPEN" && issue.Milestone.Number == rec.Milestone {
			open = append(open, issue)
		}
	}
	return open, nil
}

func atTopPriority(priority issues.Priority, issue github.Issue) bool {
	return priority.Rank(issue.FieldValues[priority.Field]) == priority.TopRank()
}

func (r reconciler) moveCutIssues(ctx context.Context, priority issues.Priority, destination int) (bool, error) {
	releases, err := listReleases(ctx, r.store)
	if err != nil {
		return false, err
	}
	for i := range releases {
		cut := &releases[i]
		if cut.Version == "" {
			continue
		}
		if cut.enrollCutMoves(false) {
			if err := cut.save(ctx, r.store, Phase(cut.row.Phase), "release moves enabled after restore"); err != nil {
				return false, err
			}
		}
		if cut.CutMoves == nil || cut.CutMoves.Done {
			continue
		}
		if done, err := r.moveCutWork(ctx, priority, destination, cut); err != nil || !done {
			return false, err
		}
	}
	return true, nil
}

func (r reconciler) moveCutWork(ctx context.Context, priority issues.Priority, destination int, cut *storedRelease) (bool, error) {
	open, err := r.openMilestoneWork(ctx, cut)
	if err != nil {
		return false, err
	}
	skip := func(issue github.Issue) bool { return atTopPriority(priority, issue) }
	var pending []int
	for _, issue := range open {
		if !skip(issue) {
			pending = append(pending, issue.Number)
		}
	}
	moves := cut.CutMoves
	numbers := append(slices.Clone(moves.Issues), pending...)
	slices.Sort(numbers)
	numbers = slices.Compact(numbers)
	phase := Phase(cut.row.Phase)
	if !slices.Equal(numbers, moves.Issues) {
		moves.Issues = numbers
		if err := cut.save(ctx, r.store, phase, "unfinished release issues recorded for move"); err != nil {
			return false, err
		}
	}
	for _, n := range pending {
		if done, err := r.updateMilestone(ctx, n, cut.Milestone, destination, skip); err != nil || !done {
			return false, err
		}
	}
	// Earlier writes and writes with a lost response are recognized by
	// destination. Keep only the issues that reached it in the move comment.
	var moved []int
	for _, n := range numbers {
		issue, err := r.cache.Issue(ctx, n)
		if errors.Is(err, github.ErrNotFound) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("observe release move for issue #%d: %w", n, err)
		}
		if issue.Milestone.Number == destination {
			moved = append(moved, n)
		}
	}
	if len(numbers) != 0 {
		// Work can join the milestone while the moves are being settled.
		remaining, err := r.openMilestoneWork(ctx, cut)
		if err != nil || slices.ContainsFunc(remaining, func(issue github.Issue) bool { return !skip(issue) }) {
			return false, err
		}
	}
	moves.Issues, moves.Done = moved, true
	err = cut.save(ctx, r.store, phase, "unfinished release issues moved")
	return err == nil, err
}

func (r reconciler) postCutMoves(ctx context.Context, rec *storedRelease) (time.Duration, error) {
	moves := rec.CutMoves
	if moves == nil || !moves.Done || len(moves.Issues) == 0 || rec.Issue.ObjectID == 0 {
		return 0, nil
	}
	const kind = "release-cut-moves"
	now := r.now()
	n := int(rec.Issue.ObjectID)
	post := moves.Comment
	progress, err := post.Step(ctx, now, kind, rec.Key, github.Scope{
		Lookup: func(ctx context.Context) ([]github.Keyed, error) {
			return github.MarkedComments(ctx, r.client, n, issues.ToolPrefix, kind)
		},
		Create: func(ctx context.Context) (int64, error) {
			// The App-authored marker finds the comment after a lost response.
			var body strings.Builder
			body.WriteString("Moved to the next release:\n\n")
			for _, number := range moves.Issues {
				fmt.Fprintf(&body, "- #%d\n", number)
			}
			body.WriteByte('\n')
			body.WriteString(issues.Marker(issues.ToolPrefix, kind, rec.Key))
			return r.client.CreateComment(ctx, n, body.String())
		},
		Delete: r.client.DeleteComment,
		Repeat: true,
		Save: func(ctx context.Context) error {
			previous := moves.Comment
			post.DelayRefusal(now, interval)
			moves.Comment = post
			if err := rec.save(ctx, r.store, Phase(rec.row.Phase), ""); err != nil {
				moves.Comment = previous
				return err
			}
			return nil
		},
	})
	return progress.After, err
}
