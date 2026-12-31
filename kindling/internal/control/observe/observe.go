package observe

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
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/spend"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
)

// Read reads everything the rule needs about issue n from GitHub and one
// snapshot of its document.
func (rd *Reader) Read(ctx context.Context, n int) (Observation, error) {
	v, err := rd.GitHub.Observe(ctx, n, issue.BranchName(n))
	if err != nil {
		return Observation{}, err
	}
	doc, err := rd.Store.Load(n)
	if err != nil {
		return Observation{}, err
	}
	return rd.ReadIssue(ctx, v, doc)
}

// ReadIssue is Read over an observation of GitHub and a document the caller
// has already read.
func (rd *Reader) ReadIssue(ctx context.Context, v github.Observation, doc issue.Document) (Observation, error) {
	o, err := rd.observeIssueState(ctx, v, doc)
	if err != nil {
		return o, err
	}
	// The spend class includes label marks even for designs and before a head exists.
	risk := rd.Config().Risk.Label
	risky := o.Risk.Risky() || risk != "" && (o.Issue.HasLabel(risk) || o.PR != nil && o.PR.HasLabel(risk))
	if !risky && o.PR != nil && o.PR.Merged && !o.Design() {
		risky, err = rd.mergedSpendRisk(ctx, o)
		if err != nil {
			return o, err
		}
	}
	// A cancelled read can leave facts incomplete. Avoid binding a ceiling from them.
	if err := ctx.Err(); err != nil {
		return o, err
	}
	o.Spend, err = spend.Observe(rd.Store, o.Issue.Number, doc, rd.Config().Limits, risky)
	o.SpendRisky = risky
	if err != nil || o.Issue.State != "open" || o.Held() || o.Ledger.Escalated() || o.PR != nil && o.PR.Merged {
		return o, err
	}
	if o.Spend.Outcome == issues.AtCeiling {
		if grant, fault := o.LegacyCeilingFault(); grant != nil && grant.CeilingDiagnosis == nil {
			// Promote the old deferral once. The timestamp identifies the
			// same completed unblock across observation and restart.
			_, err = rd.Store.Update(o.Issue.Number, func(d *issue.Document) bool {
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
			o.NeedsBuild, err = rd.observeRebuild(ctx, o)
			if errors.Is(err, decide.ErrUnverifiedFix) {
				o.RecoveryProblem = err
				err = nil
			}
		}
	}
	cfg := rd.Config()
	if err == nil && o.Spend.Outcome != issues.AtCeiling && o.Spend.Outcome != issues.AtCap &&
		o.Suspended == nil && !o.MergeQueue.Queued && len(o.BlockedBy) == 0 &&
		len(cfg.Roles[config.RoleDiagnoser].Profiles) > 0 && !o.Ledger.DiagnosisSpent() &&
		decide.Triageable(o.Snapshot, cfg.Limits) {
		if source := o.DiagnosisScopeSource(); source.Reviewed {
			rounds, _ := o.Ledger.RejectionRounds(o.PlanScope(), o.AuthorRole(), source.PR)
			if len(rounds) >= 2 {
				e := rd.scopeEvidence(ctx, o.Snapshot, doc, source)
				if e.QualifiesEarly() {
					o.EarlyScope = e
				}
			}
		}
	}
	return o, err
}

// A merged head no longer goes through reviewer selection. Its recorded
// review and judge verdict still describe its risk, and its squash commit
// retains the changed paths even after the branch has been deleted.
func (rd *Reader) mergedSpendRisk(ctx context.Context, o Observation) (bool, error) {
	head := o.PR.Head.SHA
	if o.Review != nil && o.Review.Risky && o.Ledger.KeptChange(head, o.Review.Head) {
		return true, nil
	}
	if _, enabled := rd.Config().Roles[config.RoleRiskJudge]; enabled && !o.Spike() {
		if mark, _ := o.Ledger.JudgedRisk(head, o.PlanScope()); mark != nil {
			return true, nil
		}
	}
	paths, merged := rd.Config().Risk.Paths, o.PR.MergeCommitSHA
	if len(paths) == 0 || merged == "" {
		return false, nil
	}
	if !rd.Git.HasCommit(ctx, merged) {
		if err := rd.Git.Sync(ctx); err != nil {
			return false, err
		}
	}
	changed, err := rd.Git.BranchChanges(ctx, merged+"^", merged, paths)
	return len(changed) > 0, err
}

// AuthorRole is the role that authors i's change, as its labels say.
func (rd *Reader) AuthorRole(i github.Issue) string {
	labels := rd.Config().Issues
	if i.HasLabel(labels.SpikeLabel) {
		return config.RoleInvestigator
	}
	if i.HasLabel(labels.DesignLabel) {
		return config.RoleDesigner
	}
	return config.RoleImplementer
}

// Planning reads just the facts needed to choose between a planner and an
// author. It uses the local issue document and the caller's listing.
func (rd *Reader) Planning(i github.Issue, doc issue.Document) decide.Facts {
	o := decide.Facts{
		Snapshot: issue.Snapshot{Issue: i, Author: rd.AuthorRole(i), Ledger: doc.Ledger, Suspended: doc.Suspended},
	}
	var planned *ledger.Attempt
	o.Replan, planned = o.Ledger.Replan()
	switch {
	case o.Replan == nil:
		o.Plan = doc.LatestPlan()
	case planned != nil:
		o.Plan = doc.LatestPlan(planned.Started)
	}
	if o.Plan != nil && (o.Ledger.SupersededPlan(o.Plan.Started) || doc.ReplacementBatch != nil && doc.ReplacementBatch.Disposed) {
		o.Plan = nil
	}
	risk := rd.Config().Risk.Label
	o.NoPlan = o.Issue.HasLabel(issue.LabelNoPlan) && (risk == "" || !o.Issue.HasLabel(risk))
	return o
}

func (rd *Reader) observeIssueState(ctx context.Context, v github.Observation, doc issue.Document) (Observation, error) {
	o := Observation{Facts: rd.Planning(v.Issue, doc)}
	o.BranchHead = v.BranchHead
	var err error
	if o.RecordedPRHeld, err = rd.RecordedPRHeld(ctx, v, doc.Ledger); err != nil {
		return o, err
	}
	o.EpicSplit = doc.EpicSplit
	o.ReplacementRegistered = doc.ReplacementBatch.Pending()
	o.ReplacementPending = o.ReplacementRegistered || doc.Ledger.PendingReviewedReplacement() != nil
	o.ReplacementDone = doc.ReplacementBatch != nil && doc.ReplacementBatch.Done
	o.ArchitectureStats = architectureStats(doc)
	o.Spawned = rd.Trusts(o.Issue.User.Login) && strings.Contains(o.Issue.Body, issue.MarkerPrefix(issue.KindOrigin))
	if o.Spawned {
		// An unreadable marker leaves the generation at zero.
		if mark, err := issue.OriginOf(o.Issue, rd.Trusts); err == nil && mark != nil {
			origin := mark.ChainOrigin()
			o.Generation, o.SplitDepth = origin.Generation, origin.SplitDepth
		}
	}
	pr := o.Ledger.WithoutCompletedPR(o.Issue, v.PR)
	if pr != nil && pr.Merged && o.Issue.State == "closed" && !o.Spike() {
		o.ClosingRecorded, err = rd.observeClosing(ctx, o.Issue.Number, pr, doc)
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
		ghIssue, err := rd.Recorded(ctx, n)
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
	if o.Issue.State == "open" && !o.Held() && o.Generation < decide.MaxTriageGeneration && o.Ledger.Triages() >= rd.Config().Limits.Triages {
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
		for _, wait := range doc.Ledger.DeliveryWaits {
			b, err := rd.Filer.DeliveryBlocker(ctx, wait)
			var refused filing.Refusal
			if errors.As(err, &refused) {
				o.DeliveryWaitProblem = refused.Error()
				break
			}
			if err != nil {
				return o, err
			}
			if b.Number != 0 && !slices.Contains(o.BlockedBy, b.Number) {
				o.BlockedBy = append(o.BlockedBy, b.Number)
			}
		}
		// An open ancestor's blockers hold the issue as its own do.
		ancestors, err := rd.Filer.Lineage(ctx, o.Issue.Parent, nil)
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
			if o.NeedsBuild, err = rd.observeRebuild(ctx, o); err != nil {
				rd.Log.Warn("check whether the blocker needs a rebuild", "issue", o.Issue.Number, "err", err)
			}
		}
	}
	if stop := o.ReleasedPrerequisite(); stop != nil {
		// A model wrote the numbers, so one that does not exist is not open.
		for _, n := range stop.Need.NamedIssues(o.Issue.Number) {
			b, err := rd.Recorded(ctx, n)
			if err != nil {
				return o, fmt.Errorf("observe named prerequisite #%d: %w", n, err)
			}
			if b.State == "open" && b.PullRequest == nil {
				o.NamedOpen = append(o.NamedOpen, n)
			}
		}
	}
	if issue.IsParent(o.Issue) {
		if err := rd.ReadSubIssues(ctx, &o); err != nil {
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
			o.ArchFollowUps, err = rd.Consolidation.Drafts(ctx, &o.Snapshot, &o.Spread)
			if err != nil {
				return o, fmt.Errorf("observe architectural follow-ups: %w", err)
			}
		}
		return o, nil
	}

	o.Conflict = pr.Conflicts()
	if pr.State == "open" {
		if o.Behind, err = rd.GitHub.Behind(ctx, rd.DefaultBranch(), pr.Head.SHA); err != nil {
			return o, err
		}
		// Fetched first: against a stale default branch, a change that undoes
		// newer work would not show. An error here stops the merge.
		if err := rd.Git.Sync(ctx); err != nil {
			return o, err
		}
		base := rd.DefaultRef()
		if !o.Spike() {
			for _, n := range o.Ledger.RecordedPrerequisites() {
				if slices.Contains(o.BlockedBy, n) {
					continue
				}
				commit, err := rd.mergedBlockerCommit(ctx, n)
				if err != nil {
					return o, err
				}
				if commit == "" || !rd.Git.HasCommit(ctx, commit) {
					continue
				}
				onDefault, err := rd.Git.Contains(ctx, rd.Git.Mirror(), base, commit)
				if err != nil {
					return o, err
				}
				if !onDefault {
					continue
				}
				inHead, err := rd.Git.Contains(ctx, rd.Git.Mirror(), pr.Head.SHA, commit)
				if err != nil {
					return o, err
				}
				o.Prerequisites = append(o.Prerequisites, issue.MergedPrerequisite{Issue: n, Commit: commit, InHead: inHead})
			}
		}
		// Without paths, git diff would list every changed file.
		if len(rd.Config().Self.Paths) > 0 {
			if o.Own, err = rd.Git.BranchChanges(ctx, base, pr.Head.SHA, rd.Config().Self.Paths); err != nil {
				return o, err
			}
		}
		if len(o.Own) > 0 {
			if err := rd.observeApproval(ctx, &o, base); err != nil {
				return o, err
			}
		}
		if !o.DesignReview() {
			risk := rd.Config().Risk.Label
			o.Risk.Label = risk != "" && (o.Issue.HasLabel(risk) || pr.HasLabel(risk))
			if len(rd.Config().Risk.Paths) > 0 {
				if o.Risk.Paths, err = rd.Git.BranchChanges(ctx, base, pr.Head.SHA, rd.Config().Risk.Paths); err != nil {
					return o, err
				}
			}
			if _, ok := rd.Config().Roles[config.RoleRiskJudge]; ok && !o.Risk.Risky() && !o.Spike() {
				o.Risk.Judged, o.RiskUnjudged = o.Ledger.JudgedRisk(pr.Head.SHA, o.PlanScope())
			}
		}
		o.selectReview()
	}
	if !o.DesignReview() {
		if err := rd.ReadArchitecture(ctx, &o, records); err != nil {
			return o, err
		}
	}
	if pr.State == "open" {
		facts := o.SpreadHead
		if o.DesignReview() || o.Spike() {
			facts, err = rd.Consolidation.Measure(ctx, o.Snapshot)
			if err != nil {
				// These roles do not owe a spread review. Missing
				// movement facts grant no ordering preference.
				rd.Log.Warn("observe movement", "pr", pr.Number, "err", err)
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
	rd.observeReady(&o, records.MergeRequests, v.PRComments)
	runs, err := rd.GitHub.Jobs(ctx, pr.Head.SHA)
	if err != nil {
		return o, err
	}
	o.CI, o.CIFailed = issue.SummariseCI(runs)
	if pr.State == "open" {
		mq, err := rd.GitHub.MergeQueue(ctx, rd.DefaultBranch(), pr.Number)
		if err != nil {
			return o, err
		}
		o.MergeQueue = mq
		o.Overlap.Queued = mq.Queued
		if o.CI == issue.CISuccess && !o.Conflict && rd.Config().Merge.Queue && !mq.Queued && mq.EntryTested(pr.Head.SHA) {
			if err := rd.observeMergeGroup(ctx, &o, records.Interruptions); err != nil {
				return o, err
			}
		}
	}
	return o, nil
}

// A diagnosis-backed deferral may grant a fresh review from the review before
// a rejection. A failed rebase repair diagnosed at the ceiling instead owes
// the author handover and must retain the outstanding rejection in its brief.
func (o *Observation) selectReview() {
	fault, _ := o.Ledger.CeilingFault()
	authorRepair := fault != nil && (fault.CeilingDiagnosis.ScopeVerdict == ledger.ScopeDivide ||
		o.FaultRole(*fault.CeilingDiagnosis) != fault.CeilingDiagnosis.Role)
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

func (rd *Reader) observeRebuild(ctx context.Context, o Observation) (*decide.RebuildNeed, error) {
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
	self := rd.Config().Self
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
	built, err := rd.Updates.SyncBuild(ctx)
	if err != nil || built == "" {
		if err == nil && strict {
			return nil, decide.ErrRecoveryInstallation
		}
		return nil, err
	}
	for _, blocker := range blockers {
		v, err := rd.GitHub.Observe(ctx, blocker, issue.BranchName(blocker))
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
			merges, err = rd.closingFixMerges(ctx, blocker)
			if err != nil {
				return nil, err
			}
		}
		if strict && len(merges) == 0 {
			return nil, fmt.Errorf("%w: no completed merge for #%d", decide.ErrUnverifiedFix, blocker)
		}
		changed := false
		for _, merged := range merges {
			touches, err := rd.Git.Touches(ctx, merged, self.Sources)
			if err != nil {
				return nil, err
			}
			if !touches {
				continue
			}
			changed = true
			contains, err := rd.Git.Contains(ctx, rd.Git.Mirror(), built, merged)
			if err != nil {
				return nil, err
			}
			if !contains {
				if strict {
					switch {
					case self.Update:
						onDefault, err := rd.Git.Contains(ctx, rd.Git.Mirror(), rd.DefaultRef(), merged)
						if err != nil {
							return nil, err
						}
						if !onDefault {
							return nil, fmt.Errorf("%w for #%d", decide.ErrRecoveryOffDefault, blocker)
						}
						message, err := rd.Updates.FailureSince(ctx, merged)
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

func (rd *Reader) closingFixMerges(ctx context.Context, blocker int) ([]string, error) {
	prs, err := rd.GitHub.MergedClosingPRs(ctx, blocker)
	var merges []string
	for _, pr := range prs {
		merges = append(merges, pr.MergeCommitSHA)
	}
	return merges, err
}

// mergedBlockerCommit identifies a closed prerequisite's merge through its
// kindling branch.
func (rd *Reader) mergedBlockerCommit(ctx context.Context, n int) (string, error) {
	v, err := rd.GitHub.Observe(ctx, n, issue.BranchName(n))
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

// ReadArchitecture reads into o what the architectural review's steps read
// about its pull request's head.
func (rd *Reader) ReadArchitecture(ctx context.Context, o *Observation, records issue.PullRequestRecords) error {
	head := o.PR.Head.SHA
	cfg := rd.Config().Architecture
	if !o.Spike() && len(cfg.Code)+len(cfg.Tests) > 0 {
		var err error
		if o.SpreadHead, err = rd.Consolidation.Pending(ctx, o.Snapshot); err != nil {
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
	base := rd.DefaultRef()
	if o.SizeGated(cfg.RerunLines, head) {
		prLines, err := rd.Git.Changed(ctx, o.DiffBase(base), head)
		if err != nil {
			return err
		}
		o.PRLines = prLines
	}
	kept := false
	if o.Scout != nil {
		kept = o.Ledger.KeptChange(head, o.Scout.Head)
		if !kept {
			ancestor, err := rd.Git.Ancestor(ctx, rd.Git.Mirror(), o.Scout.Head, head)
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
		o.AddedSince, err = rd.Git.Added(ctx, base, head, cfg.Code, cfg.Tests, cfg.Comments)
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
				r, err = rd.Consolidation.CarryScout(ctx, r, head)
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

// ReadSubIssues reads the complete direct membership of a parent.
func (rd *Reader) ReadSubIssues(ctx context.Context, o *Observation) error {
	var err error
	if o.SubIssues, err = rd.GitHub.SubIssues(ctx, o.Issue.Number); err != nil {
		return err
	}
	o.PendingMembership, err = rd.Store.PendingFiling(o.Issue.Number)
	return err
}

func (rd *Reader) observeClosing(ctx context.Context, n int, pr *github.PR, doc issue.Document) (bool, error) {
	if doc.Ledger.CompletedPR(pr.Number) ||
		doc.Completing != nil && doc.Completing.PR == pr.Number {
		return true, nil
	}
	if rd.Publisher.LegacyPR(doc, pr) == pr.Number {
		return true, nil
	}
	if last, _ := doc.Ledger.LastCompletion(); last != nil || doc.Closing != nil {
		return false, nil
	}
	legacy, err := rd.legacyClosing(ctx, n, rd.Trusts)
	if err != nil || legacy == nil {
		return false, err
	}
	// Preserve the legacy filing confirmation under its PR identity so a
	// later observation does not need the closing comment.
	var recorded bool
	_, err = rd.Store.Update(n, func(d *issue.Document) bool {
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
func (rd *Reader) legacyClosing(ctx context.Context, n int, trusted func(login string) bool) (*issue.Closing, error) {
	comments, err := rd.GitHub.Comments(ctx, n)
	if err != nil {
		return nil, err
	}
	comments = slices.DeleteFunc(comments, func(c github.Comment) bool {
		published := rd.Store.Published(c.ID)
		return published
	})
	return issue.FindMarker[issue.Closing](comments, trusted, issue.KindClosing)
}

// RecordedPRHeld checks whether any covered PR still carries the label, even
// if it is closed or merged. Skip the reads when the issue or open PR already
// holds the issue.
func (rd *Reader) RecordedPRHeld(ctx context.Context, v github.Observation, l ledger.Ledger) (bool, error) {
	if !l.Escalated() || issue.Held(v.Issue, v.PR) {
		return false, nil
	}
	return issues.CoveredHoldPRHeld(l.Last().CoveredHoldPRs(), func(n int) (bool, error) {
		pr := v.PR
		if pr == nil || pr.Number != n {
			var err error
			pr, err = rd.GitHub.PR(ctx, n)
			if err != nil {
				return false, err
			}
		}
		return pr.HasLabel(issue.LabelActionNeeded), nil
	}, github.IsNotFound)
}

func architectureStats(doc issue.Document) status.ArchitectureStats {
	var stats status.ArchitectureStats
	more := map[string]bool{}
	for _, a := range doc.Ledger.Attempts {
		if a.Role == config.RoleArchitecture && a.Outcome == ledger.OutcomeMore {
			more[ledger.TimeKey(a.Started)] = true
		}
	}
	for _, pr := range doc.PullRequests {
		if len(pr.Scouts) == 0 {
			continue
		}
		stats.ScoutedPRs++
		stats.ScoutRuns += len(pr.Scouts)
		for _, r := range pr.Scouts {
			if len(r.Value.Candidates) == 0 {
				stats.EmptyScoutRuns++
			}
		}
		for _, r := range pr.Architectures {
			if more[ledger.TimeKey(r.Value)] {
				stats.More++
			}
		}
	}
	return stats
}
