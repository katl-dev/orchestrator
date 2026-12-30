package control

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func (s *Kindling) resyncLoop(ctx, jobs context.Context) {
	t := time.NewTicker(s.config().PollInterval.Duration)
	defer t.Stop()
	head := time.NewTicker(headInterval)
	defer head.Stop()
	for {
		// Before the resync, so that the issue it files is queued by it.
		if err := s.watchDefaultBranch(ctx); err != nil && ctx.Err() == nil {
			s.log.Error("watch the default branch", "err", err)
		}
		s.resync(ctx)
		if ctx.Err() == nil {
			s.startSpreadWindow(jobs)
		}
	wait:
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				break wait
			case <-head.C:
				if s.defaultBranchMoved(ctx) {
					break wait
				}
			}
		}
		t.Reset(s.config().PollInterval.Duration)
	}
}

// headInterval is how often the default branch's head is read between
// resyncs. The read is conditional, so an unchanged head costs no rate limit.
const headInterval = 15 * time.Second

// defaultBranchMoved reports whether the default branch's head differs from
// the one the last pass read: a pull request has landed, whoever merged it, so
// the resync that queues its issue need not wait for the poll. A failed read
// reports no move, and the poll still comes.
func (s *Kindling) defaultBranchMoved(ctx context.Context) bool {
	sha, err := s.gh.Head(ctx, s.defaultBranch)
	if err != nil {
		return false
	}
	moved := s.mainSeen != "" && sha != s.mainSeen
	s.mainSeen = sha
	return moved
}

// resync queues every selected issue. The queue deduplicates, so a resync
// during a burst of job completions adds no work.
func (s *Kindling) resync(ctx context.Context) {
	// Keep poll, triage and manual refreshes in graph-read order so eviction
	// cannot use an older graph after a newer one has been published.
	s.resyncMu.Lock()
	defer s.resyncMu.Unlock()
	if ctx.Err() != nil {
		return
	}

	s.ingest(ctx)
	// Pair the graph with the saved split ancestry. Otherwise a group can
	// attach and clear its checkpoint between the graph read and the store read.
	var issues []github.Issue
	var blockersOf map[int][]github.Issue
	var err error
	splitParents, splitErr := s.filer.ReadWithSplits(func() {
		issues, blockersOf, err = s.gh.OpenIssueGraph(ctx, nil)
	})
	if err != nil && ctx.Err() != nil {
		return // interrupted by the drain or the hard stop
	}
	if err != nil {
		s.log.Error("list issues", "err", err)
		return
	}
	if err := s.checkBuild(ctx); err != nil {
		s.log.Warn("check running build", "err", err)
	}
	prs, err := s.gh.OpenPRs(ctx)
	if err != nil {
		s.log.Error("list pull requests", "err", err)
		return
	}
	closedPRs, err := s.gh.RecentClosedPRs(ctx)
	if err != nil {
		s.log.Error("list recent closed pull requests", "err", err)
	}
	openPR := openPRByIssue(prs, s.gh.Repo)
	withPR := make(map[int]bool, len(openPR))
	for n := range openPR {
		withPR[n] = true
	}
	if err := s.keepEpics(ctx, withPR); err != nil {
		s.log.Error("keep epics", "err", err)
	}

	if splitErr != nil {
		s.log.Error("read pending epic split ancestry", "err", splitErr)
		return
	}
	lineages := map[int]issue.Ancestor{}
	for _, i := range issues {
		lineages[i.Number] = issue.Ancestor{Issue: i, Blockers: blockersOf[i.Number]}
	}
	blockedBy := map[int][]int{}
	ancestorsOf := map[int][]issue.Ancestor{}
	inherited := map[int]bool{}
	unreadableLineage := map[int]bool{}
	for _, i := range issues {
		n := i.Number
		ancestors, err := s.lineageWithSplits(ctx, i.Parent, lineages, splitParents)
		if err != nil {
			s.log.Error("read parents", "issue", n, "err", err)
			unreadableLineage[n] = true
		}
		ancestorsOf[n] = ancestors
		blockers := slices.Clone(blockersOf[n])
		for _, a := range ancestors {
			for _, b := range a.Blockers {
				if !slices.ContainsFunc(blockers, func(o github.Issue) bool { return o.ID == b.ID }) {
					blockers = append(blockers, b)
					inherited[n] = true
				}
			}
		}
		blockersOf[n] = blockers
		for _, b := range blockers {
			// An external blocker can share a number with a local issue.
			if local, ok := lineages[b.Number]; ok && local.Issue.ID == b.ID && local.Issue.State == "open" {
				blockedBy[n] = append(blockedBy[n], b.Number)
			}
		}
	}

	epicOf := map[int]int{}
	for n, ancestors := range ancestorsOf {
		for _, a := range ancestors {
			if issue.IsEpic(a.Issue) && s.Selects(a.Issue) {
				epicOf[n] = a.Issue.Number
				break
			}
		}
	}

	heldHomes := map[int]bool{}
	open := make(map[int]bool, len(issues))
	for _, i := range issues {
		open[i.Number] = true
		if i.HasLabel(issue.LabelActionNeeded) {
			heldHomes[i.Number] = true
		}
	}
	beforeRetirement, err := s.store.Membership()
	if err != nil {
		s.log.Error("read membership before retiring refused filings", "err", err)
		return
	}
	protected := maps.Clone(open)
	pendingHomes := map[int]bool{}
	checkedHomes := map[int]bool{} // whether the observation was conclusive
	for n := range beforeRetirement.RefusedHomes {
		if open[n] || heldHomes[n] {
			continue
		}
		o, err := s.observe(ctx, n)
		checkedHomes[n] = err == nil || github.IsNotFound(err)
		switch {
		case github.IsNotFound(err):
			continue
		case err != nil:
			s.log.Error("observe refused filing home", "issue", n, "err", err)
			// An unreadable home may still be held. Keep its drafts this pass.
			heldHomes[n] = true
		// The graph may predate this observation. A home that reopened
		// in between is live and keeps its filing state.
		case o.Issue.State == "open" || o.unfinishedFiling():
			protected[n] = true
			pendingHomes[n] = true
		}
	}
	// Retirement also checks the ledger where release can still be recorded.
	if err := s.store.RetireRefusedFilings(heldHomes, protected); err != nil {
		s.log.Error("retire refused filings", "err", err)
		return
	}
	membership, err := s.store.Membership()
	if err != nil {
		s.log.Error("read membership state", "err", err)
		return
	}
	selected := map[int]bool{}
	var chosen []github.Issue
	pick := func(i github.Issue) {
		if !selected[i.Number] && !unreadableLineage[i.Number] && s.Selects(i) && !s.unverifiedDraft(i, membership) {
			selected[i.Number] = true
			chosen = append(chosen, i)
		}
	}
	for _, i := range issues {
		_, joined := membership.Joined[i.Number]
		// An unfinished filing can have installed a blocker on its own
		// home. Resume that operation even if ordinary work would wait.
		if s.selectsIndependently(i) || joined && issue.IsEpic(i) || membership.Homes[i.Number] {
			pick(i)
		}
	}
	// Designs, spikes and parents that block selected work join the selection. Open
	// ancestors join so they can report their sub-issues and close.
	for k := 0; k < len(chosen); k++ {
		i := chosen[k]
		for _, n := range blockedBy[i.Number] {
			b := lineages[n].Issue
			if b.HasLabel(s.config().Issues.DesignLabel) || b.HasLabel(s.config().Issues.SpikeLabel) || issue.IsParent(b) {
				pick(b)
			}
		}
		for _, a := range ancestorsOf[i.Number] {
			pick(a.Issue)
		}
	}

	var joined []int
	for _, i := range chosen {
		if issue.IsParent(i) {
			joined = append(joined, i.Number)
		}
	}
	if err := s.store.JoinEpics(joined); err != nil {
		s.log.Error("record joined epics", "err", err)
		return
	}

	localByNumber := make(map[int]github.Issue, len(issues))
	for _, i := range issues {
		localByNumber[i.Number] = lineages[i.Number].Issue
	}
	// Recovery revisits merged pull requests whose issues may have closed
	// early. Only a completion for the PR and a settled display end recovery.
	var recovery []int
	// landed holds the open issues whose pull request has merged. Their drafts
	// and closing are due, and the merge does not move the issue's fingerprint.
	landed := map[int]bool{}
	for _, pr := range closedPRs {
		n, ok := issue.PRIssue(pr, s.gh.Repo)
		if !pr.Merged || !ok {
			continue
		}
		doc, err := s.store.Load(n)
		if err != nil {
			s.log.Error("read issue state", "issue", n, "err", err)
			continue
		}
		completed := doc.Ledger.CompletedPR(pr.Number)
		if _, open := localByNumber[n]; open {
			landed[n] = landed[n] || !completed
			continue
		}
		if completed && doc.Completing == nil && (doc.Closing == nil || !doc.Closing.Pending) {
			continue
		}
		recovery = append(recovery, n)
	}
	live := make(map[int]bool, len(localByNumber))
	for n := range localByNumber {
		live[n] = true
	}
	// Read joined epics that disappeared from the open graph to confirm
	// closure, whether it was manual or its response was lost.
	for n := range membership.Joined {
		live[n] = true
		if _, open := localByNumber[n]; !open && !slices.Contains(recovery, n) {
			recovery = append(recovery, n)
		}
	}

	// A close can land without a response, and work can be suspended when
	// an issue closes. Neither needs a PR to be recovered.
	interrupted, err := s.store.InterruptedIssues(ctx)
	releaseComplete := err == nil
	if err != nil {
		s.log.Error("list interrupted issues", "err", err)
	}
	for _, n := range interrupted {
		live[n] = true
		if _, open := localByNumber[n]; !open && !slices.Contains(recovery, n) {
			recovery = append(recovery, n)
		}
	}

	// A home outside the sets above stays live while its own observation
	// shows unfinished filing, even off the recent PR page.
	for n := range membership.Homes {
		if live[n] {
			continue
		}
		if complete, checked := checkedHomes[n]; checked {
			releaseComplete = releaseComplete && complete
			continue
		}
		o, err := s.observe(ctx, n)
		if github.IsNotFound(err) {
			continue
		}
		if err != nil {
			s.log.Error("observe filing home", "issue", n, "err", err)
			releaseComplete = false
			continue
		}
		// The graph may predate this observation if the home reopened
		// after the listing.
		if o.Issue.State == "open" || o.unfinishedFiling() {
			pendingHomes[n] = true
		}
	}
	for n := range pendingHomes {
		live[n] = true
		if !slices.Contains(recovery, n) {
			recovery = append(recovery, n)
		}
	}
	// Only release from a complete observation of filing homes. The next
	// resync retires the refused draft identities.
	if releaseComplete {
		err := s.filer.ReleaseAbandoned(live)
		if err != nil {
			s.log.Error("release abandoned filings", "err", err)
		}
	}

	s.mu.Lock()
	running := make(map[int]bool, len(s.running))
	for n := range s.running {
		running[n] = true
	}
	s.mu.Unlock()
	report := s.stallsOf(chosen, localByNumber, blockersOf, selected, openPR, running)

	ready := map[int]bool{}
	subIssuesOf := map[int][]github.Issue{} // read once per resync
	started := maps.Clone(withPR)
	capCandidates := map[int]int{}
	for _, i := range chosen {
		n := i.Number
		doc, err := s.store.Load(n)
		if err != nil {
			s.log.Error("read issue state", "issue", n, "err", err)
		}
		if pr := openPR[n]; !issue.Held(i, pr) && !doc.Ledger.Raised() {
			if pr != nil {
				capCandidates[n] = pr.Number
			} else if err == nil {
				last := doc.Ledger.LastAuthor(s.issueAuthor(i))
				if continuesImplementation(doc.Suspended) || doc.Push != nil || (last != nil && last.Outcome == ledger.OutcomeDone && last.Head != "") {
					capCandidates[n] = 0
				}
			}
		}
		if doc.Suspended != nil {
			started[n] = true
		}
		if err == nil && !membership.Homes[n] && idleUntilUnblocked(i, withPR[n], inherited[n]) &&
			doc.Push == nil && doc.Completing == nil && !doc.Ledger.Raised() && !doc.Ledger.Escalated() {
			// A dependency write may have landed before the stop was settled.
			// Reconcile it to finish any remaining links and record the wait.
			o := observed{Snapshot: issue.Snapshot{Issue: i, Ledger: doc.Ledger.WithoutSpentDiagnosis()}, blockedBy: blockedBy[n]}
			if stop := o.ReleasedPrerequisite(); stop != nil {
				for _, b := range stop.Need.NamedIssues(n) {
					if _, open := localByNumber[b]; open {
						o.NamedOpen = append(o.NamedOpen, b)
					}
				}
			}
			if o.prerequisiteToLink(s.config().Limits) != nil {
				ready[n] = true
				continue
			}
			blockers := blockersOf[n]
			if s.setBlocked(i, blockers, s.unworkedSubIssues(ctx, blockers, subIssuesOf, selected), report.reasons) {
				// This wait takes no reconcile pass. Use the same stage as
				// a blocked reconcile for its board display.
				if st, ok := boardStatus(prStage(o, action{kind: actWait})); ok {
					s.showIssueStatus(ctx, n, st)
				}
			} else if s.config().IssueStatus.Enabled() {
				// The job is still running; let reconcile repair its display.
				ready[n] = true
			}
			continue
		}
		ready[n] = true
	}
	edges := withSubIssueEdges(blockedBy, issues, func(n int) bool {
		p, ok := lineages[n]
		return ok && p.Issue.State == "open" && issue.IsParent(p.Issue)
	})
	keys := rankKeys(issues, selected, started, edges)
	var graph *waitGraph
	if len(unreadableLineage) == 0 {
		graph = newWaitGraph(issues, edges, blockersOf)
	}
	if ctx.Err() != nil {
		return
	}
	var readyIssues []github.Issue
	for _, i := range chosen {
		if ready[i.Number] {
			readyIssues = append(readyIssues, i)
		}
	}
	s.mu.Lock()
	s.ranks = s.ranks.next(keys)
	s.selected = selected
	s.listedPRs = openPR
	s.epicOf = epicOf
	if graph != nil {
		s.recordStalls(report)
		s.waitGraph = graph
	}
	// Publish the graph before reporting first sync, and record what to
	// await before queuing any of it.
	first := s.awaitFirstSyncLocked(readyIssues)
	maps.DeleteFunc(s.lane, func(n int, entry laneEntry) bool {
		if entry.pr == 0 && s.running[n] != nil {
			return false
		}
		return !selected[n] || (!withPR[n] && !ready[n])
	})
	// Count listed pull requests and recover places for unfinished delivery
	// before queuing any issue. The issue's pass corrects the count, and an
	// entry it already recorded takes precedence.
	for n, pr := range capCandidates {
		if _, known := s.lane[n]; known {
			continue
		}
		// A running first implementation already claimed its place at launch.
		if _, seen := s.seen[n]; pr == 0 && (seen || !ready[n] || s.running[n] != nil) {
			continue
		}
		s.setLaneLocked(n, laneEntry{pr: pr, owned: true})
	}
	maps.DeleteFunc(s.awaitingBuild, func(n int, _ bool) bool { return !selected[n] })
	maps.DeleteFunc(s.readyImplementations, func(n int, _ bool) bool { return !ready[n] || !selected[n] })
	maps.DeleteFunc(s.heldPlans, func(n int, _ priority) bool { return !ready[n] || !selected[n] })
	sweep := time.Since(s.swept) >= sweepInterval
	if sweep {
		s.swept = time.Now()
	}
	s.listed = map[int]string{}
	mayWait := map[int]bool{}
	var queue []int
	for n := range ready {
		i := lineages[n].Issue
		pr := openPR[n]
		// A design or a spike starts no job while it has an open blocker.
		blockedEarly := (i.HasLabel(s.config().Issues.DesignLabel) || i.HasLabel(s.config().Issues.SpikeLabel)) && len(blockersOf[n]) > 0
		mayWait[n] = !issue.Held(i, pr) && !blockedEarly
		_, hasPlace := s.lane[n]
		_, planHeld := s.heldPlans[n]
		s.listed[n] = fingerprint(i, blockersOf[n], pr)
		if sweep || ((withPR[n] || issue.IsParent(i)) && !issue.Held(i, pr)) || landed[n] || membership.Homes[n] ||
			(hasPlace && pr == nil && s.running[n] == nil) ||
			(s.config().IssueStatus.Enabled() && s.running[n] != nil) || s.capped[n] || planHeld || s.seen[n] != s.listed[n] {
			queue = append(queue, n)
		}
	}
	// An admitted issue's open PR can join its recorded hold or mirror
	// labels after selection changes, without granting delivery work.
	for n, pr := range openPR {
		if i, open := localByNumber[n]; open && !selected[n] && s.Selects(i) &&
			(!i.HasLabel(issue.LabelActionNeeded) || pr.HasLabel(issue.LabelActionNeeded)) && !s.unverifiedDraft(i, membership) {
			queue = append(queue, n)
		}
	}
	for _, n := range recovery {
		selected[n] = true
		queue = append(queue, n)
	}
	// A refused filing can outlive selection of its home and the open PR
	// pass above. Queue a release-only pass if the issue label is gone.
	for n := range membership.RefusedHomes {
		if i, open := localByNumber[n]; open && openPR[n] == nil && !selected[n] && s.Selects(i) &&
			!i.HasLabel(issue.LabelActionNeeded) && !s.unverifiedDraft(i, membership) {
			queue = append(queue, n)
		}
	}
	// An open epic can lose admission while a close claim is outstanding.
	// Reconcile the claim even if selection now excludes it.
	for n, claimed := range membership.Joined {
		if claimed {
			queue = append(queue, n)
		}
	}
	s.sched.Publish(sched.Listing{Order: s.ranks, Selected: selected, MayWait: mayWait, Queue: queue, First: first})
	s.mu.Unlock()

	s.finishUnselected(selected)
	if len(ready) == 0 && s.sched.Snapshot().Idle() {
		s.logIfIdle()
	}
}

// sweepInterval bounds how long a ready issue goes unreconciled when nothing
// the resync reads of it changed. Its next step can still change without that:
// a wait that ends with time, or a change GitHub records elsewhere.
const sweepInterval = 15 * time.Minute

// fingerprint is what the resync reads of an issue that its next step can
// depend on: GitHub's update time, which moves on any change to the issue,
// a comment included, and its open blockers, whose closing does not move it.
// For a held issue the next step can also depend on its open pull request.
func fingerprint(i github.Issue, blockers []github.Issue, pr *github.PR) string {
	ids := make([]int64, 0, len(blockers))
	for _, b := range blockers {
		ids = append(ids, b.ID)
	}
	slices.Sort(ids)
	fp := fmt.Sprint(i.UpdatedAt.UnixNano(), ids)
	if pr == nil {
		return fp
	}
	labels := make([]string, 0, len(pr.Labels))
	for _, label := range pr.Labels {
		labels = append(labels, label.Name)
	}
	slices.Sort(labels)
	return fp + fmt.Sprintf(" %d %q %q", pr.Number, pr.Head.SHA, labels)
}

// reconcileListed reconciles issue n and, when that succeeds without finding
// a running job, records the fingerprint the resync had listed before it
// began, so a later resync can skip n until something changes. Unheld parents
// and unheld issues with an open pull request get a pass each poll. The sweep
// also reconciles held issues. A failed reconcile must be retried on the next
// resync.
func (s *Kindling) reconcileListed(ctx context.Context, n int) error {
	s.mu.Lock()
	fp, listed := s.listed[n]
	// A pass that finds a running job can only repair the display. Leave the
	// fingerprint unrecorded so a poll after the job ends can retry the issue.
	if s.running[n] != nil {
		listed = false
	}
	s.mu.Unlock()
	if err := s.reconcile(ctx, n); err != nil {
		// A sweep may have queued a fingerprint that already succeeded.
		s.mu.Lock()
		delete(s.seen, n)
		s.mu.Unlock()
		return err
	}
	if listed {
		s.mu.Lock()
		s.seen[n] = fp
		s.mu.Unlock()
	}
	return nil
}

// awaitFirstSyncLocked records the issues the first resync is about to queue,
// so status can say when kindling has looked at each of them once. It returns
// them, and nothing on a later resync. The caller holds mu.
func (s *Kindling) awaitFirstSyncLocked(ready []github.Issue) map[int]bool {
	if s.awaiting != nil {
		return nil
	}
	s.awaiting = map[int]bool{}
	for _, i := range ready {
		s.awaiting[i.Number] = true
	}
	s.synced = len(s.awaiting) == 0
	return s.awaiting
}

// reconciled notes that issue n has been reconciled once since start.
func (s *Kindling) reconciled(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.synced || s.awaiting == nil {
		return
	}
	delete(s.awaiting, n)
	s.synced = len(s.awaiting) == 0
	if s.synced {
		s.requeuePlansLocked()
	}
}

// idleUntilUnblocked reports whether an issue cannot move until a blocker
// closes, which the issue list already says, so reconciling it would read
// GitHub only to wait again. An issue with a pull request is always
// reconciled so it can take steps that do not need agent admission.
// A held issue is reconciled too, so that its hold is recorded.
// inherited says an open epic above the issue has a blocker that holds it,
// which its own count does not show. A parent (an epic with a sub-issue) is
// always reconciled, because its status and its closing are derived from its
// sub-issues and not from its blockers; any other issue with sub-issues idles
// on its blockers like one without. A split
// marker schedules recovery until the ledger records completion or refusal.
func idleUntilUnblocked(i github.Issue, hasPR, inherited bool) bool {
	blocked := i.Dependencies.BlockedBy > 0 || inherited
	return blocked && !strings.Contains(i.Body, issue.MarkerPrefix(issue.KindSplit)) && !strings.Contains(i.Body, issue.MarkerPrefix(issue.KindClosingPending)) && !issue.IsParent(i) && !hasPR && !i.HasLabel(issue.LabelActionNeeded)
}

// lineage returns the open epics above an issue whose parent is n, nearest
// first, with their open blockers; n is 0 for an issue with no parent. The walk
// follows parent links through every issue, open or closed, epic or not, but
// only an open epic is returned, so only its blockers hold the issue. memo
// holds the issues already read, by number, and gains those this walk reads; a
// nil memo starts empty. The walk stops at an issue it has seen.
func (s *Kindling) lineage(ctx context.Context, n int, memo map[int]issue.Ancestor) ([]issue.Ancestor, error) {
	parents, err := filing.SplitParents(s.store)
	if err != nil {
		return nil, err
	}
	return s.lineageWithSplits(ctx, n, memo, parents)
}

func (s *Kindling) lineageWithSplits(ctx context.Context, n int, memo map[int]issue.Ancestor, splitParents map[int]int) ([]issue.Ancestor, error) {
	if memo == nil {
		memo = map[int]issue.Ancestor{}
	}
	var found []issue.Ancestor
	seen := map[int]bool{}
	next := []int{n}
	for len(next) > 0 {
		n, next = next[0], next[1:]
		if n == 0 || seen[n] {
			continue
		}
		seen[n] = true
		a, ok := memo[n]
		if !ok {
			i, blockers, err := s.gh.IssueGraph(ctx, n)
			if err != nil {
				return nil, err
			}
			a = issue.Ancestor{Issue: i, Blockers: blockers}
			memo[n] = a
		}
		if a.Issue.State == "open" && issue.IsEpic(a.Issue) {
			found = append(found, a)
		}
		if original := splitParents[n]; original != 0 && original != a.Issue.Parent {
			// A conflicting manual parent must not hide either ancestry.
			next = append(next, original)
		}
		next = append(next, a.Issue.Parent)
	}
	return found, nil
}

// withSubIssueEdges adds to blockedBy, for each issue whose parent is one (as
// parent reports), that the parent waits on it. What waits on a parent then
// counts as waiting on its open sub-issues, so they rank by it. An issue that
// is not a parent does not wait on its sub-issues. blockedBy is not modified.
func withSubIssueEdges(blockedBy map[int][]int, issues []github.Issue, parent func(n int) bool) map[int][]int {
	edges := maps.Clone(blockedBy)
	for _, i := range issues {
		if i.Parent != 0 && parent(i.Parent) {
			edges[i.Parent] = append(slices.Clone(edges[i.Parent]), i.Number)
		}
	}
	return edges
}

// unworkedSubIssues maps each parent among blockers to its open sub-issues that
// kindling will never work, which is what keeps the parent from closing. cache
// holds the sub-issues already read, by parent.
func (s *Kindling) unworkedSubIssues(ctx context.Context, blockers []github.Issue, cache map[int][]github.Issue, selected map[int]bool) map[int][]github.Issue {
	unworked := map[int][]github.Issue{}
	for _, b := range blockers {
		if !issue.IsParent(b) {
			continue
		}
		subs, ok := cache[b.Number]
		if !ok {
			var err error
			if subs, err = s.gh.SubIssues(ctx, b.Number); err != nil {
				s.log.Error("list sub-issues", "issue", b.Number, "err", err)
				continue
			}
			cache[b.Number] = subs
		}
		unworked[b.Number] = slices.DeleteFunc(slices.Clone(subs), func(sub github.Issue) bool {
			return sub.State != "open" || issue.IsParent(sub) || selected[sub.Number]
		})
	}
	return unworked
}

// blockedReason says what an issue waits on: its blockers, and for a blocker
// that is a parent, the open sub-issues that kindling will never work.
func blockedReason(i github.Issue, blockers []github.Issue, unworked map[int][]github.Issue, reasons map[int64]string) string {
	if len(blockers) == 0 {
		return fmt.Sprintf("blocked by %d open issues", i.Dependencies.BlockedBy)
	}
	names := make([]string, len(blockers))
	for k, b := range blockers {
		names[k] = fmt.Sprintf("#%d (%s)", b.Number, b.Title)
		if reason := reasons[b.ID]; reason != "" {
			names[k] += ", not worked: " + reason
		}
		if subs := unworked[b.Number]; len(subs) > 0 {
			held := make([]string, len(subs))
			for j, sub := range subs {
				held[j] = fmt.Sprintf("#%d (%s)", sub.Number, sub.Title)
			}
			names[k] += ", which waits on " + strings.Join(held, ", ") + ", not worked by kindling"
		}
	}
	return "blocked by " + strings.Join(names, ", ")
}

// finishUnselected marks every issue kindling no longer works on as finished,
// such as one its merge closed, which is never reconciled again, so that the
// idle log stops reporting its last step. Its status stays, so its spend still
// counts. An issue with a job in flight keeps its step until the job ends.
func (s *Kindling) finishUnselected(selected map[int]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for n, st := range s.status {
		if !selected[n] && s.running[n] == nil && (st.Action != actNone.String() || st.Reason == reasonActionNeeded) {
			st.Action, st.Reason, st.Updated = actNone.String(), "no longer open and selected", time.Now()
			st.Started, st.PR, st.BlockedBy = false, 0, nil
			s.status[n] = st
		}
	}
}

func (s *Kindling) setBlocked(i github.Issue, blockers []github.Issue, unworked map[int][]github.Issue, reasons map[int64]string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[i.Number] != nil {
		return false
	}
	reason := blockedReason(i, blockers, unworked, reasons)
	if prev := s.status[i.Number]; prev.Reason != reason {
		s.log.Debug("blocked", "issue", i.Number, "reason", reason)
	}
	blockedBy := make([]int, len(blockers))
	for j, blocker := range blockers {
		blockedBy[j] = blocker.Number
	}
	s.status[i.Number] = IssueState{
		Number: i.Number, Title: i.Title, Action: actWait.String(),
		Started: s.status[i.Number].Started, PR: s.status[i.Number].PR,
		Reason: reason, BlockedBy: blockedBy,
		Spend: s.status[i.Number].Spend, Updated: time.Now(),
	}
	return true
}

// selectsIndependently applies the configured labels to ordinary work.
func (s *Kindling) selectsIndependently(i github.Issue) bool {
	cfg := s.config().Issues
	if i.HasLabel(cfg.SpikeLabel) {
		return false
	}
	if i.HasLabel(cfg.DesignLabel) {
		return explicitPriority(i) != unprioritised
	}
	// Even a target without a selection label waits for intake to admit a
	// hand-opened issue by giving it a kind.
	if len(cfg.Labels) == 0 && s.handOpened(i) && !s.hasIngestKind(i) {
		return false
	}
	return !slices.ContainsFunc(cfg.Labels, func(l string) bool { return !i.HasLabel(l) })
}

// selects applies admission to both ordinary work and selection exceptions.
func (s *Kindling) Selects(i github.Issue) bool {
	_, out := s.inadmissible(i)
	return !out
}

// unverifiedDraft also recognises a create with a lost response, before the
// controller has had a chance to bind its issue number.
func (s *Kindling) unverifiedDraft(i github.Issue, m store.Membership) bool {
	if m.Pending[i.Number] {
		return true
	}
	o, err := issue.OriginOf(i, s.trusts)
	return err == nil && o != nil && m.Origins[o.For][o.DraftKey()]
}
