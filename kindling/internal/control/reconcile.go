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

	shared "github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const repeatPushTimeout = time.Minute

// reconcile takes at most one step for an issue. It never waits on a job: a
// job runs in its own goroutine and requeues the issue when it ends.
func (s *Kindling) reconcile(ctx context.Context, n int) error {
	var requestedSlot, keepClaim bool
	defer func() { s.endPass(n, requestedSlot, keepClaim) }()

	s.mu.Lock()
	selected := s.selected
	if j := s.running[n]; j != nil {
		s.mu.Unlock()
		if selected == nil || selected[n] {
			s.showRunningIssueStage(ctx, n, j.stage)
		}
		return nil
	}
	s.mu.Unlock()

	merges := s.merges.Load()
	dependencyWrites := s.dependencyWrites.Load()
	v, err := s.gh.Observe(ctx, n, branchName(n))
	if err != nil {
		return err
	}
	doc, err := s.store.load(n)
	if err != nil {
		return err
	}
	membership, err := s.store.membership()
	if err != nil {
		return err
	}
	if s.unverifiedDraft(v.Issue, membership) {
		return nil
	}
	// Retire joined epics once closure is observed, including a manual
	// close or a close response lost before the claim was released.
	claimed, joined := membership.joined[n]
	if joined && v.Issue.State == "closed" {
		return s.finishEpicClose(v.Issue)
	}
	if claimed {
		if s.selects(v.Issue) && !held(v.Issue, v.PR) && !doc.Ledger.escalated() && isParent(v.Issue) {
			// Resume before publishing pending displays: the closing account
			// may describe membership that changed since an interrupted write.
			return s.closeParent(ctx, observed{issue: v.Issue})
		}
		if err := s.store.releaseEpic(n, false); err != nil {
			return err
		}
	}

	if selected != nil && !selected[n] {
		return s.reconcileUnselected(ctx, v, doc, membership.refusedHomes[n])
	}
	if head, pending := doc.pendingHead(); pending {
		// The recorded head on the branch or PR means the push landed. The
		// lease on Expected prevents a repeat from overwriting another head.
		// A saved error means GitHub or Git answered, so observe and settle.
		landed := v.BranchHead == head || v.PR != nil && v.PR.Head.SHA == head
		if !landed && doc.Push.Error == "" && v.Issue.State == "open" && !held(v.Issue, v.PR) && v.BranchHead == doc.Push.Expected {
			pushCtx, cancel := context.WithTimeout(ctx, repeatPushTimeout)
			err := s.pushPending(pushCtx, nil, n)
			cancel()
			if err != nil {
				return err
			}
			// Observe the new head before publishing or taking another step.
			s.queue.add(n)
			keepClaim = true
			return nil
		}
		if err := s.settlePush(ctx, n, landed); err != nil {
			return err
		}
		doc, err = s.store.load(n)
		if err != nil {
			return err
		}
	}
	if err := s.recoverCompletion(ctx, v, &doc); err != nil {
		return err
	}
	if v.Issue.State != "open" && doc.Suspended != nil {
		if _, err := s.store.takeSuspended(n, false); err != nil {
			return err
		}
	}
	if v.Issue.State == "open" && doc.Ledger.raised() {
		s.mu.Lock()
		delete(s.heldPlans, n)
		s.removeReadyImplementationLocked(n)
		s.releaseImplementationLocked(n)
		s.mu.Unlock()
		return s.finishHold(ctx, v.Issue, v.PR)
	}
	if err := s.publishPending(ctx, n); err != nil {
		return err
	}
	doc, err = s.store.load(n)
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
	if selected != nil && !s.selects(o.issue) {
		return nil
	}
	if err := s.recoverArchitectureRecords(ctx, o, doc); err != nil {
		return err
	}
	// Finish an interrupted handoff even when the source has already closed.
	if o.unfinishedFiling() && o.ledger.raised() {
		return s.finishHold(ctx, o.issue, o.pr)
	}
	// A split marker only schedules a pass. The ledger decides whether
	// to finish that split or merely retry cleanup after its terminal write.
	if last := o.ledger.last(); o.issue.State == "open" && last != nil && o.ledger.pendingCeilingSplit() == nil &&
		(last.Outcome == outcomeReplanned || last.Outcome == outcomeRefused || last.Outcome == outcomeEscalated || last.Outcome == outcomeReleased) &&
		strings.Contains(o.issue.Body, markerPrefix(kindSplit)) {
		if err := s.clearSplitMarker(ctx, n); err != nil {
			return err
		}
	}
	if o.suspended != nil || o.pr != nil || len(o.ledger.Attempts) > 0 {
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
	act := derive(o, limits)
	if act.kind == actJudgeRequirement && len(s.config().Roles[config.RoleRequirementJudge].Profiles) == 0 {
		act.kind = actEscalate
		act.statement.Blocks += "\n\nNo Requirement judge profile is available."
	}
	if act.kind == actDiagnose {
		if _, enabled := s.config().Roles[config.RoleDiagnoser]; !enabled {
			act.kind = actEscalate
			act.statement.Blocks += "\n\nThe diagnoser is disabled."
		}
	}
	if (o.design() || o.spike()) && len(o.blockedBy) > 0 {
		switch act.kind {
		case actImplement, actFix, actRebase, actTriage, actPlan, actReview, actRecheck, actJudgeRisk, actNits:
			act = awaitBlockers(o)
		}
	}
	if act.kind == actMerge && s.merges.Load() != merges {
		s.queue.add(n)
		act = action{kind: actWait, waitStage: prStage(o, act), reason: "the default branch moved during this pass"}
	}
	// An action needs an observation begun after the last dependency link write,
	// since the link may block the issue directly or through an ancestor.
	if act.kind != actNone && act.kind != actWait && s.dependencyWrites.Load() != dependencyWrites {
		s.log.Debug("requeue after dependency link write", "issue", n)
		s.queue.add(n)
		keepClaim = true
		return nil
	}
	act = s.preferReadyOverlap(ctx, o, act)
	if o.suspended != nil {
		// Restricted triage cannot adopt an ordinary triager's saved run,
		// even on the same head. Settle that identity before admission.
		if act.restricted && len(o.suspended.Attempts) > 0 &&
			o.suspended.Attempts[0].Attempt.Purpose != purposeCeilingTriage {
			if _, err := s.store.takeSuspended(n, false); err != nil {
				return err
			}
			s.queue.add(n)
			return nil
		}
		switch act.kind {
		case actEscalate:
			if act.statement.Cause != causeSpend && act.statement.Cause != causeCeiling {
				break
			}
			if _, err := s.store.takeSuspended(n, false); err != nil {
				return err
			}
			doc, err := s.store.load(n)
			if err != nil {
				return err
			}
			o.ledger, o.suspended = doc.Ledger, nil
		case actFileDrafts, actGroom:
			// Filing may still need the diagnosis that suspended during filing.
			if o.suspended.Kind == "diagnosis" {
				break
			}
			fallthrough
		case actMerge, actQueue, actCloseMet, actCloseParent, actApplyClosure:
			if _, err := s.store.takeSuspended(n, false); err != nil {
				return err
			}
			doc, err := s.store.load(n)
			if err != nil {
				return err
			}
			o.ledger, o.suspended = doc.Ledger, nil
		}
	}

	capWait, atLimit := atCap(o, s.config().Limits)
	planWait, planningHeld := atPlannedAhead(o, limits)
	capped := atLimit && o.pr == nil && act == capWait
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
			s.heldPlans = map[int]priority{}
		}
		explicit := explicitPriority(o.issue)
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
	stage := prStage(o, act)
	if act.kind == actEscalate && s.diagnosable(o, act.statement.Cause) {
		stage = prStage(o, action{kind: actDiagnose})
	}
	defer func() {
		unlockStep()
		if o.held() {
			return
		}
		s.mu.Lock()
		waiting := requestedSlot && s.waiting[n] || s.hasSlotClaimLocked(n)
		s.mu.Unlock()
		switch o.issue.State {
		case "closed":
			s.showIssueStatus(ctx, n, statusDone)
		default:
			s.showIssueStage(ctx, n, stage, waiting)
		}
	}()
	if o.pr != nil && o.pr.State == "open" && !o.pr.Merged {
		// The display is best effort. The next observation repairs a partial update.
		if err := s.showStage(ctx, o.pr, stage); err != nil {
			s.log.Warn("show pull request stage", "pr", o.pr.Number, "err", err)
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

	start := func(kind string, run func(context.Context, *job) error) error {
		requestedSlot = true
		return s.start(ctx, o, act, kind, run)
	}
	hold := func(st Statement) error {
		if !s.diagnosable(o, st.Cause) {
			stage = "Action needed"
			return s.handOver(ctx, o, st)
		}
		requestedSlot = true
		diagnose := action{kind: actDiagnose, reason: "find the cause: " + act.reason}
		stage = prStage(o, diagnose)
		return s.start(ctx, o, diagnose, "diagnosis", s.perform(s.diagnose.with(diagnoseOrder{stop: st}), o))
	}
	switch act.kind {
	case actNone, actWait:
		return nil
	case actAskMerge:
		return s.askMerge(ctx, o)
	case actRecordHold:
		return s.recordHold(ctx, o)
	case actRelease:
		return s.release(ctx, o)
	case actEscalate:
		return hold(*act.statement)
	case actJudgeRequirement:
		return start("requirement judge", func(ctx context.Context, j *job) error { return s.judgeRequirement(ctx, j, o) })
	case actApplyRequirement:
		return s.applyRequirement(ctx, o)
	case actDiagnose:
		return start("diagnosis", s.perform(s.diagnose.with(diagnoseOrder{stop: *act.statement, ceiling: act.ceiling}), o))
	case actUnblock:
		return s.unblock(ctx, o, limits)
	case actAssessEpicSplit:
		return start("epic split designer", func(ctx context.Context, j *job) error { return s.assessEpicSplit(ctx, j, o) })
	case actAssessClosure:
		return start("closure designer", func(ctx context.Context, j *job) error { return s.assessClosure(ctx, j, o) })
	case actApplyClosure:
		return s.applyClosure(ctx, o)
	case actTriage:
		return start("triage", func(ctx context.Context, j *job) error { return s.triageJob(ctx, j, o, act) })
	case actMerge:
		// The step lock serializes merges. Each merge needs an observation
		// begun after the previous merge call, which may have landed even if
		// its response was lost. A fresh pass sees that the PR already merged.
		if o.pr.Draft {
			if err := s.gh.MarkReady(ctx, o.pr.Number); err != nil {
				return err
			}
		}
		msg, err := s.gh.CommitMessage(ctx, o.pr.Head.SHA)
		if err != nil {
			return err
		}
		title, body := squashMessage(msg, n, o.pr.Number)
		err = s.gh.Merge(ctx, o.pr.Number, o.pr.Head.SHA, title, body)
		s.merges.Add(1)
		if err != nil {
			return err
		}
		s.log.Info("merged", "issue", n, "pr", o.pr.Number, "head", shortSHA(o.pr.Head.SHA))
		s.requeueAfterMerge(n)
		return nil
	case actQueue:
		if o.pr.Draft {
			if err := s.gh.MarkReady(ctx, o.pr.Number); err != nil {
				return err
			}
		}
		// Enqueue inline like a merge so GitHub receives PRs in reconcile order.
		// This pass read isInMergeQueue as false. After a lost response the
		// next pass reads it as true, and GitHub refuses a duplicate entry.
		if err := s.gh.Enqueue(ctx, o.pr.Number, o.pr.Head.SHA); err != nil {
			return err
		}
		s.log.Info("queued", "issue", n, "pr", o.pr.Number, "head", shortSHA(o.pr.Head.SHA))
		return nil
	case actRecordInterruption:
		return s.recordMergeInterruption(ctx, o)
	case actCloseParent:
		return s.closeParent(ctx, o)
	case actCloseMet:
		return s.closeMet(ctx, o)
	case actOpenPR:
		head := o.branchHead
		var title, summary, keptHead string
		a := o.pendingKeptUpdate()
		if a != nil {
			head, keptHead = a.Head, a.Head
		} else {
			a = o.ledger.lastAuthor(o.authorRole()) // the delivery that holds the branch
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
			title = deliveryPRTitle(msg)
		}
		return s.ensurePR(ctx, nil, o, title, summary, keptHead)
	case actGroom:
		return s.groom(ctx, o, hold)
	case actFileDrafts:
		return s.fileMerged(ctx, o, hold)
	case actImplement:
		return start(actImplement.String(), func(ctx context.Context, j *job) error { return s.implementJob(ctx, j, o, act) })
	case actScout:
		return start("scout", s.perform(s.scout.with(*act.scout), o))
	case actArchReview:
		profile, err := s.independentProfile(o, config.RoleArchitecture, o.ledger.lastProfile(config.RoleArchitecture))
		if err != nil {
			return err
		}
		return start("architecture", func(ctx context.Context, j *job) error { return s.archReviewJob(ctx, j, o, profile) })
	case actReview:
		role := o.reviewRole()
		risky := role == config.RoleRiskyReviewer
		previous := ""
		if o.latestReview != nil && o.latestReview.Risky == risky {
			previous = o.latestReview.Profile
		}
		profile, err := s.independentProfile(o, role, previous)
		if err != nil {
			return err
		}
		kind := "review"
		if risky {
			kind = "risky-review"
		}
		checker, err := s.independentProfile(o, config.RoleChecker, o.ledger.lastProfile(config.RoleChecker))
		if err != nil {
			return err
		}
		return start(kind, func(ctx context.Context, j *job) error { return s.review(ctx, j, o, profile, checker) })
	case actJudgeRisk:
		return start("risk", s.perform(s.risk, o))
	case actFix:
		return start("fix", func(ctx context.Context, j *job) error { return s.fixChecksJob(ctx, j, o, act) })
	case actRebase:
		return s.startFree(ctx, o, act, "rebase", func(ctx context.Context, j *job) error { return s.rebaseJob(ctx, j, o, act) })
	case actNits:
		return start("nits", func(ctx context.Context, j *job) error { return s.nitJob(ctx, j, o) })
	case actRestoreNits:
		return s.startFree(ctx, o, act, "restore-nits", func(ctx context.Context, j *job) error { return s.restoreNits(ctx, j, o) })
	case actRecheck:
		profile, err := s.independentProfile(o, config.RoleRechecker, o.ledger.lastProfile(config.RoleRechecker))
		if err != nil {
			return err
		}
		return start("recheck", func(ctx context.Context, j *job) error { return s.recheck(ctx, j, o, profile) })
	case actPlan:
		return start("plan", func(ctx context.Context, j *job) error { return s.planJob(ctx, j, o) })
	case actPlanStop:
		return s.planStop(ctx, o, act)
	}
	return fmt.Errorf("unhandled action %v", act.kind)
}

// independentProfile picks the profile of a role that judges the pull request's
// head, preferring a family other than that of whoever wrote it.
func (s *Kindling) independentProfile(o observed, role, previous string) (string, error) {
	return shared.SelectIndependent(s.config().Roles[role].Profiles, o.ledger.writer(o.pr.Head.SHA), previous, s.family)
}

func (s *Kindling) familyRelation(writer *string, profile string) (relation, author string) {
	switch shared.RelateFamilies(writer, profile, s.family) {
	case shared.SameFamily:
		return "same", *writer
	case shared.AuthorUnknown:
		return "unknown", *writer
	default:
		return "", ""
	}
}

// endPass updates which issues contend for slots. A finished job and a pass
// that asked for no slot stop contending. A pass that queues a repeat before
// it knows the issue's next step leaves any existing claim as it found it.
// The dispatcher keeps the issue current until it has settled the pass result.
func (s *Kindling) endPass(n int, requestedSlot, keepClaim bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !keepClaim {
		if !requestedSlot {
			delete(s.waiting, n)
		}
		delete(s.returning, n)
	}
	s.grantLocked()
}

// start runs a job once it can take a slot. Until then the issue waits: when
// a free slot is meant for it the queue hands it out next, and it is observed
// again before admission.
func (s *Kindling) start(ctx context.Context, o observed, act action, kind string, run func(context.Context, *job) error) error {
	return s.launch(ctx, o, act, kind, true, run)
}

// startFree runs a job that holds no slot; it takes one only around the agent
// attempts it makes, through withSlot.
func (s *Kindling) startFree(ctx context.Context, o observed, act action, kind string, run func(context.Context, *job) error) error {
	return s.launch(ctx, o, act, kind, false, run)
}

func (s *Kindling) launch(ctx context.Context, o observed, act action, kind string, slot bool, run func(context.Context, *job) error) error {
	n := o.issue.Number

	// The slot is tried under mu, which a finishing job also holds while it frees
	// its slot and offers it, so an issue cannot record itself as waiting after
	// the offer that would have queued it.
	s.mu.Lock()
	if s.draining || s.switching || ctx.Err() != nil || (s.selected != nil && !s.selected[n]) {
		s.mu.Unlock()
		return nil
	}
	firstImplementation := act.kind == actImplement && o.pr == nil
	if firstImplementation {
		o.openPRs = s.countLaneLocked(n)
		if wait, capped := atCap(o, s.config().Limits); capped {
			s.markCappedLocked(n)
			delete(s.waiting, n)
			s.mu.Unlock()
			s.setStatus(o, wait)
			return nil
		}
	}
	if slot {
		// A free slot is left to the contenders that rank ahead of n. The queue
		// hands them out next, and n is offered the slot if they leave it.
		if !s.mayTakeSlotLocked(n, s.contendersLocked()) {
			already := s.waiting[n]
			s.waiting[n] = true
			s.grantLocked()
			s.mu.Unlock()
			if !already {
				s.log.Debug("no free slot", "issue", n, "job", kind)
			}
			return nil
		}
		delete(s.waiting, n)
		s.holdLocked(n)
	}
	if firstImplementation {
		s.setLaneLocked(n, laneEntry{owned: true})
		s.removeReadyImplementationLocked(n)
	}
	head := o.branchHead
	if o.pr != nil {
		head = o.pr.Head.SHA
	}
	remainder := o.ledger.ceilingRemainder() != nil
	j := &job{issue: n, slotted: slot, recovery: act.recovery, remainder: remainder, atCeiling: o.spend.outcome == issues.AtCeiling || act.ceiling != nil || act.recovery || act.restricted || remainder, stage: prStage(o, act), Kind: kind, Started: time.Now(), risky: o.spend.risky, snapshot: suspendedJob{Kind: kind, Expected: head}}
	s.running[n] = j
	// A job changes what the issue's next step depends on. It requeues the
	// issue when it succeeds; when it fails, the next resync must retry it.
	delete(s.seen, n)
	s.mu.Unlock()
	s.setStatus(o, act)

	s.jobs.Add(1)
	go func() {
		defer s.jobs.Done()
		err := s.restoreSuspended(ctx, j, o.suspended)
		if err == nil {
			err = run(ctx, j)
		}
		// Reconcile skips this issue until all local attempt writes finish.
		// A job can settle only the checkpoints it wrote. If a previous job
		// could not write its settlement, startup will recover its record.
		attempts := j.checkpoints()
		_, resumed := j.resumedWork()
		if len(attempts) > 0 && (err != nil || ctx.Err() != nil || resumed) {
			settle := true
			outcome, detail := outcomeStopped, "operator stopped kindling"
			if errors.Is(err, errSwitching) {
				detail = switchStopDetail
				if suspendErr := s.suspendJob(ctx, j); suspendErr == nil {
					settle = false
				} else {
					s.log.Warn("save suspended job", "issue", n, "job", kind, "err", suspendErr)
				}
			} else if err != nil && !stopping(ctx, err) {
				outcome, detail = outcomeFailed, err.Error()
			} else if errors.Is(err, errSpendCap) {
				detail = errSpendCap.Error()
			}
			if err == nil && ctx.Err() == nil {
				// A resumed job can take a different path after rechecking. Any
				// checkpoints it did not finish are uncharged stops with spend.
				detail = switchStopDetail
			}
			if settle {
				if _, settleErr := s.store.settleRunning(n, attempts, outcome, detail); settleErr != nil {
					s.log.Error("settle running attempts", "issue", n, "job", kind, "err", settleErr)
					err = errors.Join(err, settleErr)
				}
			}
		}
		if err != nil && !stopping(ctx, err) {
			s.log.Error("job failed", "issue", n, "job", kind, "err", err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.running, n)
		// A draining kindling takes no further step, so nothing is requeued;
		// the next run reads the issue's state from GitHub and the store.
		requeue := !s.draining && (err == nil || errors.Is(err, errSpendCap) || errors.Is(err, errCeilingReobserve))
		if requeue {
			// Until its next step is known the issue contends for a free slot, the
			// one it frees included, so that started work goes on to its next
			// job unless a better-ranked issue waits.
			s.returning[n] = true
		}
		if slot {
			s.releaseLocked(n)
		}
		if requeue {
			s.queue.prefer(n)
		}
	}()
	return nil
}

// closeParent claims the issue before refreshing membership. The claim
// survives an interrupted close, and every retry observes the state before
// publishing the keyed comment or closing the issue.
func (s *Kindling) closeParent(ctx context.Context, o observed) error {
	n := o.issue.Number
	mark, err := s.originOf(o.issue)
	if err != nil {
		return err
	}
	claimed, err := s.store.claimEpic(n, mark)
	if err != nil || !claimed {
		return err
	}
	v, err := s.gh.Observe(ctx, n, branchName(n))
	if err != nil {
		return err
	}
	if v.Issue.State == "closed" {
		return s.finishEpicClose(v.Issue)
	}
	o.issue, o.pr = v.Issue, v.PR
	if !isParent(o.issue) || !s.selects(o.issue) || o.held() {
		return s.store.releaseEpic(n, false)
	}
	if err := s.observeSubIssues(ctx, &o); err != nil {
		return err
	}
	if parent(o).kind != actCloseParent {
		return s.store.releaseEpic(n, false)
	}
	var b strings.Builder
	b.WriteString("Every direct sub-issue is closed, so kindling closes this issue:\n\n")
	for _, sub := range o.subIssues {
		repo := s.gh.RepositoryOf(sub)
		if strings.EqualFold(repo, s.gh.Repo) {
			repo = ""
		}
		fmt.Fprintf(&b, "- %s#%d %s\n", repo, sub.Number, neutralise(oneLine(sub.Title, 200)))
	}
	if err := s.publishClosing(ctx, n, b.String(), nil, nil); err != nil {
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
	if err := s.store.releaseEpic(i.Number, true); err != nil {
		return err
	}
	if n := s.gh.ParentOf(i); n != 0 {
		s.queue.add(n)
	}
	return nil
}

// showMaintainerMerge makes the PR's label agree with its changed paths. Both
// writes are already-set safe. A held issue is left alone.
func (s *Kindling) showMaintainerMerge(ctx context.Context, o observed) error {
	if !o.labelsReconcilable() {
		return nil
	}
	labelled := o.pr.HasLabel(labelMaintainerMerge)
	switch {
	case len(o.own) > 0 && !labelled:
		return s.gh.AddLabel(ctx, o.pr.Number, labelMaintainerMerge)
	case len(o.own) == 0 && labelled:
		return s.gh.RemoveLabel(ctx, o.pr.Number, labelMaintainerMerge)
	}
	return nil
}

// An admitted issue can outlive selection. Maintain an existing hold and the
// PR label projection, and release retained refused filings when the hold ends.
func (s *Kindling) reconcileUnselected(ctx context.Context, v github.Observation, doc issueDocument, refusedHome bool) error {
	if !s.selects(v.Issue) || doc.Ledger.raised() {
		return nil
	}
	o := observed{issue: v.Issue, pr: v.PR, ledger: doc.Ledger}
	var err error
	if o.recordedPRHeld, err = s.recordedPRHeld(ctx, v, doc.Ledger); err != nil {
		return err
	}
	switch {
	case o.needsHoldPR():
		return s.recordHold(ctx, o)
	case o.held():
		return nil
	case refusedHome && o.ledger.escalated():
		return s.release(ctx, o)
	case o.pr != nil && o.canShowPRLabels():
		o.labelCopies = doc.PullRequests[o.pr.Number].Labels
		return s.mirrorLabels(ctx, o)
	}
	return nil
}

// Reconcile labels only on an open PR of an open, unheld issue.
func (o observed) labelsReconcilable() bool {
	return o.issue.State == "open" && !o.held() && o.pr != nil && o.pr.State == "open"
}

// Defer label displays while a decision may dispose of the pull request.
func (o observed) canShowPRLabels() bool {
	pendingTriage := o.ledger.last()
	decision, _ := o.pendingClosure()
	return decision == nil && (pendingTriage == nil || pendingTriage.Triage == nil || !pendingTriage.Triage.replans())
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
	desired := areaLabels(o.issue)
	for _, label := range []string{labelTask, labelEpic, labelBug, issues.DesignLabel, issues.DesignKind, issues.SpikeLabel} {
		if label != "" && o.issue.HasLabel(label) && !strings.HasPrefix(label, "kindling/") &&
			!strings.HasPrefix(label, labelPriorityPrefix) && !slices.Contains(desired, label) {
			desired = append(desired, label)
		}
	}
	for _, label := range desired {
		if o.pr.HasLabel(label) {
			continue
		}
		if !slices.Contains(o.labelCopies, label) {
			if err := s.store.edit(o.issue.Number, func(d *issueDocument) {
				d.editPR(o.pr.Number, func(p *pullRequestRecords) { p.Labels = append(p.Labels, label) })
			}); err != nil {
				return err
			}
		}
		if err := s.gh.AddLabel(ctx, o.pr.Number, label); err != nil {
			return err
		}
	}
	var latestLabelActors map[string]string
	for _, label := range o.labelCopies {
		if slices.Contains(desired, label) {
			continue
		}
		if o.pr.HasLabel(label) {
			if latestLabelActors == nil {
				events, err := s.gh.IssueEvents(ctx, o.pr.Number)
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
				if err := s.gh.RemoveLabel(ctx, o.pr.Number, label); err != nil {
					return err
				}
			}
		}
		if err := s.store.edit(o.issue.Number, func(d *issueDocument) {
			d.editPR(o.pr.Number, func(p *pullRequestRecords) {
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
	if o.issue.FieldOption(priorityField) == "" && slices.ContainsFunc(o.issue.FieldValues, func(v github.IssueFieldValue) bool {
		return v.FieldName == "" && v.Option != nil
	}) {
		return nil
	}
	want := explicitPriority(o.issue)
	for option := p3; option <= p0; option++ {
		label := labelPriorityPrefix + priorityOptions[option]
		if option != want && o.pr.HasLabel(label) {
			if err := s.gh.RemoveLabel(ctx, o.pr.Number, label); err != nil {
				return err
			}
		}
	}
	if want != unprioritised {
		label := labelPriorityPrefix + priorityOptions[want]
		if !o.pr.HasLabel(label) {
			return s.gh.AddLabel(ctx, o.pr.Number, label)
		}
	}
	return nil
}

// askMerge takes the PR out of draft and asks the maintainer to approve it,
// with a new comment so that they are notified. derive calls for it only while
// the store holds no request for the head's change, which detects a repeat. The
// comment names no head, so it stays true across rebases that keep the change.
func (s *Kindling) askMerge(ctx context.Context, o observed) error {
	if o.pr.Draft {
		if err := s.gh.MarkReady(ctx, o.pr.Number); err != nil {
			return err
		}
	}
	request := ready{Author: o.ledger.authorStarted(o.pr.Head.SHA, o.authorRole()), PlanStarted: o.planScope(), Change: o.change}
	approval := "approved"
	if o.review != nil {
		approval = "approved by `" + o.review.Profile + "`"
	}
	paths := make([]string, len(o.own))
	for i, p := range o.own {
		paths[i] = "`" + neutralise(p) + "`"
	}
	merge := fmt.Sprintf("Kindling closes #%d after the merge, once the issues the change drafts are filed.", o.issue.Number)
	body := fmt.Sprintf(`**This pull request changes kindling and is ready for your approval.** It is %s and green. It changes these paths of kindling's own: %s.

Kindling runs outside the sandbox, so a change to it needs your approval before it merges. Approve it with an approving review on this pull request, and kindling then merges it. Kindling keeps this pull request rebased, checked and reviewed meanwhile. A rebase that keeps the change keeps your approval and posts nothing here; a head whose change differs needs your approval again, which is asked for in a new comment.

To merge it yourself instead, squash-merge it:

    gh pr merge %d --repo %s --squash

%s For the change to take effect, stop kindling, rebuild it from the merged default branch as `+"`kindling/README.md`"+` says under "Running it", and start it again. To have it changed instead, request changes in a review, or say what to change in a comment on this pull request: either is taken as a change request and sent to the author.`, approval, strings.Join(paths, ", "), o.pr.Number, s.config().Repo, merge)
	s.log.Info("ready for the maintainer to approve", "issue", o.issue.Number, "pr", o.pr.Number)
	return s.recordDisplay(ctx, o.issue.Number, func(d *issueDocument) {
		d.editPR(o.pr.Number, func(p *pullRequestRecords) {
			addRecord(&p.MergeRequests, request, o.pr.Number, keyMarker(kindReady, request.key()), body)
		})
	})
}

// appendAttempt adds one line to the issue's ledger. The ledger is read again
// first, so it never overwrites an entry written since the job observed it.
// A reconcile pass has no job and passes nil for j.
func (s *Kindling) appendAttempt(ctx context.Context, j *job, n int, a Attempt) error {
	added, err := s.store.completeAttempt(n, a)
	if err != nil {
		return err
	}
	if !added {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	defer j.showStep(updatingGitHub)()
	return s.publishPending(ctx, n)
}

// editLedger applies an edit to the latest issue document before displaying it.
func (s *Kindling) editLedger(ctx context.Context, n int, edit func(*Ledger)) error {
	return s.recordDisplay(ctx, n, func(d *issueDocument) {
		edit(&d.Ledger)
		d.showLedger(n)
	})
}

// stateBlocked updates the singleton triage display at its recorded address.
func (s *Kindling) stateBlocked(ctx context.Context, n int, text string) error {
	marker, err := encodeMarker(kindBlocked, struct{}{})
	if err != nil {
		return err
	}
	return s.recordDisplay(ctx, n, func(d *issueDocument) {
		setDisplay(&d.Blocked, n, marker, text)
	})
}
