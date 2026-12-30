package control

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/spend"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
)

// observe reads everything derive needs from GitHub and one local issue snapshot.
func (s *Kindling) observe(ctx context.Context, n int) (Observation, error) {
	v, err := s.gh.Observe(ctx, n, issue.BranchName(n))
	if err != nil {
		return Observation{}, err
	}
	doc, err := s.store.Load(n)
	if err != nil {
		return Observation{}, err
	}
	return s.observeIssue(ctx, v, doc)
}

// A missing recorded issue is neither open nor completed. It neither blocks
// the source nor earns split credit.
func (s *Kindling) RecordedIssue(ctx context.Context, n int) (github.Issue, error) {
	ghIssue, err := s.gh.Issue(ctx, n)
	if github.IsNotFound(err) {
		return github.Issue{}, nil
	}
	return ghIssue, err
}

func (s *Kindling) observeIssue(ctx context.Context, v github.Observation, doc issue.Document) (Observation, error) {
	o, err := s.observeIssueState(ctx, v, doc)
	if err != nil {
		return o, err
	}
	// The spend class includes label marks even for designs and before a head exists.
	risk := s.config().Risk.Label
	risky := o.Risk.Risky() || risk != "" && (o.Issue.HasLabel(risk) || o.PR != nil && o.PR.HasLabel(risk))
	if !risky && o.PR != nil && o.PR.Merged && !o.Design() {
		risky, err = s.mergedSpendRisk(ctx, o)
		if err != nil {
			return o, err
		}
	}
	o.Spend, err = spend.Observe(s.store, o.Issue.Number, doc, s.config().Limits, risky)
	o.SpendRisky = risky
	if err != nil || o.Issue.State != "open" || o.Held() || o.Ledger.Escalated() || o.PR != nil && o.PR.Merged {
		return o, err
	}
	if o.Spend.Outcome == issues.AtCeiling {
		if grant, fault := o.LegacyCeilingFault(); grant != nil && grant.CeilingDiagnosis == nil {
			// Promote the old deferral once. The timestamp identifies the
			// same completed unblock across observation and restart.
			_, err = s.store.Update(o.Issue.Number, func(d *issue.Document) bool {
				for i := range d.Ledger.Attempts {
					a := &d.Ledger.Attempts[i]
					if a.Started.Equal(grant.Started) && a.CeilingDiagnosis == nil {
						a.CeilingDiagnosis = fault
						o.Ledger = d.Ledger
						return true
					}
				}
				return false
			})
			if err != nil {
				return o, err
			}
			if o.PR != nil && o.FaultRole(*fault) != fault.Role {
				// Promotion changes which interrupted step owns the head.
				o.selectReview()
			}
		}
	}
	if fault, grants := o.Ledger.CeilingFault(); fault != nil {
		_, finished, failed := issue.RecoveryResult(grants)
		if !finished && !failed {
			o.NeedsBuild, err = s.observeRebuild(ctx, o)
			if errors.Is(err, decide.ErrUnverifiedFix) {
				o.RecoveryProblem = err
				err = nil
			}
		}
	}
	return o, err
}

// A merged head no longer goes through reviewer selection. Its recorded
// review and judge verdict still describe its risk, and its squash commit
// retains the changed paths even after the branch has been deleted.
func (s *Kindling) mergedSpendRisk(ctx context.Context, o Observation) (bool, error) {
	head := o.PR.Head.SHA
	if o.Review != nil && o.Review.Risky && o.Ledger.KeptChange(head, o.Review.Head) {
		return true, nil
	}
	if _, enabled := s.config().Roles[config.RoleRiskJudge]; enabled && !o.Spike() {
		if mark, _ := o.Ledger.JudgedRisk(head, o.PlanScope()); mark != nil {
			return true, nil
		}
	}
	paths, merged := s.config().Risk.Paths, o.PR.MergeCommitSHA
	if len(paths) == 0 || merged == "" {
		return false, nil
	}
	if !s.ws.HasCommit(ctx, merged) {
		if err := s.ws.Sync(ctx); err != nil {
			return false, err
		}
	}
	changed, err := s.ws.BranchChanges(ctx, merged+"^", merged, paths)
	return len(changed) > 0, err
}

func (s *Kindling) issueAuthor(i github.Issue) string {
	labels := s.config().Issues
	if i.HasLabel(labels.SpikeLabel) {
		return config.RoleInvestigator
	}
	if i.HasLabel(labels.DesignLabel) {
		return config.RoleDesigner
	}
	return config.RoleImplementer
}

func (s *Kindling) observeIssueState(ctx context.Context, v github.Observation, doc issue.Document) (Observation, error) {
	o := Observation{
		Facts: decide.Facts{
			Snapshot: issue.Snapshot{
				Issue:      v.Issue,
				BranchHead: v.BranchHead,
				Author:     s.issueAuthor(v.Issue),
			},
		},
	}
	var err error
	o.Ledger, o.Suspended = doc.Ledger, doc.Suspended
	if o.RecordedPRHeld, err = s.recordedPRHeld(ctx, v, doc.Ledger); err != nil {
		return o, err
	}
	o.EpicSplit = doc.EpicSplit
	o.ArchitectureStats = architectureStats(doc)
	var planned *ledger.Attempt
	o.Replan, planned = o.Ledger.Replan()
	switch {
	case o.Replan == nil:
		o.Plan = doc.LatestPlan()
	case planned != nil:
		o.Plan = doc.LatestPlan(planned.Started)
	}
	if o.Plan != nil && o.Ledger.SupersededPlan(o.Plan.Started) {
		o.Plan = nil
	}
	risk := s.config().Risk.Label
	o.NoPlan = o.Issue.HasLabel(issue.LabelNoPlan) && (risk == "" || !o.Issue.HasLabel(risk))
	o.Spawned = s.trusts(o.Issue.User.Login) && strings.Contains(o.Issue.Body, issue.MarkerPrefix(issue.KindOrigin))
	if o.Spawned {
		// An unreadable marker leaves the generation at zero.
		if mark, err := issue.OriginOf(o.Issue, s.trusts); err == nil && mark != nil {
			o.Generation = mark.ChainGeneration()
		}
	}
	pr := o.Ledger.WithoutCompletedPR(o.Issue, v.PR)
	if pr != nil && pr.Merged && o.Issue.State == "closed" && !o.Spike() {
		o.ClosingRecorded, err = s.observeClosing(ctx, o.Issue.Number, pr, doc)
		if err != nil {
			return o, err
		}
	}
	if o.Spike() && pr != nil && pr.Merged {
		o.Investigation = doc.Ledger.MergedInvestigation(pr.Head.SHA)
		if o.Investigation == nil {
			pr = nil
		}
	}
	if pr != nil && (pr.State == "open" || pr.Merged) {
		o.PR = pr
	}
	recordedIssues := make(map[int]github.Issue)
	// Within a pass, the ceiling, credit and blocker decisions use one
	// observation of each recorded issue.
	readRecordedIssue := func(n int) (github.Issue, error) {
		if ghIssue, ok := recordedIssues[n]; ok {
			return ghIssue, nil
		}
		ghIssue, err := s.RecordedIssue(ctx, n)
		if err == nil {
			recordedIssues[n] = ghIssue
		}
		return ghIssue, err
	}
	if completion := o.Ledger.CeilingRemainder(); completion != nil && completion.Replan.SplitPart > 0 && o.Issue.State == "open" && !o.Held() && (o.PR == nil || !o.PR.Merged) {
		part, err := readRecordedIssue(completion.Replan.SplitPart)
		if err != nil {
			return o, fmt.Errorf("observe ceiling split part #%d: %w", completion.Replan.SplitPart, err)
		}
		o.RemainderPart = part
	}
	if o.Issue.State == "open" && !o.Held() && o.Generation < decide.MaxTriageGeneration && o.Ledger.Triages() >= s.config().Limits.Triages {
		for _, n := range o.Ledger.SplitParts() {
			part, err := readRecordedIssue(n)
			if err != nil {
				return o, fmt.Errorf("observe split part #%d: %w", n, err)
			}
			if decide.SplitPartDelivered(part) {
				o.LandedSplits++
			}
		}
	}
	switch {
	case o.Spike(): // The investigation record owns spike follow-ups.
	case pr != nil && pr.Merged:
		o.Drafts, o.FollowUps, o.UnassignedDrafts = doc.MergedAuthorDrafts(pr.Head.SHA, o.AuthorRole())
	case o.Design():
		o.Drafts = doc.DraftsInForce()
	case !o.ApplyingPlan():
		o.FollowUps = doc.FollowUpsInForce()
		if o.PR != nil {
			_, o.HeadFollowUps, _ = doc.MergedAuthorDrafts(o.PR.Head.SHA, o.AuthorRole())
		}
	}
	merged := pr != nil && pr.Merged
	if !merged {
		for _, b := range v.Blockers {
			o.BlockedBy = append(o.BlockedBy, b.Number)
		}
		// An open ancestor's blockers hold the issue as its own do.
		ancestors, err := s.filer.Lineage(ctx, o.Issue.Parent, nil)
		if err != nil {
			return o, err
		}
		for _, a := range ancestors {
			for _, b := range a.Blockers {
				if !slices.Contains(o.BlockedBy, b.Number) {
					o.BlockedBy = append(o.BlockedBy, b.Number)
				}
			}
		}
	}
	if !merged || o.Ledger.AwaitsDiagnosedFix() {
		// The dependency read can lag kindling's links. Check the state of
		// each recorded prerequisite that GitHub did not list as open.
		for _, n := range o.Ledger.HeldBlockers() {
			if slices.Contains(o.BlockedBy, n) {
				continue
			}
			b, err := readRecordedIssue(n)
			if err != nil {
				return o, fmt.Errorf("observe recorded blocker #%d: %w", n, err)
			}
			if b.State == "open" {
				o.BlockedBy = append(o.BlockedBy, n)
			}
		}
		if fault, _ := o.Ledger.CeilingFault(); fault == nil && o.Issue.State == "open" && !o.Held() {
			if o.NeedsBuild, err = s.observeRebuild(ctx, o); err != nil {
				s.log.Warn("check whether the blocker needs a rebuild", "issue", o.Issue.Number, "err", err)
			}
		}
	}
	if stop := o.ReleasedPrerequisite(); stop != nil {
		// A model wrote the numbers, so one that does not exist is not open.
		for _, n := range stop.Need.NamedIssues(o.Issue.Number) {
			b, err := s.RecordedIssue(ctx, n)
			if err != nil {
				return o, fmt.Errorf("observe named prerequisite #%d: %w", n, err)
			}
			if b.State == "open" && b.PullRequest == nil {
				o.NamedOpen = append(o.NamedOpen, n)
			}
		}
	}
	if issue.IsParent(o.Issue) {
		if err := s.observeSubIssues(ctx, &o); err != nil {
			return o, err
		}
	}
	if pr == nil {
		return o, nil
	}
	records := doc.PullRequests[pr.Number]
	o.LabelCopies = records.Labels
	o.LatestReview = records.LatestReview()
	if o.PR == nil {
		return o, nil
	}
	for _, review := range records.Reviews {
		if pr.Merged || !o.ApplyingPlan() && review.Value.PlanStarted.Equal(o.PlanScope()) {
			o.Reviews = append(o.Reviews, review.Value)
		}
	}
	if len(o.Reviews) > 0 {
		o.Review = &o.Reviews[len(o.Reviews)-1]
	}
	if pr.Merged {
		if o.Issue.State == "open" && !o.Design() {
			o.ArchFollowUps, err = s.consolidation.Drafts(ctx, &o.Snapshot, &o.Spread)
			if err != nil {
				return o, fmt.Errorf("observe architectural follow-ups: %w", err)
			}
		}
		return o, nil
	}

	o.Conflict = pr.Conflicts()
	if pr.State == "open" {
		if o.Behind, err = s.gh.Behind(ctx, s.defaultBranch, pr.Head.SHA); err != nil {
			return o, err
		}
		// Fetched first: against a stale default branch, a change that undoes
		// newer work would not show. An error here stops the merge.
		if err := s.ws.Sync(ctx); err != nil {
			return o, err
		}
		base := s.defaultRef()
		if !o.Spike() {
			for _, n := range o.Ledger.RecordedPrerequisites() {
				if slices.Contains(o.BlockedBy, n) {
					continue
				}
				commit, err := s.mergedBlockerCommit(ctx, n)
				if err != nil {
					return o, err
				}
				if commit == "" || !s.ws.HasCommit(ctx, commit) {
					continue
				}
				onDefault, err := s.ws.Contains(ctx, s.ws.Mirror(), base, commit)
				if err != nil {
					return o, err
				}
				if !onDefault {
					continue
				}
				inHead, err := s.ws.Contains(ctx, s.ws.Mirror(), pr.Head.SHA, commit)
				if err != nil {
					return o, err
				}
				o.Prerequisites = append(o.Prerequisites, issue.MergedPrerequisite{Issue: n, Commit: commit, InHead: inHead})
			}
		}
		// Without paths, git diff would list every changed file.
		if len(s.config().Self.Paths) > 0 {
			if o.Own, err = s.ws.BranchChanges(ctx, base, pr.Head.SHA, s.config().Self.Paths); err != nil {
				return o, err
			}
		}
		if len(o.Own) > 0 {
			if err := s.observeApproval(ctx, &o, base); err != nil {
				return o, err
			}
		}
		if !o.DesignReview() {
			o.Risk.Label = risk != "" && (o.Issue.HasLabel(risk) || pr.HasLabel(risk))
			if len(s.config().Risk.Paths) > 0 {
				if o.Risk.Paths, err = s.ws.BranchChanges(ctx, base, pr.Head.SHA, s.config().Risk.Paths); err != nil {
					return o, err
				}
			}
			if _, ok := s.config().Roles[config.RoleRiskJudge]; ok && !o.Risk.Risky() && !o.Spike() {
				o.Risk.Judged, o.RiskUnjudged = o.Ledger.JudgedRisk(pr.Head.SHA, o.PlanScope())
			}
		}
		o.selectReview()
	}
	if !o.DesignReview() {
		if err := s.observeArchitecture(ctx, &o, records); err != nil {
			return o, err
		}
	}
	if pr.State == "open" {
		facts := o.SpreadHead
		if o.DesignReview() || o.Spike() {
			facts, err = s.consolidation.Measure(ctx, o.Snapshot)
			if err != nil {
				// These roles do not owe a spread review. Missing
				// movement facts grant no ordering preference.
				s.log.Warn("observe movement", "pr", pr.Number, "err", err)
			}
		}
		o.Overlap = spread.OverlapHead{
			PR:       pr.Number,
			Head:     pr.Head.SHA,
			Base:     pr.Base.Ref,
			Changed:  spread.ChangedDirectories(facts.Paths),
			Movement: facts.Structure.MovementDirectories(),
			Behind:   o.Behind,
		}
	}
	s.observeReady(&o, records.MergeRequests, v.PRComments)
	runs, err := s.gh.Jobs(ctx, pr.Head.SHA)
	if err != nil {
		return o, err
	}
	o.CI, o.CIFailed = issue.SummariseCI(runs)
	if pr.State == "open" {
		mq, err := s.gh.MergeQueue(ctx, s.defaultBranch, pr.Number)
		if err != nil {
			return o, err
		}
		o.MergeQueue = mq
		o.Overlap.Queued = mq.Queued
		if o.CI == issue.CISuccess && !o.Conflict && s.config().Merge.Queue && !mq.Queued && mq.EntryTested(pr.Head.SHA) {
			if err := s.observeMergeGroup(ctx, &o, records.Interruptions); err != nil {
				return o, err
			}
		}
	}
	return o, nil
}

func (s *Kindling) observeMergeGroup(ctx context.Context, o *Observation, records []issue.MergeInterruption) error {
	pr, head := o.PR.Number, o.PR.Head.SHA
	first, ownCause := true, false
	recorded := false
	for _, r := range records {
		if r.Matches(head, o.MergeQueue.Added) {
			if first {
				return nil
			}
			if r.Cause == o.Issue.Number {
				ownCause, recorded = true, true
				break
			}
			cause, err := s.RecordedIssue(ctx, r.Cause)
			if err != nil {
				return err
			}
			if cause.State == "open" {
				o.WaitForInterruption = cause.Number
			}
			return nil
		}
		if r.Head == head {
			first = false
			ownCause = ownCause || r.Cause == o.Issue.Number
		}
	}

	runs, sha, err := s.gh.MergeGroupJobs(ctx, s.defaultBranch, pr, o.MergeQueue.Added)
	if err != nil {
		return err
	}
	group, err := s.classifyMergeGroup(ctx, runs)
	if err != nil {
		return err
	}
	if len(group.failed) == 0 && len(group.interrupted) == 0 {
		return nil
	}
	// A later base move does not change the routing of a recorded interruption.
	if sha != "" && !recorded {
		behind, err := s.gh.Behind(ctx, s.defaultBranch, sha)
		if err != nil {
			return err
		}
		if behind {
			// A stale group may have failed because of its base. Let the
			// normal queue path try again on the current base.
			s.log.Info("re-queueing on the moved default branch", "issue", o.Issue.Number, "pr", pr, "head", issue.ShortSHA(head), "group", sha)
			return nil
		}
	}
	o.GroupInterrupted = group.interrupted
	if group.realFailure || ownCause {
		o.GroupFailed = group.failed
		o.GroupOwnCause = ownCause
		return nil
	}
	o.InterruptedGroup = sha
	return nil
}

// A diagnosis-backed deferral may grant a fresh review from the review before
// a rejection. A failed rebase repair diagnosed at the ceiling instead owes
// the author handover and must retain the outstanding rejection in its brief.
func (o *Observation) selectReview() {
	fault, _ := o.Ledger.CeilingFault()
	authorRepair := fault != nil && o.FaultRole(*fault.CeilingDiagnosis) != fault.CeilingDiagnosis.Role
	head := o.PR.Head.SHA
	o.Review, o.Rereview = nil, false
	for i := len(o.Reviews) - 1; i >= 0; i-- {
		r := &o.Reviews[i]
		if !r.MatchesRequirement(o.Ledger) || o.Risk.Risky() && !r.Risky {
			continue
		}
		if !authorRepair && !o.Rereview && (r.Head == head || o.Ledger.RewriteOf(head, r.Head)) && r.Verdict != ledger.OutcomeApprove &&
			o.Ledger.AwaitsDiagnosedReview(head, o.PlanScope()) {
			o.Rereview = true
			continue
		}
		o.Review = r
		break
	}
}

func (s *Kindling) observeRebuild(ctx context.Context, o Observation) (*decide.RebuildNeed, error) {
	grant := o.Ledger.LastGrant()
	fault, grants := o.Ledger.CeilingFault()
	_, finished, failed := issue.RecoveryResult(grants)
	strict := fault != nil && !finished && !failed
	if strict {
		grant = fault
		if len(o.BlockedBy) > 0 {
			return nil, nil
		}
	}
	self := s.config().Self
	if len(self.Sources) == 0 || grant == nil {
		if strict {
			return nil, decide.ErrRecoveryInstallation
		}
		return nil, nil
	}
	blockers := slices.DeleteFunc(grant.RecordedBlockers(), func(n int) bool {
		return slices.Contains(o.BlockedBy, n)
	})
	if len(blockers) == 0 {
		if strict {
			return nil, decide.ErrUnverifiedFix
		}
		return nil, nil
	}
	built, err := s.updates.SyncBuild(ctx)
	if err != nil || built == "" {
		if err == nil && strict {
			return nil, decide.ErrRecoveryInstallation
		}
		return nil, err
	}
	for _, blocker := range blockers {
		v, err := s.gh.Observe(ctx, blocker, issue.BranchName(blocker))
		if github.IsNotFound(err) {
			if strict {
				return nil, fmt.Errorf("%w: missing blocker #%d", decide.ErrUnverifiedFix, blocker)
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if v.Issue.State != "closed" || strict && v.Issue.StateReason != "completed" {
			if strict {
				return nil, fmt.Errorf("%w: no completed merge for #%d", decide.ErrUnverifiedFix, blocker)
			}
			continue
		}
		var merges []string
		if v.PR != nil && v.PR.Merged && v.PR.MergeCommitSHA != "" {
			merges = []string{v.PR.MergeCommitSHA}
		} else if strict {
			// A diagnosed fix can land in a maintainer's pull request.
			// Observe only finds Kindling's branch, so use GitHub's closing
			// references for the completed issue when that branch has no merge.
			merges, err = s.closingFixMerges(ctx, blocker)
			if err != nil {
				return nil, err
			}
		}
		if strict && len(merges) == 0 {
			return nil, fmt.Errorf("%w: no completed merge for #%d", decide.ErrUnverifiedFix, blocker)
		}
		changed := false
		for _, merged := range merges {
			touches, err := s.ws.Touches(ctx, merged, self.Sources)
			if err != nil {
				return nil, err
			}
			if !touches {
				continue
			}
			changed = true
			contains, err := s.ws.Contains(ctx, s.ws.Mirror(), built, merged)
			if err != nil {
				return nil, err
			}
			if !contains {
				if strict {
					switch {
					case self.Update:
						onDefault, err := s.ws.Contains(ctx, s.ws.Mirror(), s.defaultRef(), merged)
						if err != nil {
							return nil, err
						}
						if !onDefault {
							return nil, fmt.Errorf("%w for #%d", decide.ErrRecoveryOffDefault, blocker)
						}
						message, err := s.updates.FailureSince(ctx, merged)
						if err != nil {
							return nil, err
						}
						if message != "" {
							return nil, fmt.Errorf("%w:\n\n%s", decide.ErrRecoveryUpdateFailed, field.CodeBlock(message))
						}
					case len(self.Rebuild) == 0:
						return nil, decide.ErrRecoveryInstallation
					}
				}
				return &decide.RebuildNeed{Blocker: blocker, Merged: merged, Built: built}, nil
			}
		}
		if strict && !changed {
			return nil, fmt.Errorf("%w: #%d did not change Kindling sources", decide.ErrUnverifiedFix, blocker)
		}
	}
	return nil, nil
}

func (s *Kindling) closingFixMerges(ctx context.Context, blocker int) ([]string, error) {
	prs, err := s.gh.MergedClosingPRs(ctx, blocker)
	var merges []string
	for _, pr := range prs {
		merges = append(merges, pr.MergeCommitSHA)
	}
	return merges, err
}

// mergedBlockerCommit identifies a closed prerequisite's merge through its
// kindling branch.
func (s *Kindling) mergedBlockerCommit(ctx context.Context, n int) (string, error) {
	v, err := s.gh.Observe(ctx, n, issue.BranchName(n))
	if github.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if v.Issue.State != "closed" || v.PR == nil || !v.PR.Merged {
		return "", nil
	}
	return v.PR.MergeCommitSHA, nil
}

func (s *Kindling) observeArchitecture(ctx context.Context, o *Observation, records issue.PullRequestRecords) error {
	head := o.PR.Head.SHA
	cfg := s.config().Architecture
	if !o.Spike() && len(cfg.Code)+len(cfg.Tests) > 0 {
		var err error
		if o.SpreadHead, err = s.consolidation.Pending(ctx, o.Snapshot); err != nil {
			return err
		}
	}
	scope := o.PlanScope()
	pending := map[string]*ledger.Attempt{}
	for i := range o.Ledger.Attempts {
		a := &o.Ledger.Attempts[i]
		switch {
		case a.Role == config.RoleScout && a.Outcome == ledger.OutcomeDone:
			// A wider search supplements the earlier reports, even on a
			// later head. A replacement starts the search over.
			if a.Trigger == issue.ScoutUnrecorded || o.Scout != nil && a.Head != o.Scout.Head && a.Trigger != issue.ScoutMore {
				clear(pending)
			}
			o.Scout = a
			if a.PlanStarted.Equal(scope) {
				pending[ledger.TimeKey(a.Started)] = a
			}
		case a.Role == config.RoleArchitecture && a.PlanStarted.Equal(scope):
			if len(pending) == 0 && len(a.SpreadCandidates) > 0 && a.Outcome != ledger.OutcomeMore && !a.ArchJudgment() && a.PR == o.PR.Number {
				// Spread is settled by the attempt. A pending scout report,
				// however, keeps its usual retries until a valid judgment.
				// An empty pending set is the live-state counterpart of !a.MixedArchReview().
				o.Arch = a
			}
			switch a.Outcome {
			case ledger.OutcomeMore:
				o.Arch = a
			case ledger.OutcomeStructured, ledger.OutcomeRestructure:
				o.Arch, o.LatestJudged = a, a
				o.Judged = append(o.Judged, a.Instances...)
				if o.Ledger.KeptChange(head, a.Head) {
					o.JudgedOnHead = append(o.JudgedOnHead, a.Instances...)
				}
				// A judgment settles the search. A request for more keeps it open.
				clear(pending)
			}
		}
	}
	base := s.defaultRef()
	if o.SizeGated(cfg.RerunLines, head) {
		prLines, err := s.ws.Changed(ctx, base, head)
		if err != nil {
			return err
		}
		o.PRLines = prLines
	}
	kept := false
	if o.Scout != nil {
		kept = o.Ledger.KeptChange(head, o.Scout.Head)
		if !kept {
			ancestor, err := s.ws.Ancestor(ctx, s.ws.Mirror(), o.Scout.Head, head)
			if err != nil {
				return err
			}
			if ancestor {
				base = o.Scout.Head
			}
		}
	}
	var err error
	if !kept {
		o.AddedSince, err = s.ws.Added(ctx, base, head, cfg.Code, cfg.Tests, cfg.Comments)
		if err != nil {
			return err
		}
	}
	if len(pending) > 0 && o.AddedSince < max(cfg.MinAdded, 1) {
		report := issue.ScoutReport{Head: head, Started: o.Scout.Started}
		needsReplacement := false
		for _, record := range records.Scouts {
			r := &record.Value
			key := ledger.TimeKey(r.Started)
			if a := pending[key]; a == nil || r.Head != a.Head {
				continue
			}
			delete(pending, key)
			if r.Head != head {
				r, err = s.consolidation.CarryScout(ctx, r, head)
				if err != nil {
					return err
				}
				if r == nil {
					needsReplacement = true
					continue
				}
			}
			report.Searched = append(report.Searched, r.Searched...)
			report.Candidates = append(report.Candidates, r.Candidates...)
		}
		// A successful empty search can be recovered from its ledger entry.
		// A missing or outdated report with candidates needs a replacement.
		for _, a := range pending {
			needsReplacement = needsReplacement || a.Candidates > 0
		}
		o.ScoutNeedsReplacement = needsReplacement
		if !needsReplacement {
			o.ScoutReport = &report
		}
	}
	return nil
}

// observeSubIssues reads the complete direct membership of a parent.
func (s *Kindling) observeSubIssues(ctx context.Context, o *Observation) error {
	var err error
	if o.SubIssues, err = s.gh.SubIssues(ctx, o.Issue.Number); err != nil {
		return err
	}
	o.PendingMembership, err = s.store.PendingFiling(o.Issue.Number)
	return err
}

func (s *Kindling) observeClosing(ctx context.Context, n int, pr *github.PR, doc issue.Document) (bool, error) {
	if doc.Ledger.CompletedPR(pr.Number) ||
		doc.Completing != nil && doc.Completing.PR == pr.Number {
		return true, nil
	}
	if s.publisher.LegacyPR(doc, pr) == pr.Number {
		return true, nil
	}
	if last, _ := doc.Ledger.LastCompletion(); last != nil || doc.Closing != nil {
		return false, nil
	}
	legacy, err := s.legacyClosing(ctx, n, s.trusts)
	if err != nil || legacy == nil {
		return false, err
	}
	// Preserve the legacy filing confirmation under its PR identity so a
	// later observation does not need the closing comment.
	var recorded bool
	_, err = s.store.Update(n, func(d *issue.Document) bool {
		if last, _ := d.Ledger.LastCompletion(); last != nil || d.Closing != nil {
			recorded = d.Ledger.CompletedPR(pr.Number)
			return false
		}
		recorded = d.RecordCompletion(ledger.Completion{PR: pr.Number})
		return recorded
	})
	return recorded, err
}

// legacyClosing reads closing markers from authors trusted by the caller.
func (s *Kindling) legacyClosing(ctx context.Context, n int, trusted func(login string) bool) (*issue.Closing, error) {
	comments, err := s.gh.Comments(ctx, n)
	if err != nil {
		return nil, err
	}
	comments = slices.DeleteFunc(comments, func(c github.Comment) bool {
		published := s.store.Published(c.ID)
		return published
	})
	return issue.FindMarker[issue.Closing](comments, trusted, issue.KindClosing)
}

// observeApproval reads the trusted logins' reviews of a pull request that
// changes kindling's own paths. Nothing it reads is stored: each pass asks
// GitHub again, so a review that is dismissed or followed by a request for
// changes withdraws the approval at once. A request for changes submitted after
// the author attempt began is one the author has not answered, whatever a
// rebase or a resolver has since done to the diff: only a later author attempt
// answers it. It still withholds the approval until the maintainer reviews again.
func (s *Kindling) observeApproval(ctx context.Context, o *Observation, base string) error {
	head := o.PR.Head.SHA
	var err error
	if o.Change, err = s.ws.ChangeID(ctx, base, head); err != nil {
		return err
	}
	reviews, err := s.gh.Reviews(ctx, o.PR.Number)
	if err != nil {
		return err
	}
	v := reviewVerdicts(reviews, s.trusted, s.self)
	o.Requested = v.requests
	author := o.Ledger.AuthorStarted(head, o.AuthorRole())
	for _, r := range v.requests {
		if r.SubmittedAt.After(author) {
			o.Asked = true
		}
	}
	if len(v.requests) > 0 {
		return nil
	}
	for _, r := range v.approvals {
		if s.sameChange(ctx, base, r.CommitID, head, o.Change) {
			o.MaintainerApproved = true
			break
		}
	}
	return nil
}

// sameChange says whether commit is the head or makes the head's change. A
// commit the mirror lacks, or one whose diff cannot be read, is not the same:
// the approval it carries then does not hold and the maintainer is asked again.
func (s *Kindling) sameChange(ctx context.Context, base, commit, head, change string) bool {
	if commit == "" {
		return false
	}
	if commit == head {
		return true
	}
	other, err := s.ws.ChangeID(ctx, base, commit)
	if err != nil {
		s.log.Warn("compare a review's commit with the head", "commit", commit, "err", err)
		return false
	}
	return other == change
}

// observeReady reads whether the maintainer was asked to approve the head's
// change, and whether they have commented on the PR since. Only a request for
// this change counts as asking, so a changed diff is asked about again. A
// comment answers any request for the same author attempt and plan, whatever
// change it named, so a reply to an earlier request still reaches the author.
func (s *Kindling) observeReady(o *Observation, requests []issue.DisplayRecord[issue.Ready], prComments []github.Comment) {
	author := o.Ledger.AuthorStarted(o.PR.Head.SHA, o.AuthorRole())
	for _, r := range requests {
		if !r.Value.Author.Equal(author) || !r.Value.PlanStarted.Equal(o.PlanScope()) {
			continue
		}
		if r.Value.Change == o.Change {
			o.Ready = true
		}
		if slices.ContainsFunc(prComments, func(later github.Comment) bool {
			return s.facts.Admitted(later) && later.CreatedAt.After(r.Display.CreatedAt) && later.CreatedAt.After(author)
		}) {
			o.Asked = true
		}
	}
}

func prNumber(pr *github.PR) int {
	if pr == nil {
		return 0
	}
	return pr.Number
}

// recordedPRHeld checks whether any covered PR still carries the label, even
// if it is closed or merged. Skip the reads when the issue or open PR already
// holds the issue.
func (s *Kindling) recordedPRHeld(ctx context.Context, v github.Observation, l ledger.Ledger) (bool, error) {
	if !l.Escalated() || issue.Held(v.Issue, v.PR) {
		return false, nil
	}
	return issues.CoveredHoldPRHeld(l.Last().CoveredHoldPRs(), func(n int) (bool, error) {
		pr := v.PR
		if pr == nil || pr.Number != n {
			var err error
			pr, err = s.gh.PR(ctx, n)
			if err != nil {
				return false, err
			}
		}
		return pr.HasLabel(issue.LabelActionNeeded), nil
	}, github.IsNotFound)
}
