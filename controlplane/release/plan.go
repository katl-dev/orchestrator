package release

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/selection"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/target"
)

func (r reconciler) plan(ctx context.Context, cfg target.Config, rec *storedRelease) error {
	app, err := r.client.AppAccountID(ctx)
	if err != nil {
		return err
	}
	checkpoint, err := control.Read(ctx, r.store)
	if err != nil {
		return err
	}
	releases, err := listReleases(ctx, r.store)
	if err != nil {
		return err
	}
	skipRelease := issueSkipper(releases, app)
	skipControl := func(issue github.Issue) bool { return control.SkipsIssue(checkpoint, issue, app) }
	view, err := selection.Collect(ctx, cfg, r.store.Identity().Repository, r.cache.OpenIssues(), r.cache, r.admitter, checkpoint, app, skipRelease)
	if err != nil {
		return err
	}
	otherMilestones := make(map[int]bool)
	for _, other := range releases {
		if other.Key != rec.Key && other.Milestone != 0 {
			otherMilestones[other.Milestone] = true
		}
	}
	holds, err := decisions.ListHolds(ctx, r.store)
	if err != nil {
		return err
	}
	held := make(map[int]bool)
	for _, hold := range holds {
		if hold.Active() {
			held[hold.Number] = true
		}
	}
	attempts, err := r.store.Attempts(ctx)
	if err != nil {
		return err
	}
	attempted := make(map[string]bool)
	for _, attempt := range attempts {
		attempted[attempt.WorkItem] = true
	}
	openBranches := make(map[string]bool)
	for _, pr := range r.cache.OpenPRs() {
		if !pr.IsCrossRepository {
			openBranches[pr.HeadRef] = true
		}
	}

	mustKeep := make(map[int]bool)
	appPlaced := make(map[int]bool)
	started := make(map[int]bool)
	for i, issue := range view.Issues {
		n := issue.Number
		started[n] = attempted[controlplane.IssueKey(n).ID] || openBranches[r.branch(n)]
		var placed placement
		if issue.Milestone == rec.Milestone {
			placed, err = r.milestonePlacement(ctx, n, app, cfg.Scope.Milestone)
			if err != nil {
				return err
			}
			appPlaced[n] = placed == byApp
		}
		if view.Selected[n] && !issue.Held && !held[n] && !otherMilestones[issue.Milestone] {
			view.Order.Open[i].Ready = true
			view.Order.Open[i].Started = started[n]
			mustKeep[n] = issue.TopPriority || placed == byMaintainer
		}
	}
	// The rank ignores current milestone membership so that a partial apply
	// does not reorder the remaining work on the next pass.
	ranked := controlplane.WorkOrder(view.Order)
	rank := make([]int, len(ranked))
	for i, issue := range ranked {
		rank[i] = issue.Number
	}
	plan := completePlan(rank, rank, mustKeep, view.Order.BlockedBy, cfg.Release.Size)
	milestones := make(map[int]int, len(view.Issues))
	for _, issue := range view.Issues {
		milestones[issue.Number] = issue.Milestone
	}

	planned := make(map[int]bool, len(plan))
	for _, n := range plan {
		planned[n] = true
		if milestones[n] != rec.Milestone {
			ok, err := r.updateMilestone(ctx, n, milestones[n], rec.Milestone, nil)
			if err != nil || !ok {
				return err
			}
		}
	}
	for _, issue := range view.Issues {
		n := issue.Number
		if !appPlaced[n] || planned[n] || started[n] {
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
		placed, err := r.milestonePlacement(ctx, n, app, cfg.Scope.Milestone)
		if err != nil || placed != byApp {
			r.cache.InvalidateIssue(n)
			return err
		}
		ok, err := r.updateMilestone(ctx, n, rec.Milestone, 0, func(fresh github.Issue) bool {
			return skipRelease(fresh) || skipControl(fresh)
		})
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

var versionMilestone = regexp.MustCompile(`^v[0-9]{4}\.([1-9]|1[0-2])\.(0|[1-9][0-9]*)$`)

func (r reconciler) milestonePlacement(ctx context.Context, n int, app int64, scopeMilestone string) (placement, error) {
	events, err := r.client.IssueTimeline(ctx, n)
	if err != nil {
		return unknownPlacement, fmt.Errorf("read milestone history of issue #%d: %w", n, err)
	}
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
			if event.Event == "milestoned" && (event.Milestone.Title == scopeMilestone || versionMilestone.MatchString(event.Milestone.Title)) {
				return byMaintainer, nil
			}
			break
		}
	}
	return byApp, nil
}

// updateMilestone compares the live state to the plan's snapshot. A changed
// issue or a write with a lost response forces the next pass to read it again.
func (r reconciler) updateMilestone(ctx context.Context, n, previous, desired int, skip func(github.Issue) bool) (bool, error) {
	fresh, err := r.cache.RefreshIssue(ctx, n)
	if errors.Is(err, github.ErrNotFound) {
		r.cache.InvalidateIssue(n)
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("refresh issue #%d before changing its milestone: %w", n, err)
	}
	if fresh.State != "OPEN" || fresh.Milestone.Number != previous {
		r.cache.InvalidateIssue(n)
		return false, nil
	}
	if skip != nil && skip(fresh) {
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
