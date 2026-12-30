package control

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/stage"

	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/diagnose"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const repeatPushTimeout = time.Minute

// reconcile takes at most one step for an issue. It never waits on a job: a
// job runs in its own goroutine and requeues the issue when it ends.
func (s *Kindling) reconcile(ctx context.Context, n int) error {
	need := sched.NoSlot
	defer func() { s.sched.Settle(n, need) }()

	s.mu.Lock()
	selected := s.selected
	if j := s.running[n]; j != nil {
		s.mu.Unlock()
		if selected == nil || selected[n] {
			s.showRunningIssueStage(ctx, n, j.Stage)
		}
		return nil
	}
	s.mu.Unlock()

	merges := s.merges.Load()
	dependencyWrites := s.dependencyWrites.Load()
	v, err := s.gh.Observe(ctx, n, issue.BranchName(n))
	if err != nil {
		return err
	}
	doc, err := s.store.Load(n)
	if err != nil {
		return err
	}
	membership, err := s.store.Membership()
	if err != nil {
		return err
	}
	if s.unverifiedDraft(v.Issue, membership) {
		return nil
	}
	// Retire joined epics once closure is observed, including a manual
	// close or a close response lost before the claim was released.
	claimed, joined := membership.Joined[n]
	if joined && v.Issue.State == "closed" {
		return s.finishEpicClose(v.Issue)
	}
	if claimed {
		if s.Selects(v.Issue) && !issue.Held(v.Issue, v.PR) && !doc.Ledger.Escalated() && issue.IsParent(v.Issue) {
			// Resume before publishing pending displays: the closing account
			// may describe membership that changed since an interrupted write.
			return s.closeParent(ctx, observed{Snapshot: issue.Snapshot{Issue: v.Issue}})
		}
		if err := s.store.ReleaseEpic(n, false); err != nil {
			return err
		}
	}

	if selected != nil && !selected[n] {
		return s.reconcileUnselected(ctx, v, doc, membership.RefusedHomes[n])
	}
	if head, pending := doc.PendingHead(); pending {
		// The recorded head on the branch or PR means the push landed. The
		// lease on Expected prevents a repeat from overwriting another head.
		// A saved error means GitHub or Git answered, so observe and settle.
		landed := v.BranchHead == head || v.PR != nil && v.PR.Head.SHA == head
		if !landed && doc.Push.Error == "" && v.Issue.State == "open" && !issue.Held(v.Issue, v.PR) && v.BranchHead == doc.Push.Expected {
			pushCtx, cancel := context.WithTimeout(ctx, repeatPushTimeout)
			err := s.pushPending(pushCtx, nil, n)
			cancel()
			if err != nil {
				return err
			}
			// Observe the new head before publishing or taking another step.
			s.sched.Add(n)
			need = sched.Undecided
			return nil
		}
		if err := s.settlePush(ctx, n, landed); err != nil {
			return err
		}
		doc, err = s.store.Load(n)
		if err != nil {
			return err
		}
	}
	if err := s.publisher.Recover(ctx, v, &doc); err != nil {
		return err
	}
	if v.Issue.State != "open" && doc.Suspended != nil {
		if _, err := takeSuspended(s.store, n, false); err != nil {
			return err
		}
	}
	if v.Issue.State == "open" && doc.Ledger.Raised() {
		s.mu.Lock()
		delete(s.heldPlans, n)
		s.removeReadyImplementationLocked(n)
		s.releaseImplementationLocked(n)
		s.mu.Unlock()
		return s.holds.Finish(ctx, v.Issue, v.PR)
	}
	if err := s.publisher.Pending(ctx, n); err != nil {
		return err
	}
	doc, err = s.store.Load(n)
	if err != nil {
		return err
	}
	o, err := s.observeIssue(ctx, v, doc)
	if err != nil {
		return err
	}
	s.stepMu.Lock()
	unlockStep := sync.OnceFunc(s.stepMu.Unlock)
	defer unlockStep()
	if selected != nil && !s.Selects(o.Issue) {
		return nil
	}
	if err := s.publisher.Architectures(ctx, o.Snapshot, doc); err != nil {
		return err
	}
	// Finish an interrupted handoff even when the source has already closed.
	if o.unfinishedFiling() && o.Ledger.Raised() {
		return s.holds.Finish(ctx, o.Issue, o.PR)
	}
	// A split marker only schedules a pass. The ledger decides whether
	// to finish that split or merely retry cleanup after its terminal write.
	if last := o.Ledger.Last(); o.Issue.State == "open" && last != nil && o.Ledger.PendingCeilingSplit() == nil &&
		(last.Outcome == ledger.OutcomeReplanned || last.Outcome == ledger.OutcomeRefused || last.Outcome == ledger.OutcomeEscalated || last.Outcome == ledger.OutcomeReleased) &&
		strings.Contains(o.Issue.Body, issue.MarkerPrefix(issue.KindSplit)) {
		if err := s.clearSplitMarker(ctx, n); err != nil {
			return err
		}
	}
	if o.Suspended != nil || o.PR != nil || len(o.Ledger.Attempts) > 0 {
		s.markStarted(n)
	}
	if err := s.linkRequirementDecisions(ctx, o, doc); err != nil {
		return err
	}
	if o.canShowPRLabels() {
		if err := s.showMaintainerMerge(ctx, o); err != nil {
			return err
		}
		if err := s.mirrorLabels(ctx, o); err != nil {
			return err
		}
	}
	s.noteLane(&o)
	limits := s.config().Limits
	act := s.cascade().derive(o, limits)
	if act.kind == actJudgeRequirement && len(s.config().Roles[config.RoleRequirementJudge].Profiles) == 0 {
		act.kind, act.job = actEscalate, nil
		act.statement.Blocks += "\n\nNo Requirement judge profile is available."
	}
	if act.kind == actDiagnose {
		if _, enabled := s.config().Roles[config.RoleDiagnoser]; !enabled {
			act.kind, act.job = actEscalate, nil
			act.statement.Blocks += "\n\nThe diagnoser is disabled."
		}
	}
	if (o.Design() || o.Spike()) && len(o.blockedBy) > 0 {
		switch act.kind {
		case actImplement, actFix, actRebase, actTriage, actPlan, actReview, actRecheck, actJudgeRisk, actNits:
			act = awaitBlockers(o)
		}
	}
	if act.kind == actMerge && s.merges.Load() != merges {
		s.sched.Add(n)
		act = action{kind: actWait, waitStage: prStage(o, act), reason: "the default branch moved during this pass"}
	}
	// An action needs an observation begun after the last dependency link write,
	// since the link may block the issue directly or through an ancestor.
	if act.kind != actNone && act.kind != actWait && s.dependencyWrites.Load() != dependencyWrites {
		s.log.Debug("requeue after dependency link write", "issue", n)
		s.sched.Add(n)
		need = sched.Undecided
		return nil
	}
	act = s.preferReadyOverlap(ctx, o, act)
	if o.Suspended != nil {
		// Restricted triage cannot adopt an ordinary triager's saved run,
		// even on the same head. Settle that identity before admission.
		if act.restricted && len(o.Suspended.Attempts) > 0 &&
			o.Suspended.Attempts[0].Attempt.Purpose != ledger.PurposeCeilingTriage {
			if _, err := takeSuspended(s.store, n, false); err != nil {
				return err
			}
			s.sched.Add(n)
			return nil
		}
		switch act.kind {
		case actEscalate:
			if act.statement.Cause != ledger.CauseSpend && act.statement.Cause != ledger.CauseCeiling {
				break
			}
			if _, err := takeSuspended(s.store, n, false); err != nil {
				return err
			}
			doc, err := s.store.Load(n)
			if err != nil {
				return err
			}
			o.Ledger, o.Suspended = doc.Ledger, nil
		case actFileDrafts, actGroom:
			// Filing may still need the diagnosis that suspended during filing.
			if o.Suspended.Kind == "diagnosis" {
				break
			}
			fallthrough
		case actMerge, actQueue, actCloseMet, actCloseParent, actApplyClosure:
			if _, err := takeSuspended(s.store, n, false); err != nil {
				return err
			}
			doc, err := s.store.Load(n)
			if err != nil {
				return err
			}
			o.Ledger, o.Suspended = doc.Ledger, nil
		}
	}

	capWait, atLimit := atCap(o, s.config().Limits)
	planWait, planningHeld := atPlannedAhead(o, limits)
	capped := atLimit && o.PR == nil && act == capWait
	s.mu.Lock()
	if capped {
		s.markCappedLocked(n)
	} else {
		delete(s.capped, n)
	}
	delete(s.heldPlans, n)
	s.settleReadyImplementationLocked(o, capped || act.kind == actImplement)
	s.settleImplementationLocked(o, act)
	if planningHeld && act == planWait && (s.selected == nil || s.selected[n]) {
		if s.heldPlans == nil {
			s.heldPlans = map[int]backlog.Priority{}
		}
		explicit := backlog.ExplicitPriority(o.Issue)
		s.heldPlans[n] = explicit
		// Capacity or the first sync may have settled since noteLane read it.
		s.requeuePlanIfReadyLocked(n, explicit, s.config().Limits)
	}
	if o.needsBuild != nil {
		s.awaitingBuild[n] = true
	} else {
		delete(s.awaitingBuild, n)
	}
	s.mu.Unlock()
	shown := prStage(o, act)
	if act.kind == actEscalate && s.diagnosable(o, act.statement.Cause) {
		shown = prStage(o, action{kind: actDiagnose})
	}
	defer func() {
		unlockStep()
		if o.held() {
			return
		}
		slot := s.sched.Snapshot().Slots[n]
		waiting := need == sched.JobSlot && slot.Waits || slot.Claims
		// A closed issue keeps the status GitHub gave it.
		if o.Issue.State != "closed" {
			s.display.ShowIssue(ctx, n, shown, waiting)
		}
	}()
	if o.PR != nil && o.PR.State == "open" && !o.PR.Merged {
		// The display is best effort. The next observation repairs a partial update.
		if err := s.display.ShowPR(ctx, o.PR, shown); err != nil {
			s.log.Warn("show pull request stage", "pr", o.PR.Number, "err", err)
		}
	}
	if s.setStatus(o, act) {
		// Waiting and nothing to do are observations; every other step is work.
		level := slog.LevelInfo
		if act.kind == actNone || act.kind == actWait {
			level = slog.LevelDebug
		}
		s.log.Log(ctx, level, "next step", "issue", n, "action", act.kind.String(), "reason", act.reason)
	}

	start := func(kind string, run func(context.Context, *attempt.Job) error) error {
		need = sched.JobSlot
		return s.start(ctx, o, act, kind, run)
	}
	hold := func(st ledger.Statement) error {
		if !s.diagnosable(o, st.Cause) {
			shown = stage.ActionNeeded
			return s.handOver(ctx, o, st)
		}
		need = sched.JobSlot
		diagnose := action{kind: actDiagnose, reason: "find the cause: " + act.reason, job: s.diagnose.With(diagnose.Order{Stop: st})}
		shown = prStage(o, diagnose)
		return s.start(ctx, o, diagnose, jobName(o, diagnose.kind), s.perform(diagnose.job, o))
	}
	if act.job != nil {
		run := s.perform(act.job, o)
		if act.free {
			return s.startFree(ctx, o, act, jobName(o, act.kind), run)
		}
		return start(jobName(o, act.kind), run)
	}
	switch act.kind {
	case actNone, actWait:
		return nil
	case actAskMerge:
		return s.askMerge(ctx, o)
	case actRecordHold:
		return s.holds.Record(ctx, o.Snapshot)
	case actRelease:
		return s.holds.Release(ctx, o.Snapshot)
	case actEscalate:
		return hold(*act.statement)
	case actApplyRequirement:
		return s.applyRequirement(ctx, o)
	case actUnblock:
		return s.unblock(ctx, o, limits)
	case actApplyClosure:
		return s.applyClosure(ctx, o)
	case actMerge:
		// The step lock serializes merges. Each merge needs an observation
		// begun after the previous merge call, which may have landed even if
		// its response was lost. A fresh pass sees that the PR already merged.
		if o.PR.Draft {
			if err := s.gh.MarkReady(ctx, o.PR.Number); err != nil {
				return err
			}
		}
		msg, err := s.gh.CommitMessage(ctx, o.PR.Head.SHA)
		if err != nil {
			return err
		}
		title, body := author.SquashMessage(msg, n, o.PR.Number)
		err = s.gh.Merge(ctx, o.PR.Number, o.PR.Head.SHA, title, body)
		s.merges.Add(1)
		if err != nil {
			return err
		}
		s.log.Info("merged", "issue", n, "pr", o.PR.Number, "head", issue.ShortSHA(o.PR.Head.SHA))
		s.requeueAfterMerge(n)
		return nil
	case actQueue:
		if o.PR.Draft {
			if err := s.gh.MarkReady(ctx, o.PR.Number); err != nil {
				return err
			}
		}
		// Enqueue inline like a merge so GitHub receives PRs in reconcile order.
		// This pass read isInMergeQueue as false. After a lost response the
		// next pass reads it as true, and GitHub refuses a duplicate entry.
		if err := s.gh.Enqueue(ctx, o.PR.Number, o.PR.Head.SHA); err != nil {
			return err
		}
		s.log.Info("queued", "issue", n, "pr", o.PR.Number, "head", issue.ShortSHA(o.PR.Head.SHA))
		return nil
	case actRecordInterruption:
		return s.recordMergeInterruption(ctx, o)
	case actCloseParent:
		return s.closeParent(ctx, o)
	case actCloseMet:
		return s.closeMet(ctx, o)
	case actOpenPR:
		head := o.BranchHead
		var title, summary string
		var kept issue.KeptPR
		a := o.pendingKeptUpdate()
		if a != nil {
			head, kept = a.Head, issue.KeptPR{Number: o.PR.Number, Head: a.Head}
		} else {
			a = o.Ledger.LastAuthor(o.AuthorRole()) // the delivery that holds the branch
		}
		if a != nil && a.KeptPRSummary != nil {
			title, summary = a.KeptPRTitle, *a.KeptPRSummary
		}
		// Older records hold no text, so the commit supplies the title.
		if title == "" {
			msg, err := s.gh.CommitMessage(ctx, head)
			if err != nil {
				return err
			}
			title = author.PRTitle(msg)
		}
		return s.ensurePR(ctx, nil, n, title, summary, kept)
	case actGroom:
		return s.groom(ctx, o, hold)
	case actFileDrafts:
		return s.fileMerged(ctx, o, hold)
	case actPlanStop:
		return s.planStop(ctx, o, act)
	}
	return fmt.Errorf("unhandled action %v", act.kind)
}

// start runs a job once it can take a slot. Until then the issue waits: when
// a free slot is meant for it the queue hands it out next, and it is observed
// again before admission.
func (s *Kindling) start(ctx context.Context, o observed, act action, kind string, run func(context.Context, *attempt.Job) error) error {
	return s.launch(ctx, o, act, kind, true, run)
}

// startFree runs a job that holds no slot; it takes one only around the agent
// attempts it makes, through WithSlot.
func (s *Kindling) startFree(ctx context.Context, o observed, act action, kind string, run func(context.Context, *attempt.Job) error) error {
	return s.launch(ctx, o, act, kind, false, run)
}

func (s *Kindling) launch(ctx context.Context, o observed, act action, kind string, slot bool, run func(context.Context, *attempt.Job) error) error {
	n := o.Issue.Number

	// mu is held from the check of the cap until the lane and running record the
	// job, so that no other issue takes the same place under the cap, and nobody
	// sees a started job without its slot.
	s.mu.Lock()
	if s.draining || s.switching || ctx.Err() != nil || (s.selected != nil && !s.selected[n]) {
		s.mu.Unlock()
		return nil
	}
	firstImplementation := act.kind == actImplement && o.PR == nil
	if firstImplementation {
		o.openPRs = s.countLaneLocked(n)
		if wait, capped := atCap(o, s.config().Limits); capped {
			s.markCappedLocked(n)
			s.sched.Settle(n, sched.NoSlot)
			s.mu.Unlock()
			s.setStatus(o, wait)
			return nil
		}
	}
	already := s.sched.Snapshot().Slots[n].Waits
	if !s.sched.Start(n, slot) {
		s.mu.Unlock()
		if !already {
			s.log.Debug("no free slot", "issue", n, "job", kind)
		}
		return nil
	}
	if firstImplementation {
		s.setLaneLocked(n, laneEntry{owned: true})
		s.removeReadyImplementationLocked(n)
	}
	head := o.BranchHead
	if o.PR != nil {
		head = o.PR.Head.SHA
	}
	remainder := o.Ledger.CeilingRemainder() != nil
	j := &attempt.Job{Issue: n, Slotted: slot, Recovery: act.recovery, Remainder: remainder, AtCeiling: o.Spend.Outcome == issues.AtCeiling || act.atCeiling || act.recovery || act.restricted || remainder, Stage: prStage(o, act), Kind: kind, Started: time.Now(), Risky: o.spendRisky, Suspension: issue.SuspendedJob{Kind: kind, Expected: head}}
	s.running[n] = j
	// A job changes what the issue's next step depends on. It requeues the
	// issue when it succeeds; when it fails, the next resync must retry it.
	delete(s.seen, n)
	s.mu.Unlock()
	s.setStatus(o, act)

	s.jobs.Add(1)
	go func() {
		defer s.jobs.Done()
		err := s.restoreSuspended(ctx, j, o.Suspended)
		if err == nil {
			err = run(ctx, j)
		}
		// Reconcile skips this issue until all local attempt writes finish.
		// A job can settle only the checkpoints it wrote. If a previous job
		// could not write its settlement, startup will recover its record.
		attempts := j.Checkpoints()
		_, resumed := j.ResumedWork()
		if len(attempts) > 0 && (err != nil || ctx.Err() != nil || resumed) {
			settle := true
			outcome, detail := ledger.OutcomeStopped, "operator stopped kindling"
			if errors.Is(err, jobs.ErrSuspended) {
				detail = switchStopDetail
				if suspendErr := s.suspendJob(ctx, j); suspendErr == nil {
					settle = false
				} else {
					s.log.Warn("save suspended job", "issue", n, "job", kind, "err", suspendErr)
				}
			} else if err != nil && !jobs.Stopping(ctx, err) {
				outcome, detail = ledger.OutcomeFailed, err.Error()
			} else if errors.Is(err, jobs.ErrSpendCap) {
				detail = jobs.ErrSpendCap.Error()
			}
			if err == nil && ctx.Err() == nil {
				// A resumed job can take a different path after rechecking. Any
				// checkpoints it did not finish are uncharged stops with spend.
				detail = switchStopDetail
			}
			if settle {
				if _, settleErr := s.store.Update(n, func(d *issue.Document) bool {
					return d.Settle(n, attempts, outcome, detail)
				}); settleErr != nil {
					s.log.Error("settle running attempts", "issue", n, "job", kind, "err", settleErr)
					err = errors.Join(err, settleErr)
				}
			}
		}
		if err != nil && !jobs.Stopping(ctx, err) {
			s.log.Error("job failed", "issue", n, "job", kind, "err", err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.running, n)
		// A draining kindling takes no further step, so nothing is requeued;
		// the next run reads the issue's state from GitHub and the store.
		s.sched.End(n, err == nil || errors.Is(err, jobs.ErrSpendCap) || errors.Is(err, errCeilingReobserve))
	}()
	return nil
}

// closeParent claims the issue before refreshing membership. The claim
// survives an interrupted close, and every retry observes the state before
// publishing the keyed comment or closing the issue.
func (s *Kindling) closeParent(ctx context.Context, o observed) error {
	n := o.Issue.Number
	mark, err := issue.OriginOf(o.Issue, s.trusts)
	if err != nil {
		return err
	}
	var source int
	var key string
	if mark != nil {
		source, key = mark.For, mark.DraftKey()
	}
	claimed, err := s.store.ClaimEpic(n, source, key)
	if err != nil || !claimed {
		return err
	}
	v, err := s.gh.Observe(ctx, n, issue.BranchName(n))
	if err != nil {
		return err
	}
	if v.Issue.State == "closed" {
		return s.finishEpicClose(v.Issue)
	}
	o.Issue, o.PR = v.Issue, v.PR
	if !issue.IsParent(o.Issue) || !s.Selects(o.Issue) || o.held() {
		return s.store.ReleaseEpic(n, false)
	}
	if err := s.observeSubIssues(ctx, &o); err != nil {
		return err
	}
	if parent(o).kind != actCloseParent {
		return s.store.ReleaseEpic(n, false)
	}
	var b strings.Builder
	b.WriteString("Every direct sub-issue is closed, so kindling closes this issue:\n\n")
	for _, sub := range o.subIssues {
		repo := s.gh.RepositoryOf(sub)
		if strings.EqualFold(repo, s.gh.Repo) {
			repo = ""
		}
		fmt.Fprintf(&b, "- %s#%d %s\n", repo, sub.Number, issue.Neutralise(ledger.OneLine(sub.Title, 200)))
	}
	if err := s.publisher.Closing(ctx, n, b.String(), nil, nil); err != nil {
		return err
	}
	s.log.Info("closing parent", "issue", n, "sub_issues", len(o.subIssues))
	if err := s.gh.CloseIssue(ctx, n); err != nil {
		return err
	}
	current, err := s.gh.Issue(ctx, n)
	if err != nil {
		return err
	}
	if current.State != "closed" {
		return fmt.Errorf("epic #%d is not yet closed", n)
	}
	return s.finishEpicClose(current)
}

func (s *Kindling) finishEpicClose(i github.Issue) error {
	if err := s.store.ReleaseEpic(i.Number, true); err != nil {
		return err
	}
	if n := s.gh.ParentOf(i); n != 0 {
		s.sched.Add(n)
	}
	return nil
}

// showMaintainerMerge makes the PR's label agree with its changed paths. Both
// writes are already-set safe. A held issue is left alone.
func (s *Kindling) showMaintainerMerge(ctx context.Context, o observed) error {
	if !o.labelsReconcilable() {
		return nil
	}
	labelled := o.PR.HasLabel(labelMaintainerMerge)
	switch {
	case len(o.own) > 0 && !labelled:
		return s.gh.AddLabel(ctx, o.PR.Number, labelMaintainerMerge)
	case len(o.own) == 0 && labelled:
		return s.gh.RemoveLabel(ctx, o.PR.Number, labelMaintainerMerge)
	}
	return nil
}

// An admitted issue can outlive selection. Maintain an existing hold and the
// PR label projection, and release retained refused filings when the hold ends.
func (s *Kindling) reconcileUnselected(ctx context.Context, v github.Observation, doc issue.Document, refusedHome bool) error {
	if !s.Selects(v.Issue) || doc.Ledger.Raised() {
		return nil
	}
	o := observed{Snapshot: issue.Snapshot{Issue: v.Issue, PR: v.PR, Ledger: doc.Ledger}}
	var err error
	if o.recordedPRHeld, err = s.recordedPRHeld(ctx, v, doc.Ledger); err != nil {
		return err
	}
	switch {
	case o.needsHoldPR():
		return s.holds.Record(ctx, o.Snapshot)
	case o.held():
		return nil
	case refusedHome && o.Ledger.Escalated():
		return s.holds.Release(ctx, o.Snapshot)
	case o.PR != nil && o.canShowPRLabels():
		o.labelCopies = doc.PullRequests[o.PR.Number].Labels
		return s.mirrorLabels(ctx, o)
	}
	return nil
}

// Reconcile labels only on an open PR of an open, unheld issue.
func (o observed) labelsReconcilable() bool {
	return o.Issue.State == "open" && !o.held() && o.PR != nil && o.PR.State == "open"
}

// Defer label displays while a decision may dispose of the pull request.
func (o observed) canShowPRLabels() bool {
	pendingTriage := o.Ledger.Last()
	decision, _ := o.PendingClosure()
	return decision == nil && (pendingTriage == nil || pendingTriage.Triage == nil || !pendingTriage.Triage.Replans())
}

// mirrorLabels projects the issue's descriptive labels onto its PR. Each
// repeat reads the PR membership and the store. Record the intent before
// adding a copy so a lost response can be recovered. Before removing a label,
// confirm from its latest labeled event that kindling added it. Drop the
// record after removal, observed absence or history without such confirmation.
func (s *Kindling) mirrorLabels(ctx context.Context, o observed) error {
	if !o.labelsReconcilable() {
		return nil
	}
	issues := s.config().Issues
	desired := areaLabels(o.Issue)
	for _, label := range []string{issue.LabelTask, issue.LabelEpic, issue.LabelBug, issues.DesignLabel, issues.DesignKind, issues.SpikeLabel} {
		if label != "" && o.Issue.HasLabel(label) && !strings.HasPrefix(label, "kindling/") &&
			!strings.HasPrefix(label, issue.LabelPriorityPrefix) && !slices.Contains(desired, label) {
			desired = append(desired, label)
		}
	}
	for _, label := range desired {
		if o.PR.HasLabel(label) {
			continue
		}
		if !slices.Contains(o.labelCopies, label) {
			if err := s.store.Edit(o.Issue.Number, func(d *issue.Document) {
				d.EditPR(o.PR.Number, func(p *issue.PullRequestRecords) { p.Labels = append(p.Labels, label) })
			}); err != nil {
				return err
			}
		}
		if err := s.gh.AddLabel(ctx, o.PR.Number, label); err != nil {
			return err
		}
	}
	var latestLabelActors map[string]string
	for _, label := range o.labelCopies {
		if slices.Contains(desired, label) {
			continue
		}
		if o.PR.HasLabel(label) {
			if latestLabelActors == nil {
				events, err := s.gh.IssueEvents(ctx, o.PR.Number)
				if err != nil {
					return err
				}
				latestLabelActors = make(map[string]string)
				// Events arrive oldest first. The last add identifies the
				// actor responsible for the current membership.
				for _, event := range events {
					if event.Event == "labeled" {
						latestLabelActors[event.Label.Name] = event.Actor.Login
					}
				}
			}
			if s.self != "" && latestLabelActors[label] == s.self {
				if err := s.gh.RemoveLabel(ctx, o.PR.Number, label); err != nil {
					return err
				}
			}
		}
		if err := s.store.Edit(o.Issue.Number, func(d *issue.Document) {
			d.EditPR(o.PR.Number, func(p *issue.PullRequestRecords) {
				p.Labels = slices.DeleteFunc(p.Labels, func(l string) bool { return l == label })
			})
		}); err != nil {
			return err
		}
	}

	// Priority is wholly owned by the projection, including labels added by
	// hand. Remove a stale option before adding the new one.
	// REST may leave field names unresolved after a failed lookup. Until
	// the Priority field can be identified, an unnamed selection is not
	// evidence that the priority was cleared.
	if o.Issue.FieldOption(issue.PriorityField) == "" && slices.ContainsFunc(o.Issue.FieldValues, func(v github.IssueFieldValue) bool {
		return v.FieldName == "" && v.Option != nil
	}) {
		return nil
	}
	want := backlog.ExplicitPriority(o.Issue)
	for option := backlog.P3; option <= backlog.P0; option++ {
		label := issue.LabelPriorityPrefix + option.Option()
		if option != want && o.PR.HasLabel(label) {
			if err := s.gh.RemoveLabel(ctx, o.PR.Number, label); err != nil {
				return err
			}
		}
	}
	if want != backlog.Unprioritised {
		label := issue.LabelPriorityPrefix + want.Option()
		if !o.PR.HasLabel(label) {
			return s.gh.AddLabel(ctx, o.PR.Number, label)
		}
	}
	return nil
}

// askMerge takes the PR out of draft and asks the maintainer to approve it,
// with a new comment so that they are notified. derive calls for it only while
// the store holds no request for the head's change, which detects a repeat. The
// comment names no head, so it stays true across rebases that keep the change.
func (s *Kindling) askMerge(ctx context.Context, o observed) error {
	if o.PR.Draft {
		if err := s.gh.MarkReady(ctx, o.PR.Number); err != nil {
			return err
		}
	}
	request := issue.Ready{Author: o.Ledger.AuthorStarted(o.PR.Head.SHA, o.AuthorRole()), PlanStarted: o.PlanScope(), Change: o.change}
	approval := "approved"
	if o.Review != nil {
		approval = "approved by `" + o.Review.Profile + "`"
	}
	paths := make([]string, len(o.own))
	for i, p := range o.own {
		paths[i] = "`" + issue.Neutralise(p) + "`"
	}
	merge := fmt.Sprintf("Kindling closes #%d after the merge, once the issues the change drafts are filed.", o.Issue.Number)
	body := fmt.Sprintf(`**This pull request changes kindling and is ready for your approval.** It is %s and green. It changes these paths of kindling's own: %s.

Kindling runs outside the sandbox, so a change to it needs your approval before it merges. Approve it with an approving review on this pull request, and kindling then merges it. Kindling keeps this pull request rebased, checked and reviewed meanwhile. A rebase that keeps the change keeps your approval and posts nothing here; a head whose change differs needs your approval again, which is asked for in a new comment.

To merge it yourself instead, squash-merge it:

    gh pr merge %d --repo %s --squash

%s For the change to take effect, stop kindling, rebuild it from the merged default branch as `+"`kindling/README.md`"+` says under "Running it", and start it again. To have it changed instead, request changes in a review, or say what to change in a comment on this pull request: either is taken as a change request and sent to the author.`, approval, strings.Join(paths, ", "), o.PR.Number, s.config().Repo, merge)
	s.log.Info("ready for the maintainer to approve", "issue", o.Issue.Number, "pr", o.PR.Number)
	return s.publisher.Record(ctx, o.Issue.Number, func(d *issue.Document) {
		d.EditPR(o.PR.Number, func(p *issue.PullRequestRecords) {
			issue.AddRecord(&p.MergeRequests, request, o.PR.Number, issue.KeyMarker(issue.KindReady, request.Key()), body)
		})
	})
}

// appendAttempt adds one line to the issue's ledger. The ledger is read again
// first, so it never overwrites an entry written since the job observed it.
// A reconcile pass has no job and passes nil for j.
func (s *Kindling) appendAttempt(ctx context.Context, j *attempt.Job, n int, a ledger.Attempt) error {
	added, err := s.store.Update(n, func(d *issue.Document) bool {
		return d.CompleteAttempt(n, a)
	})
	if err != nil {
		return err
	}
	if !added {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	defer j.ShowStep(updatingGitHub)()
	return s.publisher.Pending(ctx, n)
}

// editLedger applies an edit to the latest issue document before displaying it.
func (s *Kindling) editLedger(ctx context.Context, n int, edit func(*ledger.Ledger)) error {
	return s.publisher.Record(ctx, n, func(d *issue.Document) {
		edit(&d.Ledger)
		d.ShowLedger(n)
	})
}

// stateBlocked updates the singleton triage display at its recorded address.
func (s *Kindling) stateBlocked(ctx context.Context, n int, text string) error {
	marker, err := issue.EncodeMarker(issue.KindBlocked, struct{}{})
	if err != nil {
		return err
	}
	return s.publisher.Record(ctx, n, func(d *issue.Document) {
		issue.SetDisplay(&d.Blocked, n, marker, text)
	})
}
