package release

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/selection"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/target"
)

type candidates struct {
	view             selection.View
	snapshots        map[int]github.Issue
	ranked           []controlplane.Ranked
	rank             []int
	app              int64
	mustKeep         map[int]bool
	appPlaced        map[int]bool
	maintainerPlaced map[int]bool
	started          map[int]bool
	skip             func(github.Issue) bool
}

type candidateSource func(context.Context, int) (github.Issue, error)

func (read candidateSource) Issue(ctx context.Context, n int) (github.Issue, error) {
	return read(ctx, n)
}

func (r reconciler) deriveCandidates(ctx context.Context, cfg target.Config, rec *storedRelease, releaseIssue github.Issue, freshTimeline bool, liveIssues map[int]bool) (candidates, error) {
	app, err := r.client.AppAccountID(ctx)
	if err != nil {
		return candidates{}, err
	}
	checkpoint, err := control.Read(ctx, r.store)
	if err != nil {
		return candidates{}, err
	}
	releases, err := listReleases(ctx, r.store)
	if err != nil {
		return candidates{}, err
	}
	skipRelease := issueSkipper(releases, app)
	skipControl := func(issue github.Issue) bool { return control.SkipsIssue(checkpoint, issue, app) }
	open := r.cache.OpenIssues()
	for _, n := range slices.Sorted(maps.Keys(liveIssues)) {
		if !slices.ContainsFunc(open, func(issue github.Issue) bool { return issue.Number == n }) {
			open = append(open, github.Issue{Number: n})
		}
	}
	snapshots := make(map[int]github.Issue, len(open))
	source := candidateSource(func(ctx context.Context, n int) (github.Issue, error) {
		read := r.cache.Issue
		if liveIssues[n] {
			read = r.cache.RefreshIssue
		}
		issue, err := read(ctx, n)
		if err == nil && issue.State == "OPEN" {
			snapshots[n] = issue
		}
		return issue, err
	})
	view, err := selection.Collect(ctx, cfg, r.store.Identity().Repository, open, source, r.admitter, checkpoint, app, skipRelease)
	if err != nil {
		return candidates{}, err
	}
	otherMilestones := make(map[int]bool)
	for _, other := range releases {
		if other.Key != rec.Key && other.Milestone != 0 {
			otherMilestones[other.Milestone] = true
		}
	}
	holds, err := decisions.ListHolds(ctx, r.store)
	if err != nil {
		return candidates{}, err
	}
	held := make(map[int]bool)
	for _, hold := range holds {
		if hold.Active() {
			held[hold.Number] = true
		}
	}
	attempts, err := r.store.Attempts(ctx)
	if err != nil {
		return candidates{}, err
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

	result := candidates{
		view: view, snapshots: snapshots, app: app,
		mustKeep: make(map[int]bool), appPlaced: make(map[int]bool),
		maintainerPlaced: make(map[int]bool), started: make(map[int]bool),
		skip: func(issue github.Issue) bool { return skipRelease(issue) || skipControl(issue) },
	}
	for i, issue := range view.Issues {
		n := issue.Number
		result.started[n] = attempted[controlplane.IssueKey(n).ID] || openBranches[r.branch(n)]
		ready := view.Selected[n] && !issue.Held && !held[n] && !otherMilestones[issue.Milestone]
		inMilestone := issue.Milestone == rec.Milestone
		if !ready && !inMilestone || result.skip(snapshots[n]) {
			continue
		}
		snapshot := snapshots[n]
		// An older issue outside the milestone cannot have been removed during
		// this release if GitHub says it has not been updated since it opened.
		older := !snapshot.UpdatedAt.IsZero() && snapshot.UpdatedAt.Before(releaseIssue.CreatedAt)
		if inMilestone || !older {
			events, err := r.milestoneTimeline(ctx, snapshot, freshTimeline)
			if err != nil {
				return candidates{}, err
			}
			if inMilestone {
				placed, err := r.milestonePlacement(ctx, events, app, cfg.Scope.Milestone)
				if err != nil {
					return candidates{}, err
				}
				result.appPlaced[n] = placed == byApp
				result.maintainerPlaced[n] = placed == byMaintainer
			}
			if ready {
				removed, err := r.takenOut(ctx, events, app, cfg.Scope.Milestone, releaseIssue.CreatedAt)
				if err != nil {
					return candidates{}, err
				}
				ready = !removed
			}
		}
		if ready {
			view.Order.Open[i].Ready = true
			view.Order.Open[i].Started = result.started[n]
			if issue.TopPriority || result.maintainerPlaced[n] {
				result.mustKeep[n] = true
			}
		}
	}
	// Ignore milestone membership to keep rank stable during partial application.
	result.ranked = controlplane.WorkOrder(view.Order)
	result.rank = make([]int, len(result.ranked))
	for i, issue := range result.ranked {
		result.rank[i] = issue.Number
	}
	return result, nil
}

func (r reconciler) applyPlan(ctx context.Context, cfg target.Config, rec *storedRelease, releaseIssue github.Issue, proposal *plannerResult, liveIssues map[int]bool) error {
	c, err := r.deriveCandidates(ctx, cfg, rec, releaseIssue, true, liveIssues)
	if err != nil {
		return err
	}
	order := c.rank
	var summary *field.Prose
	if proposal != nil {
		order = make([]int, 0, len(proposal.order))
		for _, n := range proposal.order {
			if slices.Contains(c.rank, n) {
				order = append(order, n)
			}
		}
		summary = &proposal.summary
	}
	plan := completePlan(order, c.rank, c.mustKeep, c.view.Order.BlockedBy, cfg.Release.Size)
	planned := make(map[int]bool, len(plan))
	for _, n := range plan {
		planned[n] = true
		ok, err := r.updateMilestone(ctx, n, c.snapshots[n].Milestone.Number, rec.Milestone, nil)
		if err != nil || !ok {
			return err
		}
	}
	for _, issue := range c.view.Issues {
		n := issue.Number
		if !c.appPlaced[n] || planned[n] || c.started[n] {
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
		events, err := r.milestoneTimeline(ctx, c.snapshots[n], true)
		if err != nil {
			return err
		}
		placed, err := r.milestonePlacement(ctx, events, c.app, cfg.Scope.Milestone)
		if err != nil || placed != byApp {
			r.cache.InvalidateIssue(n)
			return err
		}
		ok, err := r.updateMilestone(ctx, n, rec.Milestone, 0, c.skip)
		if err != nil || !ok {
			return err
		}
	}
	return r.recordPlan(ctx, rec, plan, summary)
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

type timelineSnapshot struct {
	updated time.Time
	events  []github.IssueEvent
}

func (r reconciler) milestoneTimeline(ctx context.Context, issue github.Issue, fresh bool) ([]github.IssueEvent, error) {
	if cached, ok := r.timelines[issue.Number]; !fresh && ok && cached.updated.Equal(issue.UpdatedAt) {
		return cached.events, nil
	}
	events, err := r.client.IssueTimeline(ctx, issue.Number)
	if err != nil {
		return nil, fmt.Errorf("read milestone history of issue #%d: %w", issue.Number, err)
	}
	if !fresh && !issue.UpdatedAt.IsZero() {
		r.timelines[issue.Number] = timelineSnapshot{updated: issue.UpdatedAt, events: events}
	}
	return events, nil
}

func (r reconciler) takenOut(ctx context.Context, events []github.IssueEvent, app int64, title string, opened time.Time) (bool, error) {
	for _, event := range slices.Backward(events) {
		if event.Actor.ID == app || event.CreatedAt.Before(opened) || event.Milestone.Title != title ||
			(event.Event != "milestoned" && event.Event != "demilestoned") {
			continue
		}
		trusted, err := r.admitter.TrustedAccount(ctx, event.Actor.ID)
		if err != nil || trusted {
			return event.Event == "demilestoned" && trusted, err
		}
	}
	return false, nil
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
	if previous == desired || skip != nil && skip(fresh) {
		return true, nil
	}
	err = r.client.SetIssueMilestone(ctx, n, desired)
	r.cache.InvalidateIssue(n)
	if err != nil {
		return false, fmt.Errorf("set milestone of issue #%d: %w", n, err)
	}
	return true, nil
}

func (r reconciler) recordPlan(ctx context.Context, rec *storedRelease, plan []int, summary *field.Prose) error {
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
	if summary != nil {
		fmt.Fprintf(&body, "## Summary\n\n%s\n\n", summary.Markdown())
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
	// The next pass sees the recorded round and checks for new direction.
	// The expected revision fences a concurrent change to the release row.
	rec.Plan = plan
	rec.Planned = rec.Round
	return rec.save(ctx, r.store, Working, "release plan applied")
}
