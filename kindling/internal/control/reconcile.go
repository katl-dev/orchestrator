package control

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/lane"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/control/spend"
	"github.com/katl-dev/orchestrator/kindling/internal/control/stage"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const repeatPushTimeout = time.Minute

// reconcile takes at most one step for an issue. It never waits on a job: a
// job runs in its own goroutine and requeues the issue when it ends.
func (s *Kindling) reconcile(ctx context.Context, n int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	need := sched.NoSlot
	defer func() { s.sched.Settle(n, need) }()

	s.mu.Lock()
	selected := s.poll.selected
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
	if err := ctx.Err(); err != nil {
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
	if s.works.UnverifiedDraft(v.Issue, membership) {
		return nil
	}
	// Retire joined epics once closure is observed, including a manual
	// close or a close response lost before the claim was released.
	claimed, joined := membership.Joined[n]
	if joined && v.Issue.State == "closed" {
		return s.parents.Closed(v.Issue)
	}
	if claimed {
		if s.works.Selects(v.Issue) && !issue.Held(v.Issue, v.PR) && !doc.Ledger.Escalated() && issue.IsParent(v.Issue) {
			// Resume before publishing pending displays: the closing account
			// may describe membership that changed since an interrupted write.
			return s.parents.Close(ctx, observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: v.Issue}}})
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
		repeat := !landed && doc.Push.Error == "" && v.Issue.State == "open" && !issue.Held(v.Issue, v.PR) && v.BranchHead == doc.Push.Expected
		if repeat {
			a := doc.Ledger.Attempts[doc.Push.Attempt]
			boundRebase := a.RebaseJob != nil && a.DeliveryGrant != nil
			if boundRebase {
				binding := a.DeliveryGrant.Binding
				repeat = v.PR != nil && v.PR.State == "open" && !v.PR.Merged && v.PR.Number == binding.PR &&
					v.PR.Head.SHA == binding.Head && issue.ClosureScope(v.Issue) == binding.Scope
			}
			if repeat && boundRebase {
				blockers, err := s.reader.DeliveryBlockers(ctx, v, doc.Ledger)
				if err != nil {
					return err
				}
				if len(blockers) > 0 {
					current, err := spend.Observe(s.store, n, doc, s.config().Limits, s.reader.RiskLabelled(v.Issue, v.PR))
					if err != nil {
						return err
					}
					if current.Outcome != issues.BelowLimits {
						return nil // The recorded push can resume when the blocker closes.
					}
				}
			}
		}
		if repeat {
			pushCtx, cancel := context.WithTimeout(ctx, repeatPushTimeout)
			err := s.delivery.Push(pushCtx, n, nil)
			cancel()
			if err != nil {
				return err
			}
			// Observe the new head before publishing or taking another step.
			s.sched.Add(n)
			need = sched.Undecided
			return nil
		}
		if err := s.delivery.Settle(ctx, n, landed); err != nil {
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
		if _, err := s.takeSuspended(n, false); err != nil {
			return err
		}
	}
	if v.Issue.State == "open" && doc.Ledger.Raised() {
		s.mu.Lock()
		wake := s.board.StandDown(s.viewLocked(), n)
		s.setProgressLocked(n, s.reader.Planning(v.Issue, doc).NeedsPlannerRun())
		s.wakeLocked(wake)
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
	o, err := s.reader.ReadIssue(ctx, v, doc)
	if err != nil {
		return err
	}
	s.stepMu.Lock()
	unlockStep := sync.OnceFunc(s.stepMu.Unlock)
	defer unlockStep()
	if err := ctx.Err(); err != nil {
		return err
	}
	if selected != nil && !s.works.Selects(o.Issue) {
		return nil
	}
	if err := s.publisher.Architectures(ctx, o.Snapshot, doc); err != nil {
		return err
	}
	// Finish an interrupted handoff even when the source has already closed.
	if o.UnfinishedFiling() && o.Ledger.Raised() {
		return s.holds.Finish(ctx, o.Issue, o.PR)
	}
	// A split marker only schedules a pass. The ledger decides whether
	// to finish that split or merely retry cleanup after its terminal write.
	if last := o.Ledger.Last(); o.Issue.State == "open" && last != nil && o.Ledger.PendingCeilingSplit() == nil &&
		(last.Outcome == ledger.OutcomeReplanned || last.Outcome == ledger.OutcomeRefused || last.Outcome == ledger.OutcomeEscalated || last.Outcome == ledger.OutcomeReleased) &&
		strings.Contains(o.Issue.Body, issue.MarkerPrefix(issue.KindSplit)) {
		if err := s.unblocker.ClearSplitMarker(ctx, n); err != nil {
			return err
		}
	}
	if err := s.judgments.Link(ctx, o.Facts, doc); err != nil {
		return err
	}
	if err := s.labels.Show(ctx, o); err != nil {
		return err
	}
	s.noteLane(&o)
	limits := s.config().Limits
	act := s.cascade().Derive(o.Facts)
	if act.Kind == decide.ActMerge && s.merges.Load() != merges {
		s.sched.Add(n)
		act = decide.Action{Kind: decide.ActWait, WaitStage: decide.ShownStage(o.Facts, act), Reason: "the default branch moved during this pass"}
	}
	// An action needs an observation begun after the last dependency link write,
	// since the link may block the issue directly or through an ancestor.
	if act.Kind != decide.ActNone && act.Kind != decide.ActWait && s.dependencyWrites.Load() != dependencyWrites {
		s.log.Debug("requeue after dependency link write", "issue", n)
		s.sched.Add(n)
		need = sched.Undecided
		return nil
	}
	act = s.preferReadyOverlap(ctx, o, act)
	if err := ctx.Err(); err != nil {
		return err
	}
	if saved := decide.Retires(o.Facts, act); saved != decide.KeepSaved {
		if _, err := s.takeSuspended(n, false); err != nil {
			return err
		}
		if saved == decide.RetireAndRequeue {
			s.sched.Add(n)
			return nil
		}
		doc, err := s.store.Load(n)
		if err != nil {
			return err
		}
		o.Ledger, o.Suspended = doc.Ledger, nil
	}
	if err := s.considerPlanningTrial(ctx, &o, act, doc, v.PR != nil); err != nil {
		return err
	}

	s.mu.Lock()
	wake := s.board.Settle(s.viewLocked(), lane.Outcome{
		Issue:      n,
		HasPR:      o.PR != nil,
		CapWait:    act.Cause == decide.WaitOpenPRs,
		PlanWait:   act.Cause == decide.WaitPlannedAhead,
		Implements: act.Kind == decide.ActImplement,
		Resumes:    decide.ContinuesImplementation(o.Suspended),
		OpensPR:    act.Kind == decide.ActOpenPR,
		Blocked:    len(o.BlockedBy) > 0,
		P0:         o.Place.P0,
		Explicit:   backlog.ExplicitPriority(o.Issue),
	})
	s.setProgressLocked(n, o.NeedsPlannerRun())
	s.wakeLocked(wake)
	s.life.noteBuild(n, o.NeedsBuild != nil)
	s.mu.Unlock()
	shown := decide.ShownStage(o.Facts, act)
	if act.Kind == decide.ActEscalate && s.cascade().Rules.Diagnosable(o.Facts, act.Statement.Cause) {
		shown = decide.ShownStage(o.Facts, decide.Action{Kind: decide.ActDiagnose})
	}
	defer func() {
		unlockStep()
		if o.Held() {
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
		if o.Issue.State == "open" {
			s.display.ShowPullRequest(ctx, o.Issue, o.PR)
		}
	}
	if s.setStatus(o, act) {
		// Waiting and nothing to do are observations; every other step is work.
		level := slog.LevelInfo
		if act.Kind == decide.ActNone || act.Kind == decide.ActWait {
			level = slog.LevelDebug
		}
		s.log.Log(ctx, level, "next step", "issue", n, "action", act.Kind.String(), "reason", act.Reason)
	}

	start := func(kind string, run func(context.Context, *attempt.Job) error) error {
		need = sched.JobSlot
		return s.start(ctx, o, act, kind, run)
	}
	hold := func(st ledger.Statement) error {
		if !s.cascade().Rules.Diagnosable(o.Facts, st.Cause) {
			shown = stage.ActionNeeded
			return s.handOver(ctx, o, st)
		}
		need = sched.JobSlot
		diagnose := decide.Action{Kind: decide.ActDiagnose, Reason: "find the cause: " + act.Reason, Job: s.jobs.Diagnose.With(decide.DiagnosisOrder(o.Facts, act, st))}
		shown = decide.ShownStage(o.Facts, diagnose)
		return s.start(ctx, o, diagnose, decide.JobName(o.Facts, diagnose.Kind), s.perform(diagnose.Job, o))
	}
	// holdFor takes the hold a completion returns.
	holdFor := func(st *ledger.Statement, err error) error {
		if err != nil || st == nil {
			return err
		}
		return hold(*st)
	}
	if act.Job != nil {
		run := s.perform(act.Job, o)
		if act.Free {
			return s.startFree(ctx, o, act, decide.JobName(o.Facts, act.Kind), run)
		}
		return start(decide.JobName(o.Facts, act.Kind), run)
	}
	switch act.Kind {
	case decide.ActNone, decide.ActWait:
		return nil
	case decide.ActAskMerge:
		return s.askMerge(ctx, o)
	case decide.ActRecordHold:
		return s.holds.Record(ctx, o.Snapshot)
	case decide.ActRelease:
		return s.holds.Release(ctx, o.Snapshot)
	case decide.ActEscalate:
		return hold(*act.Statement)
	case decide.ActApplyRequirement:
		held, err := s.judgments.Apply(ctx, o.Snapshot)
		if err != nil || held == nil {
			return err
		}
		return s.holds.Record(ctx, *held)
	case decide.ActUnblock:
		return s.applyUnblock(ctx, o, limits)
	case decide.ActApplyClosure:
		return s.applyClosure(ctx, o)
	case decide.ActMerge:
		// The step lock serializes merges. Each merge needs an observation
		// begun after the previous merge call, which may have landed even if
		// its response was lost. A fresh pass sees that the PR already merged.
		requested, err := s.delivery.Merge(ctx, n, o.PR)
		if requested {
			s.merges.Add(1)
		}
		if err != nil {
			return err
		}
		s.log.Info("merged", "issue", n, "pr", o.PR.Number, "head", issue.ShortSHA(o.PR.Head.SHA))
		s.requeueAfterMerge(n)
		return nil
	case decide.ActQueue:
		// Enqueue inline like a merge so GitHub receives PRs in reconcile order.
		if err := s.delivery.Enqueue(ctx, o.PR); err != nil {
			return err
		}
		s.log.Info("queued", "issue", n, "pr", o.PR.Number, "head", issue.ShortSHA(o.PR.Head.SHA))
		return nil
	case decide.ActRecordInterruption:
		return s.recordMergeInterruption(ctx, o)
	case decide.ActCloseParent:
		return s.parents.Close(ctx, o)
	case decide.ActCloseMet:
		return s.completer.Met(ctx, o)
	case decide.ActOpenPR:
		return s.delivery.Open(ctx, n, o.Facts)
	case decide.ActGroom:
		return holdFor(s.completer.Report(ctx, o))
	case decide.ActFileDrafts:
		return holdFor(s.completer.Merged(ctx, o))
	case decide.ActPlanStop:
		return s.planStop(ctx, o, act)
	}
	return fmt.Errorf("unhandled action %v", act.Kind)
}

// start runs a job once it can take a slot. Until then the issue waits: when
// a free slot is meant for it the queue hands it out next, and it is observed
// again before admission.
func (s *Kindling) start(ctx context.Context, o observe.Observation, act decide.Action, kind string, run func(context.Context, *attempt.Job) error) error {
	return s.launch(ctx, o, act, kind, true, run)
}

// startFree runs a job that holds no slot; it takes one only around the agent
// attempts it makes, through WithSlot.
func (s *Kindling) startFree(ctx context.Context, o observe.Observation, act decide.Action, kind string, run func(context.Context, *attempt.Job) error) error {
	return s.launch(ctx, o, act, kind, false, run)
}

func (s *Kindling) launch(ctx context.Context, o observe.Observation, act decide.Action, kind string, slot bool, run func(context.Context, *attempt.Job) error) error {
	n := o.Issue.Number

	// mu is held from the check of the cap until the lane and running record the
	// job, so that no other issue takes the same place under the cap, and nobody
	// sees a started job without its slot.
	s.mu.Lock()
	if !s.life.admits() || ctx.Err() != nil || !s.poll.admits(n) {
		s.mu.Unlock()
		return nil
	}
	firstImplementation := act.Kind == decide.ActImplement && o.PR == nil
	if firstImplementation {
		o.Place.OpenPRs = s.board.Count(n)
		if wait, capped := decide.AtCap(o.Facts, s.config().Limits); capped {
			s.board.MarkCapped(n)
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
		wake := s.board.Claim(s.viewLocked(), n)
		s.setProgressLocked(n, false)
		s.wakeLocked(wake)
	}
	head := o.BranchHead
	if o.PR != nil {
		head = o.PR.Head.SHA
	}
	remainder := o.Ledger.CeilingRemainder() != nil
	j := &attempt.Job{Issue: n, Slotted: slot, Recovery: act.Recovery, Remainder: remainder, AtCeiling: o.Spend.Outcome == issues.AtCeiling || act.AtCeiling || act.Recovery || act.Restricted || remainder, Stage: decide.ShownStage(o.Facts, act), Kind: kind, Started: time.Now(), Risky: o.SpendRisky, Suspension: issue.SuspendedJob{Kind: kind, Expected: head}}
	j.Delivery = act.Delivery
	j.Record = spend.For(s.store, n).WithDelivery(o.Snapshot)
	j.VerifyGrant = func(ctx context.Context, a *ledger.Attempt) (jobs.GrantFacts, error) {
		return s.verifyDeliveryGrant(ctx, o, a)
	}
	s.running[n] = j
	s.inflight.Add(1)
	// A job changes what the issue's next step depends on. It requeues the
	// issue when it succeeds; when it fails, the next resync must retry it.
	s.revisit.Forget(n)
	s.mu.Unlock()
	s.setStatus(o, act)

	go func() {
		defer s.inflight.Done()
		err := s.restoreSuspended(ctx, j, o.Suspended)
		if err == nil {
			err = ctx.Err()
		}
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
			outcome, detail := jobs.Disposition(ctx, err)
			if hard := jobs.HardContext(ctx); jobs.Draining(ctx) {
				detail = issue.DrainStopDetail
				if suspendErr := s.suspendJob(hard, j); suspendErr == nil {
					settle = false
				} else {
					s.log.Warn("save suspended job", "issue", n, "job", kind, "err", suspendErr)
				}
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
		if err != nil && (!jobs.Stopping(ctx, err) || errors.Is(err, jobs.ErrGrantObservation)) {
			s.log.Error("job failed", "issue", n, "job", kind, "err", err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.running, n)
		requeue := err == nil || errors.Is(err, jobs.ErrSpendCap) || errors.Is(err, issue.ErrDiagnosisReobserve) ||
			errors.Is(err, issue.ErrDeliveryReobserve) || errors.Is(err, errCeilingReobserve)
		if requeue && o.PR == nil {
			// Offer the freed slot using the plan in force after the job
			// and the place it still holds while delivery is pending.
			doc, err := s.store.Read(n)
			if err == nil {
				s.setProgressLocked(n, s.reader.Planning(o.Issue, doc).NeedsPlannerRun())
			} else {
				s.log.Error("read issue state after job", "issue", n, "err", err)
			}
		}
		// A draining kindling takes no further step, so nothing is requeued;
		// the next run reads the issue's state from GitHub and the store.
		s.sched.End(n, requeue)
	}()
	return nil
}

func (s *Kindling) verifyDeliveryGrant(ctx context.Context, o observe.Observation, a *ledger.Attempt) (jobs.GrantFacts, error) {
	if o.PR == nil {
		return jobs.GrantFacts{}, issue.ErrDeliveryReobserve
	}
	source := ledger.ScopeSource{Target: o.PR.Base.Ref}
	if step := a.DeliveryGrant; step != nil {
		source.Issue, source.PR, source.Head = step.Binding.Scope, step.Binding.PR, step.Binding.Head
	} else if target := a.TriageTarget; target != nil {
		source.Issue, source.PR, source.Head = target.SourceScope, target.PR, target.Head
	}
	live, err := s.gh.Observe(ctx, o.Issue.Number, issue.BranchName(o.Issue.Number))
	if err != nil {
		return jobs.GrantFacts{}, fmt.Errorf("%w: %w", jobs.ErrGrantObservation, err)
	}
	if !issue.MatchesLiveDiagnosisSource(live, source) || live.BranchHead != source.Head {
		return jobs.GrantFacts{}, issue.ErrDeliveryReobserve
	}
	if o.BlockedBy, err = s.reader.DeliveryBlockers(ctx, live, o.Ledger); err != nil {
		return jobs.GrantFacts{}, fmt.Errorf("%w: %w", jobs.ErrGrantObservation, err)
	}
	blocked := len(o.BlockedBy) > 0
	if blocked && (o.WaitsOnBlockers() || o.Design() || o.Spike()) {
		return jobs.GrantFacts{}, issue.ErrDeliveryReobserve
	}
	return jobs.GrantFacts{Risky: s.reader.RiskLabelled(live.Issue, live.PR), Blocked: blocked}, nil
}

// An admitted issue can outlive selection. Maintain an existing hold and the
// PR label projection, and release retained refused filings when the hold ends.
func (s *Kindling) reconcileUnselected(ctx context.Context, v github.Observation, doc issue.Document, refusedHome bool) error {
	if !s.works.Selects(v.Issue) || doc.Ledger.Raised() {
		return nil
	}
	o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: v.Issue, PR: v.PR, Ledger: doc.Ledger}}}
	var err error
	if o.RecordedPRHeld, err = s.reader.RecordedPRHeld(ctx, v, doc.Ledger); err != nil {
		return err
	}
	switch {
	case o.NeedsHoldPR():
		return s.holds.Record(ctx, o.Snapshot)
	case o.Held():
		return nil
	case refusedHome && o.Ledger.Escalated():
		return s.holds.Release(ctx, o.Snapshot)
	case o.PR != nil:
		o.LabelCopies = doc.PullRequests[o.PR.Number].Labels
		return s.labels.Mirror(ctx, o)
	}
	return nil
}

// askMerge takes the PR out of draft and asks the maintainer to approve it,
// with a new comment so that they are notified. derive calls for it only while
// the store holds no request for the head's change, which detects a repeat.
func (s *Kindling) askMerge(ctx context.Context, o observe.Observation) error {
	if o.PR.Draft {
		if err := s.gh.MarkReady(ctx, o.PR.Number); err != nil {
			return err
		}
	}
	request := issue.Ready{Author: o.Ledger.AuthorStarted(o.PR.Head.SHA, o.AuthorRole()), PlanStarted: o.PlanScope(), Change: o.Change}
	var reviewer string
	if o.Review != nil {
		reviewer = o.Review.Profile
	}
	s.log.Info("ready for the maintainer to approve", "issue", o.Issue.Number, "pr", o.PR.Number)
	return s.publisher.MergeRequest(ctx, o.Issue.Number, o.PR.Number, request, reviewer, o.Own)
}
