package control

import (
	"context"
	"maps"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/lane"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/recovery"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/control/selection"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func (s *Kindling) resyncLoop(ctx, jobs context.Context) {
	t := time.NewTicker(s.config().PollInterval.Duration)
	defer t.Stop()
	head := time.NewTicker(headInterval)
	defer head.Stop()
	for {
		// Before the resync, so that the issue it files is queued by it.
		if err := s.main.Watch(ctx); err != nil && ctx.Err() == nil {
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
				if s.main.Moved(ctx) {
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

	s.intake.Ingest(ctx)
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
	openPR := issue.OpenByIssue(prs, s.gh.Repo)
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
	lineages := backlog.ReadLineages(ctx, s.filer, s.log, issues, blockersOf, splitParents)
	epicOf := lineages.EpicOf(s.works.Selects)

	finder := recovery.Finder{Store: s.store, Reader: s.reader, Filer: s.filer, Log: s.log}
	homes, ok := finder.Retire(ctx, issues)
	if !ok {
		return
	}
	membership := homes.Membership
	selected, chosen := s.works.Choose(selection.Poll{Open: issues, Membership: membership, Lineages: lineages})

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
		localByNumber[i.Number] = i
	}
	unfinished := finder.Unfinished(ctx, homes, localByNumber, closedPRs, s.gh.Repo)

	s.mu.Lock()
	running := make(map[int]bool, len(s.running))
	for n := range s.running {
		running[n] = true
	}
	s.mu.Unlock()
	verdicts := s.works.UnworkedBlockers(chosen, localByNumber, blockersOf, selected, openPR, running)
	report := backlog.FindStalls(chosen, blockersOf, selected, openPR, running, verdicts)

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
				last := doc.Ledger.LastAuthor(s.reader.AuthorRole(i))
				if decide.ContinuesImplementation(doc.Suspended) || doc.Push != nil || (last != nil && last.Outcome == ledger.OutcomeDone && last.Head != "") {
					capCandidates[n] = 0
				}
			}
		}
		if doc.Suspended != nil {
			started[n] = true
		}
		if err == nil && !membership.Homes[n] && idleUntilUnblocked(i, withPR[n], lineages.Inherited[n]) &&
			doc.Push == nil && doc.Completing == nil && !doc.Ledger.Raised() && !doc.Ledger.Escalated() {
			// A dependency write may have landed before the stop was settled.
			// Reconcile it to finish any remaining links and record the wait.
			o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: i, Ledger: doc.Ledger.WithoutSpentDiagnosis()}, BlockedBy: lineages.BlockedBy[n]}}
			if stop := o.ReleasedPrerequisite(); stop != nil {
				for _, b := range stop.Need.NamedIssues(n) {
					if _, open := localByNumber[b]; open {
						o.NamedOpen = append(o.NamedOpen, b)
					}
				}
			}
			if o.PrerequisiteToLink(s.config().Limits) != nil {
				ready[n] = true
				continue
			}
			blockers := blockersOf[n]
			if s.setBlocked(i, blockers, selection.UnworkedSubIssues(ctx, s.gh, s.log, blockers, subIssuesOf, selected), report.Reasons) {
				// This wait takes no reconcile pass. Use the same stage as
				// a blocked reconcile for its board display.
				s.display.ShowIssue(ctx, n, prStage(o, decide.Action{Kind: decide.ActWait}), false)
			} else if s.config().IssueStatus.Enabled() {
				// The job is still running; let reconcile repair its display.
				ready[n] = true
			}
			continue
		}
		ready[n] = true
	}
	edges := lineages.SubIssueEdges(issues)
	keys := backlog.Keys(issues, selected, started, edges)
	var graph *backlog.Graph
	if len(lineages.Unreadable) == 0 {
		graph = backlog.NewGraph(issues, edges, blockersOf)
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
	s.ranks = s.ranks.Next(keys)
	s.poll.publish(selected, epicOf, graph)
	if graph != nil {
		s.statuses.RecordStalls(s.log, report, len(s.running))
	}
	// Publish the graph before reporting first sync, and record what to
	// await before queuing any of it.
	first := s.revisit.Await(readyIssues)
	// Count listed pull requests and recover places for unfinished delivery
	// before queuing any issue.
	s.board.Resync(lane.Listing{
		Open: openPR, Candidates: capCandidates, WithPR: withPR, Ready: ready, Selected: selected,
		Running: func(n int) bool { return s.running[n] != nil },
		Seen:    s.revisit.Seen,
	})
	s.life.forgetUnselected(selected)
	sweep := s.revisit.Relist(time.Now())
	mayWait := map[int]bool{}
	var queue []int
	for n := range ready {
		i := lineages.Issues[n].Issue
		pr := openPR[n]
		// A design or a spike starts no job while it has an open blocker.
		blockedEarly := (i.HasLabel(s.config().Issues.DesignLabel) || i.HasLabel(s.config().Issues.SpikeLabel)) && len(blockersOf[n]) > 0
		mayWait[n] = !issue.Held(i, pr) && !blockedEarly
		_, hasPlace := s.board.Entry(n)
		changed := s.revisit.List(n, i, blockersOf[n], pr)
		if sweep || ((withPR[n] || issue.IsParent(i)) && !issue.Held(i, pr)) || unfinished.Landed[n] || membership.Homes[n] ||
			(hasPlace && pr == nil && s.running[n] == nil) ||
			(s.config().IssueStatus.Enabled() && s.running[n] != nil) || s.board.Capped(n) || s.board.PlanHeld(n) || changed {
			queue = append(queue, n)
		}
	}
	// An admitted issue's open PR can join its recorded hold or mirror
	// labels after selection changes, without granting delivery work.
	for n, pr := range openPR {
		if i, open := localByNumber[n]; open && !selected[n] && s.works.Selects(i) &&
			(!i.HasLabel(issue.LabelActionNeeded) || pr.HasLabel(issue.LabelActionNeeded)) && !s.works.UnverifiedDraft(i, membership) {
			queue = append(queue, n)
		}
	}
	for _, n := range unfinished.Issues {
		selected[n] = true
		queue = append(queue, n)
	}
	// A refused filing can outlive selection of its home and the open PR
	// pass above. Queue a release-only pass if the issue label is gone.
	for n := range membership.RefusedHomes {
		if i, open := localByNumber[n]; open && openPR[n] == nil && !selected[n] && s.works.Selects(i) &&
			!i.HasLabel(issue.LabelActionNeeded) && !s.works.UnverifiedDraft(i, membership) {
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

// reconcileListed reconciles issue n and, when that succeeds without finding
// a running job, records the fingerprint the resync had listed before it
// began, so a later resync can skip n until something changes. Unheld parents
// and unheld issues with an open pull request get a pass each poll. The sweep
// also reconciles held issues. A failed reconcile must be retried on the next
// resync.
func (s *Kindling) reconcileListed(ctx context.Context, n int) error {
	s.mu.Lock()
	fp, listed := s.revisit.Listed(n)
	// A pass that finds a running job can only repair the display. Leave the
	// fingerprint unrecorded so a poll after the job ends can retry the issue.
	if s.running[n] != nil {
		listed = false
	}
	s.mu.Unlock()
	if err := s.reconcile(ctx, n); err != nil {
		// A sweep may have queued a fingerprint that already succeeded.
		s.mu.Lock()
		s.revisit.Forget(n)
		s.mu.Unlock()
		return err
	}
	if listed {
		s.mu.Lock()
		s.revisit.Passed(n, fp)
		s.mu.Unlock()
	}
	return nil
}

// reconciled notes that issue n has been reconciled once since start.
func (s *Kindling) reconciled(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.revisit.Reconciled(n) {
		s.wakeLocked(s.board.Synced(s.viewLocked()))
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

// finishUnselected marks every issue kindling no longer works on as finished,
// such as one its merge closed, which is never reconciled again, so that the
// idle log stops reporting its last step. Its status stays, so its spend still
// counts. An issue with a job in flight keeps its step until the job ends.
func (s *Kindling) finishUnselected(selected map[int]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statuses.Finish(func(n int) bool { return selected[n] || s.running[n] != nil })
}

func (s *Kindling) setBlocked(i github.Issue, blockers []github.Issue, unworked map[int][]github.Issue, reasons map[int64]string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[i.Number] != nil {
		return false
	}
	reason := backlog.BlockedReason(i, blockers, unworked, reasons)
	blockedBy := make([]int, len(blockers))
	for j, blocker := range blockers {
		blockedBy[j] = blocker.Number
	}
	s.statuses.Block(s.log, i, blockedBy, reason)
	return true
}
