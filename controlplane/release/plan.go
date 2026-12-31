package release

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/selection"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/target"
)

type planCandidates struct {
	view     selection.View
	rank     []int
	mustKeep map[int]bool
	placed   map[int]placement
	started  map[int]bool
	skip     func(github.Issue) bool
}

func (r reconciler) candidates(ctx context.Context, cfg target.Config, rec *storedRelease, opened time.Time) (planCandidates, error) {
	app, err := r.client.AppAccountID(ctx)
	if err != nil {
		return planCandidates{}, err
	}
	checkpoint, err := control.Read(ctx, r.store)
	if err != nil {
		return planCandidates{}, err
	}
	releases, err := listReleases(ctx, r.store)
	if err != nil {
		return planCandidates{}, err
	}
	skipRelease := issueSkipper(releases, app)
	view, err := selection.Collect(ctx, cfg, r.store.Identity().Repository, r.cache.OpenIssues(), r.cache, r.admitter, checkpoint, app, skipRelease)
	if err != nil {
		return planCandidates{}, err
	}
	otherMilestones := make(map[int]bool)
	for _, other := range releases {
		if other.Key != rec.Key && other.Milestone != 0 {
			otherMilestones[other.Milestone] = true
		}
	}
	holds, err := decisions.ListHolds(ctx, r.store)
	if err != nil {
		return planCandidates{}, err
	}
	held := make(map[int]bool)
	for _, hold := range holds {
		if hold.Active() {
			held[hold.Number] = true
		}
	}
	attempts, err := r.store.Attempts(ctx)
	if err != nil {
		return planCandidates{}, err
	}
	attempted := make(map[string]bool)
	latestPlanner := make(map[string]controlplane.AttemptRecord)
	for _, attempt := range attempts {
		attempted[attempt.WorkItem] = true
		if attempt.Role == "planner" && attempt.JourneyRequestGeneration == 0 &&
			attempt.Generation > latestPlanner[attempt.WorkItem].Generation {
			latestPlanner[attempt.WorkItem] = attempt
		}
	}
	openBranches := make(map[string]bool)
	for _, pr := range r.cache.OpenPRs() {
		if !pr.IsCrossRepository {
			openBranches[pr.HeadRef] = true
		}
	}

	mustKeep := make(map[int]bool)
	placed := make(map[int]placement)
	started := make(map[int]bool)
	for i, issue := range view.Issues {
		n := issue.Number
		eligible := view.Selected[n] && !issue.Held && !held[n] && !otherMilestones[issue.Milestone]
		item := controlplane.IssueKey(n).ID
		hasPR := openBranches[r.branch(n)]
		started[n] = attempted[item] || hasPR

		member := issue.Milestone == rec.Milestone
		readHistory := member
		if !member && eligible {
			// Collect may have refreshed an invalidated issue since OpenIssues.
			cached, err := r.cache.Issue(ctx, n)
			if err != nil {
				return planCandidates{}, fmt.Errorf("read issue #%d for milestone history: %w", n, err)
			}
			readHistory = !cached.UpdatedAt.Before(opened)
		}
		var events []github.IssueEvent
		if readHistory {
			events, err = r.milestoneHistory(ctx, n)
			if err != nil {
				return planCandidates{}, err
			}
		}
		if member {
			placed[n], err = r.milestonePlacement(ctx, events, app, cfg.Scope.Milestone)
			if err != nil {
				return planCandidates{}, err
			}
		}
		if !eligible {
			continue
		}
		takenOut, err := r.takenOut(ctx, events, opened, app, cfg.Scope.Milestone)
		if err != nil {
			return planCandidates{}, err
		}
		if takenOut {
			continue
		}
		entry := &view.Order.Open[i]
		entry.Ready = true
		// A planner attempt that settled as applied and done has written the
		// plan in force; a pull request also ends the planning need.
		plan := latestPlanner[item]
		if hasPR || plan.State == measures.StateSettled && plan.Settlement == measures.SettlementApplied &&
			plan.Outcome == measures.OutcomeDone {
			entry.NeedsPlan = false
		}
		mustKeep[n] = issue.TopPriority || placed[n] == byMaintainer
	}
	// The rank ignores current milestone membership so that a partial apply
	// does not reorder the remaining work on the next pass.
	ranked := controlplane.WorkOrder(view.Order)
	rank := make([]int, len(ranked))
	for i, issue := range ranked {
		rank[i] = issue.Number
	}
	return planCandidates{
		view:     view,
		rank:     rank,
		mustKeep: mustKeep,
		placed:   placed,
		started:  started,
		skip: func(issue github.Issue) bool {
			return skipRelease(issue) || control.SkipsIssue(checkpoint, issue, app)
		},
	}, nil
}

func (r reconciler) plan(ctx context.Context, cfg target.Config, rec *storedRelease, opened time.Time) error {
	candidates, err := r.candidates(ctx, cfg, rec, opened)
	if err != nil {
		return err
	}
	plan := completePlan(candidates.rank, candidates.rank, candidates.mustKeep, candidates.view.Order.BlockedBy, cfg.Release.Size)
	milestones := make(map[int]int, len(candidates.view.Issues))
	for _, issue := range candidates.view.Issues {
		milestones[issue.Number] = issue.Milestone
	}

	planned := make(map[int]bool, len(plan))
	for _, n := range plan {
		planned[n] = true
		ok, err := r.updateMilestone(ctx, n, milestones[n], rec.Milestone, nil)
		if err != nil || !ok {
			return err
		}
	}
	app, err := r.client.AppAccountID(ctx)
	if err != nil {
		return err
	}
	for _, issue := range candidates.view.Issues {
		n := issue.Number
		if candidates.placed[n] != byApp || planned[n] || candidates.started[n] {
			continue
		}
		prs, err := r.client.BranchPullRequests(ctx, r.branch(n))
		if err != nil {
			return fmt.Errorf("read pull request history for issue #%d: %w", n, err)
		}
		if len(prs) != 0 {
			continue
		}
		// A remove and re-add can change who placed an issue without
		// changing the milestone number that the fresh issue read sees.
		events, err := r.milestoneHistory(ctx, n)
		if err != nil {
			r.cache.InvalidateIssue(n)
			return err
		}
		placed, err := r.milestonePlacement(ctx, events, app, cfg.Scope.Milestone)
		if err != nil || placed != byApp {
			r.cache.InvalidateIssue(n)
			return err
		}
		ok, err := r.updateMilestone(ctx, n, rec.Milestone, 0, candidates.skip)
		if err != nil || !ok {
			return err
		}
	}
	return r.recordPlan(ctx, rec, plan)
}

// completePlan adds required candidates, walks eligible blockers in rank
// order, and cuts from the tail while protecting required work and its blockers.
func completePlan(order, rank []int, mustKeep map[int]bool, blockedBy map[int][]int, size int) []int {
	places := make(map[int]int, len(rank))
	blockers := make(map[int][]int, len(rank))
	for i, n := range rank {
		places[n] = i
	}
	for _, n := range rank {
		for _, b := range blockedBy[n] {
			if _, eligible := places[b]; eligible {
				blockers[n] = append(blockers[n], b)
			}
		}
		slices.SortFunc(blockers[n], func(a, b int) int { return cmp.Compare(places[a], places[b]) })
	}

	var walk func(int, map[int]bool, func(int))
	walk = func(n int, seen map[int]bool, visit func(int)) {
		if seen[n] {
			return
		}
		seen[n] = true
		for _, b := range blockers[n] {
			walk(b, seen, visit)
		}
		visit(n)
	}
	plan := make([]int, 0, len(rank))
	seen := make(map[int]bool)
	protected := make(map[int]bool)
	appendIssue := func(n int) { plan = append(plan, n) }
	for _, n := range order {
		walk(n, seen, appendIssue)
	}
	for _, n := range rank {
		if mustKeep[n] {
			walk(n, seen, appendIssue)
			walk(n, protected, func(int) {})
		}
	}
	for i, remaining := len(plan)-1, len(plan); i >= 0 && remaining > size; i-- {
		if !protected[plan[i]] {
			plan[i] = 0
			remaining--
		}
	}
	return slices.DeleteFunc(plan, func(n int) bool { return n == 0 })
}

type placement int

const (
	unknownPlacement placement = iota
	byMaintainer
	byApp
)

func (r reconciler) milestoneHistory(ctx context.Context, n int) ([]github.IssueEvent, error) {
	events, err := r.client.IssueTimeline(ctx, n)
	if err != nil {
		return nil, fmt.Errorf("read milestone history of issue #%d: %w", n, err)
	}
	return events, nil
}

func (r reconciler) milestonePlacement(ctx context.Context, events []github.IssueEvent, app int64, scopeMilestone string) (placement, error) {
	last := -1
	for i, event := range slices.Backward(events) {
		if event.Event == "milestoned" {
			last = i
			break
		}
	}
	if last < 0 {
		return unknownPlacement, nil
	}
	actor := events[last].Actor.ID
	if actor != app {
		trusted, err := r.admitter.TrustedAccount(ctx, actor)
		if trusted {
			return byMaintainer, err
		}
		return unknownPlacement, err
	}
	for _, event := range slices.Backward(events) {
		if event.Actor.ID == app || (event.Event != "milestoned" && event.Event != "demilestoned") {
			continue
		}
		trusted, err := r.admitter.TrustedAccount(ctx, event.Actor.ID)
		if err != nil {
			return unknownPlacement, err
		}
		if trusted {
			title := event.Milestone.Title
			if event.Event == "milestoned" && (title == scopeMilestone || matchingPatch(versionMilestone, title) >= 0) {
				return byMaintainer, nil
			}
			break
		}
	}
	return byApp, nil
}

// takenOut reports whether the latest trusted steering of the configured
// milestone removed the issue. Each release reuses the title, so events before
// this release's issue opened do not count. The App's own events never count,
// so its placement cannot undo a maintainer's removal.
func (r reconciler) takenOut(ctx context.Context, events []github.IssueEvent, opened time.Time, app int64, scopeMilestone string) (bool, error) {
	for _, event := range slices.Backward(events) {
		if event.Event != "milestoned" && event.Event != "demilestoned" {
			continue
		}
		if event.Milestone.Title != scopeMilestone || event.CreatedAt.Before(opened) || event.Actor.ID == app {
			continue
		}
		trusted, err := r.admitter.TrustedAccount(ctx, event.Actor.ID)
		if err != nil {
			return false, err
		}
		if trusted {
			return event.Event == "demilestoned", nil
		}
	}
	return false, nil
}

// updateMilestone checks that the live issue matches the snapshot before
// writing, if a milestone change is needed. A mismatch or a write with a
// lost response forces the next pass to read the issue again.
func (r reconciler) updateMilestone(ctx context.Context, n, previous, desired int, skip func(github.Issue) bool) (bool, error) {
	fresh, err := r.cache.RefreshIssue(ctx, n)
	if errors.Is(err, github.ErrNotFound) {
		r.cache.InvalidateIssue(n)
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("refresh issue #%d to check its milestone: %w", n, err)
	}
	if fresh.State != "OPEN" || fresh.Milestone.Number != previous {
		r.cache.InvalidateIssue(n)
		return false, nil
	}
	if previous == desired || (skip != nil && skip(fresh)) {
		return true, nil
	}
	err = r.client.SetIssueMilestone(ctx, n, desired)
	r.cache.InvalidateIssue(n)
	if err != nil {
		return false, fmt.Errorf("set milestone of issue #%d: %w", n, err)
	}
	return true, nil
}

func (r reconciler) recordPlan(ctx context.Context, rec *storedRelease, plan []int) error {
	n := int(rec.Issue.ObjectID)
	fresh, err := r.cache.RefreshIssue(ctx, n)
	if err != nil {
		return fmt.Errorf("refresh release issue #%d before recording its plan: %w", n, err)
	}
	held, err := control.Held(ctx, fresh, r.admitter.TrustedAccount)
	if err != nil || held || fresh.State != "OPEN" {
		return err
	}
	var body strings.Builder
	for i, n := range plan {
		fmt.Fprintf(&body, "%d. #%d\n", i+1, n)
	}
	if len(plan) > 0 {
		body.WriteByte('\n')
	}
	body.WriteString(issues.Marker(issues.ToolPrefix, issueKind, rec.Key))
	// A fresh read of the body detects a completed write even when its
	// response or the following store checkpoint was lost.
	if fresh.Body != body.String() {
		err := r.client.SetIssueBody(ctx, n, body.String())
		r.cache.InvalidateIssue(n)
		if err != nil {
			return fmt.Errorf("write release plan to issue #%d: %w", n, err)
		}
	}
	// The next pass sees the non-nil plan and skips planning. The expected
	// revision fences this checkpoint if the release row changed meanwhile.
	rec.Plan = plan
	return rec.save(ctx, r.store, Working, "release plan applied")
}
