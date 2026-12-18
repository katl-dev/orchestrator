package workitem

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/logread"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

const interval = time.Minute

type issueSource interface {
	Issue(context.Context, int) (github.Issue, error)
	KnownIssue(context.Context, int) (github.Issue, error)
	RefreshIssue(context.Context, int) (github.Issue, error)
	InvalidateIssue(int)
}

type repository interface {
	github.AppCommentSource
	CreateComment(context.Context, int, string) (int64, error)
	DeleteComment(context.Context, int64) error
	BranchActivity(context.Context, string) ([]github.Activity, error)
	BranchPullRequests(context.Context, string) ([]github.PR, error)
	ChangedPaths(ctx context.Context, base, commit string) (github.ChangedPaths, error)
	ComparePatches(context.Context, string, string) ([]byte, error)
	CompareCommits(context.Context, string, string) ([]github.ComparedCommit, error)
	AddBlockedBy(context.Context, int, int) error
	MergeCheckRuns(context.Context, string) ([]github.MergeCheckRun, error)
	FirstFailureAnnotation(context.Context, int64) (*github.CheckAnnotation, error)
	JobLog(context.Context, int64, int) ([]byte, error)
	TreeDiff(ctx context.Context, from, to string) (github.ChangedPaths, error)
	KeepCheck(context.Context, time.Time, *github.KeyedCreate, github.Check, func(context.Context) error) (github.Progress, error)
	EnsureLabel(ctx context.Context, number int, label string) error
	CloseIssue(context.Context, int) error
	BranchHead(context.Context, string) (string, error)
	UpdateBranch(context.Context, string, string, string) error
}

type causeFiler interface {
	File(context.Context, filing.Batch) (filing.Result, time.Duration, error)
}

type reconciler struct {
	filer      causeFiler
	store      *controlplane.Store
	leases     *controlplane.Leases
	budget     *budget.Budget
	issues     issueSource
	repo       repository
	material   materialSource
	decisions  *decisions.Decisions
	moveBranch func(context.Context, controlplane.Key) (time.Duration, error)
	now        func() time.Time
	ciReports  map[string]ciReport
}

// NewController creates the controller for admitted WorkItems.
func NewController(store *controlplane.Store, leases *controlplane.Leases, pacing *budget.Budget, gh *github.Client, cache *github.Cache, admitter *admission.Admitter, holds *decisions.Decisions, filer *filing.Filer) (*controlplane.Controller, error) {
	r := newReconciler(store, leases, pacing, gh, cache, admitter, holds)
	if filer != nil {
		r.filer = filer
	}
	return controlplane.NewController(store, controlplane.WorkItem, interval, r.reconcile)
}

func newReconciler(store *controlplane.Store, leases *controlplane.Leases, pacing *budget.Budget, repo repository, issues issueSource, material materialSource, holds *decisions.Decisions) reconciler {
	r := reconciler{
		store: store, leases: leases, budget: pacing, repo: repo, issues: issues, material: material, decisions: holds,
		now: time.Now, ciReports: make(map[string]ciReport),
	}
	r.moveBranch = controlplane.NewBranchStep(store, repo, r.labelBeforeMove)
	return r
}

// Deliberate duplication: merge.reconcile also runs hold maintenance alongside
// its main step. Share the scheduling when another controller needs both.
func (r reconciler) reconcile(ctx context.Context, key controlplane.Key) (time.Duration, error) {
	holdAfter, holdErr := r.stepRemovalHolds(ctx, key)
	filingAfter, filingErr := r.stepRemovalFilings(ctx, key)
	if filingAfter > 0 && (holdAfter == 0 || filingAfter < holdAfter) {
		holdAfter = filingAfter
	}
	after, err := r.step(ctx, key)
	// Posting is independent of dispatch and uses any plan just recorded by step.
	postAfter, postErr := r.postPlans(ctx, key)
	for _, next := range []time.Duration{holdAfter, postAfter} {
		if next > 0 && (after == 0 || next < after) {
			after = next
		}
	}
	return after, errors.Join(holdErr, filingErr, err, postErr)
}

func (r reconciler) step(ctx context.Context, key controlplane.Key) (_ time.Duration, err error) {
	defer func() {
		if err != nil {
			r.leases.Withdraw(key.ID)
		}
	}()
	branchWait, err := r.moveBranch(ctx, key)
	if err != nil {
		return 0, err
	}
	row, err := r.store.Get(ctx, key)
	if err != nil {
		return 0, err
	}
	if row.Revision == 0 {
		// Branch moves are also queued for attempts predating WorkItem admission.
		r.leases.Withdraw(key.ID)
		delete(r.ciReports, key.ID)
		return branchWait, nil
	}
	wait := interval
	if branchWait > 0 {
		wait = min(wait, branchWait)
	}
	cfg, configCommit, configured := r.store.Target()
	if !configured {
		r.leases.Withdraw(key.ID)
		delete(r.ciReports, key.ID)
		return wait, nil
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return 0, fmt.Errorf("decode WorkItem %s: %w", key.ID, err)
	}
	facts, err := r.observe(ctx, key, item, cfg.Risk.Label, cfg.Work.ReviewRounds, false)
	if err != nil {
		return 0, err
	}
	newHead := item.observeCheckHead(facts.PR, r.now())
	checks, err := r.observeChecks(ctx, key, cfg, Branch(item.Issue), item.Checks, &facts)
	if err != nil {
		if newHead {
			// Clear the previous head's evidence even if GitHub could not
			// report the checks. The revision fences this observation.
			err = errors.Join(err, r.writeItem(ctx, key, row, item, row.Phase, "observed pull request head"))
		}
		return 0, err
	}
	gateWait, err := r.maintainGateChecks(ctx, key, facts.PR)
	if err != nil {
		return 0, err
	}
	if gateWait > 0 {
		wait = min(wait, gateWait)
	}
	advanceWait, oversized, err := r.advance(ctx, key, row, item, facts, cfg, configCommit, checks)
	if advanceWait > 0 {
		wait = min(wait, advanceWait)
	}
	if err != nil {
		return wait, err
	}
	return r.stepStopHolds(ctx, key, item.Issue, facts, oversized, wait)
}

// MergeReadiness computes readiness from current facts before a merge write.
func MergeReadiness(store *controlplane.Store, gh *github.Client, cache *github.Cache) func(context.Context, controlplane.Key) (int, string, error) {
	r := reconciler{store: store, repo: gh, issues: cache, now: time.Now}
	return r.mergeReady
}

func (r reconciler) mergeReady(ctx context.Context, key controlplane.Key) (int, string, error) {
	cfg, _, configured := r.store.Target()
	if !configured {
		return 0, "", nil
	}
	row, err := r.store.Get(ctx, key)
	if err != nil || row.Revision == 0 {
		return 0, "", err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return 0, "", fmt.Errorf("decode WorkItem %s: %w", key.ID, err)
	}
	facts, err := r.observe(ctx, key, item, cfg.Risk.Label, cfg.Work.ReviewRounds, true)
	if err != nil {
		return 0, "", err
	}
	if facts.verdict() == review.Approve {
		item.observeCheckHead(facts.PR, r.now())
		if _, err := r.observeChecks(ctx, key, cfg, Branch(item.Issue), item.Checks, &facts); err != nil {
			return 0, "", err
		}
	}
	pr, head := readyHead(facts)
	return pr, head, nil
}

func readyHead(f Facts) (int, string) {
	if phase, _ := Compute(f); phase == ReadyToMerge {
		return f.PR.Number, f.PR.Head
	}
	return 0, ""
}

func (r reconciler) observe(ctx context.Context, key controlplane.Key, item itemRecord, riskLabel string, reviewRounds int, liveIssue bool) (Facts, error) {
	f := Facts{Plans: item.Plans, triageDecisions: item.TriageDecisions, ReviewRounds: reviewRounds}
	attempts, err := r.store.WorkItemAttempts(ctx, key.ID)
	if err != nil {
		return Facts{}, err
	}
	f.Attempts = attempts

	if item.ClosedObserved && !liveIssue {
		// After confirming closure, rely on the repository resync or an issue
		// webhook to surface a reopen. A cold cache or an evicted closed issue
		// needs no individual lookup. Attempts still need settlement.
		issue, err := r.issues.KnownIssue(ctx, item.Issue)
		if errors.Is(err, github.ErrNotFound) || err == nil && issue.State == "CLOSED" {
			f.IssueClosed = true
			return f, nil
		}
		if err != nil {
			return Facts{}, err
		}
	}

	prs, err := r.repo.BranchPullRequests(ctx, Branch(item.Issue))
	if err != nil {
		return Facts{}, fmt.Errorf("list pull requests for WorkItem %s: %w", key.ID, err)
	}
	merge, row, err := LoadMerge(ctx, r.store, key)
	if err != nil {
		return Facts{}, err
	}
	// The removal holds the item from the moment its statement is decided
	// until release is recorded, even if the Decision or the PR is absent.
	f.Hold = slices.ContainsFunc(merge.Removals, MergeRemoval.holdPending)
	if len(prs) != 0 {
		pr := slices.MaxFunc(prs, func(a, b github.PR) int { return cmp.Compare(a.Number, b.Number) })
		f.PR = &PRFact{
			Number: pr.Number, Base: pr.BaseRef, BaseOID: pr.BaseOID, Head: pr.HeadOID, AuthorID: pr.Author.ID,
			Merged: pr.Merged || pr.State == "MERGED", Closed: pr.State == "CLOSED",
		}
		if merge.PR == pr.Number {
			f.Queued = row.Phase == MergeQueued
			f.PR.Merged = f.PR.Merged || row.Phase == MergeMerged
		}
		f.Hold = f.Hold || merge.Hold != "" || slices.ContainsFunc(prs, func(pr github.PR) bool {
			return pr.State == "OPEN" && !pr.Merged && slices.ContainsFunc(pr.Labels, isActionNeeded)
		})
		f.Removal.Unsettled = merge.HasUnsettledRemoval(pr.Number, pr.HeadOID)
		f.Removal.Real = latestRealRemoval(merge, pr.Number, pr.HeadOID) != nil
		f.Removal.Judged = f.Removal.Real
	}

	read := r.issues.Issue
	if liveIssue {
		read = r.issues.RefreshIssue
	}
	if f.PR != nil && f.PR.Merged {
		// A cached OPEN from before our close would look like a reopen once
		// the checkpoint exists. Read now both to distinguish those cases
		// and before writing the close.
		read = r.issues.RefreshIssue
	}
	snapshot, err := read(ctx, item.Issue)
	if errors.Is(err, github.ErrNotFound) {
		f.IssueClosed = true
		f.PR = nil
		return f, nil
	}
	if err != nil {
		return Facts{}, fmt.Errorf("read WorkItem issue %s: %w", key.ID, err)
	}
	f.IssueClosed = snapshot.State == "CLOSED"
	if f.PR != nil && f.PR.Merged && !f.IssueClosed {
		f.ReopenedAfterMerge, err = r.store.StepRecorded(ctx, key, closeStep(f.PR.Number))
		if err != nil {
			return Facts{}, err
		}
	}
	for label := range snapshot.Labels {
		f.Hold = f.Hold || isActionNeeded(label)
		f.Risky = f.Risky || riskLabel != "" && strings.EqualFold(riskLabel, label)
	}
	if f.IssueClosed {
		return f, nil
	}
	if err := r.readSteering(ctx, item.Issue, &f); err != nil {
		return Facts{}, err
	}
	f.Reviews, err = itemReviews(ctx, r.store, key)
	return f, err
}

func isActionNeeded(label string) bool {
	return issues.SameLabel(label, issues.ActionNeededLabel)
}

func (r reconciler) readSteering(ctx context.Context, issue int, f *Facts) error {
	holds, err := decisions.ListHolds(ctx, r.store)
	if err != nil {
		return err
	}
	for _, hold := range holds {
		if hold.Number != issue {
			continue
		}
		f.Hold = f.Hold || hold.Active()
		if hold.Phase == string(decisions.Released) && hold.Released.After(f.lastRelease) {
			f.lastRelease = hold.Released
		}
		if hold.Category == decisions.HoldStop {
			if hold.Phase == string(decisions.Released) {
				f.releasedStops = append(f.releasedStops, hold.Cause)
			} else if hold.Active() {
				f.activeStopHolds = append(f.activeStopHolds, hold.Cause)
			}
		}
	}
	asks, err := decisions.ListDecisions(ctx, r.store)
	if err != nil {
		return err
	}
	targetsItem := func(number int) bool { return number == issue || f.PR != nil && number == f.PR.Number }
	f.Unanswered = slices.ContainsFunc(asks, func(ask decisions.DecisionView) bool {
		return targetsItem(ask.Target) && ask.Unanswered()
	})
	if f.Unanswered {
		return nil
	}
	approvals, err := decisions.ListApprovals(ctx, r.store)
	if err != nil {
		return err
	}
	f.Unanswered = slices.ContainsFunc(approvals, func(approval decisions.ApprovalView) bool {
		return targetsItem(approval.Number) && approval.Open()
	})
	return nil
}

// advance reports whether dispatch needs a hold for an oversized triage brief.
func (r reconciler) advance(ctx context.Context, key controlplane.Key, row controlplane.Resource, item itemRecord, f Facts, cfg target.Config, configCommit string, checks *checkObservation) (time.Duration, bool, error) {
	phase, rule := Compute(f)
	role := ""
	attemptBusy := slices.ContainsFunc(f.Attempts, busy)
	if !attemptBusy {
		role = nextRole(phase, f)
	}
	if role == "" {
		r.leases.Withdraw(key.ID)
	}
	if rule != fixRule || role == "" {
		delete(r.ciReports, key.ID)
	}
	merged := phase == Done && f.PR != nil && f.PR.Merged
	if merged && f.IssueClosed {
		// Keep the close checkpoint durable before marking observation
		// complete, so a restart can still distinguish a reopen.
		if err := r.recordIssueClosed(ctx, key, f.PR.Number); err != nil {
			return 0, false, err
		}
	}
	// A still-open PR can merge while the issue is closed. Keep observing it
	// until the close checkpoint can record that merge.
	closedObserved := f.IssueClosed && (f.PR == nil || f.PR.Closed || f.PR.Merged)
	newlyClosed := closedObserved && !item.ClosedObserved
	item.NextRole = role
	item.ClosedObserved = closedObserved
	if newlyClosed || merged && f.IssueClosed {
		// A fresh close observation can supersede a cached OPEN. Invalidate
		// once so the next pass can use the cache without treating it as a reopen.
		r.issues.InvalidateIssue(item.Issue)
	}
	err := r.writeItem(ctx, key, row, item, string(phase), fmt.Sprintf("rule %d: %s", rule, phase))
	if errors.Is(err, controlplane.ErrConflict) {
		r.leases.Withdraw(key.ID)
		r.store.Requeue(key)
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if phase == Done || f.PR == nil || f.PR.Closed || f.PR.Merged {
		if err := r.store.ClearHeadWait(ctx, key); err != nil {
			return 0, false, err
		}
	}
	// The attempt's state fences repeated settlement. The store's
	// notification schedules the next decision from the settled result.
	for _, attempt := range f.Attempts {
		if attempt.State == measures.StateEnded {
			after, err := r.settleAttempt(ctx, key, item.Issue, f, attempt)
			return after, false, err
		}
	}
	if merged && !f.IssueClosed {
		return 0, false, r.closeAfterMerge(ctx, key, item.Issue, f.PR.Number)
	}
	if phase == SettleRemoval {
		return 0, false, r.decideRemoval(ctx, key, f.PR, item.Issue, f.Attempts)
	}
	if role != "" {
		var runs []github.MergeCheckRun
		if checks != nil {
			runs = checks.runs
		}
		oversized, err := r.dispatch(ctx, key, item, f, rule, role, nextGeneration(f.Attempts), cfg.Work.ReadyLabel, runs)
		return 0, oversized, err
	}
	if !attemptBusy && (rule == fixRule+1 || rule == fixRule+2) && checks != nil && len(checks.runnerGates) != 0 {
		after, err := r.runnerGates(ctx, key, item.Issue, *f.PR, f.Attempts, cfg.Gates, configCommit, checks)
		return after, false, err
	}
	return 0, false, nil
}

func (r reconciler) writeItem(ctx context.Context, key controlplane.Key, row controlplane.Resource, item itemRecord, phase, cause string) error {
	data, err := json.Marshal(item)
	if err != nil {
		return err
	}
	_, err = r.store.Write(ctx, key, controlplane.Change{
		ExpectedRevision: row.Revision, Phase: phase, Data: data, Cause: cause,
	})
	return err
}

func nextGeneration(attempts []controlplane.AttemptRecord) int64 {
	var generation int64
	for _, attempt := range attempts {
		generation = max(generation, attempt.Generation)
	}
	return generation + 1
}

func (r reconciler) settleAttempt(ctx context.Context, key controlplane.Key, issue int, f Facts, attempt controlplane.AttemptRecord) (time.Duration, error) {
	if attempt.Role == logread.Role || attempt.Role == journeyJudge {
		return 0, r.settleRemovalAttempt(ctx, key, issue, f.PR, attempt)
	}
	var after time.Duration
	var err error
	switch {
	case attempt.GateRun != nil:
		if attempt.GateResult != nil {
			var progress github.Progress
			progress, err = r.keepFinishedGate(ctx, key, f.PR, attempt)
			if err != nil || !progress.Done {
				return progress.After, err
			}
			after = progress.After
		}
	case authorStop(attempt):
		_, err = validateStop(attempt)
	case attempt.EnvironmentError == "" && attempt.Outcome == measures.OutcomeDone:
		switch attempt.Role {
		case planner:
			var plan Plan
			plan, err = r.readPlan(ctx, attempt)
			if err == nil {
				err = RecordPlan(ctx, r.store, issue, plan)
			}
		case triager:
			var decision triageDecision
			decision, err = r.readTriageDecision(ctx, attempt, f)
			if err == nil {
				err = recordTriageDecision(ctx, r.store, issue, decision)
			}
		}
	}
	var invalid *roles.Invalid
	switch {
	case errors.As(err, &invalid):
		for _, problem := range invalid.Problems {
			slog.Warn("rejected attempt result", "role", attempt.Role, "attempt", attempt.ID, "path", problem.LogPath())
		}
		_, err := r.store.SettleFailed(ctx, attempt.ID)
		return 0, err
	case errors.Is(err, controlplane.ErrConflict):
		r.store.Requeue(key)
		return 0, nil
	case err != nil:
		return 0, err
	}
	_, err = r.store.SettleApplied(ctx, attempt.ID)
	return after, err
}

func (r reconciler) readTriageDecision(ctx context.Context, attempt controlplane.AttemptRecord, f Facts) (triageDecision, error) {
	files, err := r.readResultFiles(ctx, attempt)
	if err != nil {
		return triageDecision{}, err
	}
	var result struct{ Action string }
	if err := json.Unmarshal(attempt.Result, &result); err != nil {
		return triageDecision{}, err
	}
	if result.Action == "change" && !canChangePlan(latestPlan(f.Plans)) {
		return triageDecision{}, &roles.Invalid{Problems: []roles.Problem{{Path: "action", Message: "change requires a readable plan"}}}
	}
	return triageDecision{Generation: attempt.Generation, Result: attempt.Result, Replacement: string(files["replacement.md"])}, nil
}

func (r reconciler) readPlan(ctx context.Context, attempt controlplane.AttemptRecord) (Plan, error) {
	files, err := r.readResultFiles(ctx, attempt)
	if err != nil {
		return Plan{}, err
	}
	var result struct {
		Status string     `json:"status"`
		Risk   []PlanRisk `json:"risk"`
	}
	if err := json.Unmarshal(attempt.Result, &result); err != nil {
		return Plan{}, err
	}
	if result.Status != "plan" {
		return Plan{}, &roles.Invalid{Problems: []roles.Problem{{Path: "status", Message: "expected plan"}}}
	}
	// The planner runs before a pull request exists. Head names the PR head
	// a plan covers, so the default branch checkout does not belong here.
	return Plan{Generation: attempt.Generation, Attempt: attempt.ID, Text: string(files["plan.md"]), Risk: result.Risk}, nil
}

func (r reconciler) readResultFiles(ctx context.Context, attempt controlplane.AttemptRecord) (map[string][]byte, error) {
	template, err := roles.Load(attempt.Role)
	if err != nil {
		return nil, err
	}
	if err := template.Validate(attempt.Result, roles.Context{}); err != nil {
		return nil, err
	}
	rounds, err := r.store.AttemptRoundFiles(ctx, attempt.ID)
	if err != nil {
		return nil, err
	}
	files := rounds[1]
	if err := template.ValidateFiles(attempt.Result, files); err != nil {
		return nil, err
	}
	return files, nil
}

const failuresBeforeDebugger = 2

func failed(a controlplane.AttemptRecord) bool {
	return a.State == measures.StateExpired || a.State == measures.StateSettled &&
		(a.Settlement == measures.SettlementFenced ||
			a.Settlement == measures.SettlementApplied && a.Outcome == measures.OutcomeFailed)
}

func nextRole(phase Phase, f Facts) string {
	var role string
	switch phase {
	case ToPlan:
		if f.currentStop().phase == ToPlan {
			return planner
		}
		role = planner
	case Ready, ToImplement, ToFix:
		role = implementer
	case ToTriage:
		if f.currentStop().grantTriager {
			return triager
		}
		return ""
	default:
		return ""
	}
	// The store orders attempts by generation. The state of a single record
	// can change from expired to fenced without becoming a second failure.
	failures := 0
	for i := len(f.Attempts) - 1; i >= 0; i-- {
		a := f.Attempts[i]
		if a.GateRun != nil || a.Role == triager || a.EnvironmentError != "" || a.Role == controlplane.RebaseRole || a.Role == logread.Role || a.Role == journeyJudge {
			continue
		}
		if !failed(a) {
			break
		}
		failures++
		if failures == failuresBeforeDebugger {
			return debugger
		}
		switch a.Role {
		case planner, implementer, debugger:
			role = a.Role
		}
	}
	return role
}

func (r reconciler) dispatch(ctx context.Context, key controlplane.Key, item itemRecord, f Facts, rule int, role string, generation int64, readyLabel string, runs []github.MergeCheckRun) (bool, error) {
	profile, ok := r.budget.Choose(role, 0, nil)
	if !ok {
		r.leases.Withdraw(key.ID)
		return false, nil
	}
	_, defaultHead, _ := r.store.Target()
	grant := controlplane.Grant{
		WorkItem: key.ID, Role: role, Charged: []int{item.Issue}, StartHead: defaultHead,
		Profile: profile.String(), Rates: r.budget.Rates(profile),
	}
	if role == implementer || role == debugger {
		grant.WritesBranch, grant.Branch = true, Branch(item.Issue)
		if f.PR != nil && !f.PR.Closed && !f.PR.Merged {
			// Every PR on the branch contributes native facts. A delivery on
			// an open PR requires one that the App opened.
			app, err := r.repo.AppAccountID(ctx)
			if err != nil || app != f.PR.AuthorID {
				r.leases.Withdraw(key.ID)
				return false, err
			}
			admitted, err := r.material.HeadAdmitted(ctx, key, grant.Branch, f.PR.Head)
			if err != nil || !admitted {
				r.leases.Withdraw(key.ID)
				return false, err
			}
			grant.StartHead = f.PR.Head
		} else {
			head, err := r.repo.BranchHead(ctx, grant.Branch)
			if err != nil {
				return false, err
			}
			grant.InitialBranchHead = &head
		}
	}
	brief, admitted, err := r.brief(ctx, item, f, role, generation, readyLabel)
	if err != nil || !admitted {
		r.leases.Withdraw(key.ID)
		return false, err
	}
	job := controlplane.Job{
		Grant: grant, Slots: map[string]int{"agent": 1},
		Brief: brief, Generation: generation,
	}
	if rule == removalFixRule {
		merge, _, err := LoadMerge(ctx, r.store, key)
		if err != nil {
			return false, err
		}
		if removal := latestRealRemoval(merge, f.PR.Number, f.PR.Head); removal != nil {
			// Leave room in the sync reply for the lease's other fields.
			limit := min(removalEvidenceLimit, apitransport.MaxMessageSize*3/4-len(job.Brief))
			if limit > 100 {
				reason := evidencePrefix(removal.VerdictReason, limit/4)
				job.Brief += "\n## Merge queue removal\n\n" + reason + "\n"
				job.Brief += removal.jobEvidence(nil, nil, limit-len(reason)-32)
			}
		}
	}
	if role == triager && !apiserver.LeaseFits(controlplane.LeaseGrant{
		Role: grant.Role, Profile: grant.Profile, Brief: job.Brief, Slots: job.Slots, StartHead: grant.StartHead,
	}) {
		r.leases.Withdraw(key.ID)
		return true, nil
	}
	if rule == fixRule && (role == implementer || role == debugger) && f.ChecksFailed {
		report, err := r.failedChecks(ctx, key.ID, item.Checks, runs)
		if err != nil {
			return false, err
		}
		job.Brief += "\n## Failed checks\n\n" + report.text
		job.Files = report.files
		job.TrimFileTails = true
	}
	// Want replaces demand by WorkItem. Sync consumes it once and checks that
	// the grant still has the generation this brief was made for.
	return false, r.leases.Want(job)
}

func closeStep(pr int) string { return fmt.Sprintf("closed:%d", pr) }

func (r reconciler) closeAfterMerge(ctx context.Context, key controlplane.Key, issue, pr int) error {
	// The step records an observed or successful close. A repeated pass first
	// reads the current issue from GitHub, so a lost PATCH response is recovered
	// from the closed state and a reopen after the checkpoint stays open.
	if err := r.repo.CloseIssue(ctx, issue); err != nil {
		return err
	}
	return r.recordIssueClosed(ctx, key, pr)
}

func (r reconciler) recordIssueClosed(ctx context.Context, key controlplane.Key, pr int) error {
	_, err := r.store.RecordEventOnce(ctx, key, closeStep(pr), fmt.Sprintf("issue closed after merge of #%d", pr))
	return err
}
