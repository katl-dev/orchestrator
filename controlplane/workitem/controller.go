package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	journeyjudge "github.com/katl-dev/orchestrator/controlplane/judge"
	"github.com/katl-dev/orchestrator/controlplane/logread"
	"github.com/katl-dev/orchestrator/controlplane/selection"
	"github.com/katl-dev/orchestrator/field"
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
	IssueFields() ([]issues.SingleSelectField, bool)
	OpenIssues() []github.Issue
	Issue(context.Context, int) (github.Issue, error)
	KnownIssue(context.Context, int) (github.Issue, error)
	RefreshIssue(context.Context, int) (github.Issue, error)
	PR(context.Context, int) (github.PR, error)
	RefreshPR(context.Context, int) (github.PR, error)
	InvalidateIssue(int)
}

// cachedIssue avoids fetching historical closed issues individually. Once
// closure has been observed, resync and webhooks surface any reopen.
func (item itemRecord) cachedIssue(ctx context.Context, source issueSource) (github.Issue, error) {
	if item.ClosedObserved {
		return source.KnownIssue(ctx, item.Issue)
	}
	return source.Issue(ctx, item.Issue)
}

type repository interface {
	github.AppCommentSource
	github.AppPullRequestSource
	PRComments(context.Context, int) ([]github.Comment, error)
	CreateComment(context.Context, int, string) (int64, error)
	UpdateComment(context.Context, int64, string) error
	DeleteComment(context.Context, int64) error
	BranchActivity(context.Context, string) ([]github.Activity, error)
	CreatePullRequest(ctx context.Context, base, head, title, body string) (int64, error)
	EditPullRequest(ctx context.Context, n int, title, body string) error
	ClosePullRequest(context.Context, int) error
	OpenPullRequestsBasedOn(context.Context, string) ([]int, error)
	DefaultBranch(context.Context) (string, error)
	ChangedPaths(ctx context.Context, base, commit string) (github.ChangedPaths, error)
	ComparePatches(context.Context, string, string) ([]byte, error)
	CompareCommits(context.Context, string, string) ([]github.ComparedCommit, error)
	AddBlockedBy(context.Context, int, int) error
	RemoveBlockedBy(context.Context, int, int) error
	OpenDependants(context.Context, int) ([]github.IssueRef, error)
	MergeCheckRuns(context.Context, string) ([]github.MergeCheckRun, error)
	FirstFailureAnnotation(context.Context, int64) (*github.CheckAnnotation, error)
	JobLog(context.Context, int64, int) ([]byte, error)
	TreeDiff(ctx context.Context, from, to string) (github.ChangedPaths, error)
	KeepReview(context.Context, time.Time, string, int, string, github.ReviewOutput, *github.ReviewRecord, github.Scope) (github.Progress, error)
	ReviewHTMLURL(int, int64) string
	LineAdded(context.Context, string, string, field.Location) (review.Added, error)
	KeepCheck(context.Context, time.Time, *github.KeyedCreate, github.Check, func(context.Context) error) (github.Progress, error)
	EnsureLabel(ctx context.Context, number int, label string) error
	AddLabel(ctx context.Context, number int, label string) error
	RemoveLabel(ctx context.Context, number int, label string) error
	CloseIssue(context.Context, int) error
	BranchHead(context.Context, string) (string, error)
	UpdateBranch(context.Context, string, string, string) error
	DeleteBranchAtHead(context.Context, string, string) error
}

type draftFiler interface {
	StrongOpenIssues(context.Context, filing.Batch) ([][]issues.Issue, error)
	File(context.Context, filing.Batch) (filing.Result, time.Duration, error)
	Workflows(context.Context, int) (filing.IssueWorkflows, error)
}

type reconciler struct {
	filer         draftFiler
	store         *controlplane.Store
	leases        *controlplane.Leases
	budget        *budget.Budget
	issues        issueSource
	repo          repository
	material      materialSource
	admitSource   func(context.Context, github.Issue, string) (admission.IssueAdmission, error)
	editSource    func(context.Context, int, string) error
	decisions     *decisions.Decisions
	moveBranch    func(context.Context, controlplane.Key) (time.Duration, error)
	now           func() time.Time
	ciReports     map[string]ciReport
	reviewMatches map[string]reviewMatchSnapshot
}

// NewController creates the controller for admitted WorkItems.
func NewController(store *controlplane.Store, leases *controlplane.Leases, pacing *budget.Budget, gh *github.Client, cache *github.Cache, admitter *admission.Admitter, holds *decisions.Decisions, filer *filing.Filer) (*controlplane.Controller, error) {
	r := newReconciler(store, leases, pacing, gh, cache, admitter, holds)
	r.admitSource, r.editSource = admitter.EvaluateIssue, gh.EditIssueBody
	if filer != nil {
		r.filer = filer
	}
	return controlplane.NewController(store, controlplane.WorkItem, interval, r.reconcile)
}

func newReconciler(store *controlplane.Store, leases *controlplane.Leases, pacing *budget.Budget, repo repository, issues issueSource, material materialSource, holds *decisions.Decisions) reconciler {
	r := reconciler{
		store:         store,
		leases:        leases,
		budget:        pacing,
		repo:          repo,
		issues:        issues,
		material:      material,
		decisions:     holds,
		now:           time.Now,
		ciReports:     make(map[string]ciReport),
		reviewMatches: make(map[string]reviewMatchSnapshot),
	}
	r.moveBranch = controlplane.NewBranchStep(store, repo, r.labelBeforeMove)
	return r
}

// Deliberate duplication: merge.reconcile also runs hold maintenance alongside
// its main step. Share the scheduling when another controller needs both.
func (r reconciler) reconcile(ctx context.Context, key controlplane.Key) (time.Duration, error) {
	holdAfter, holdErr := r.stepRemovalHolds(ctx, key)
	filingAfter, filingErr := r.stepRemovalFilings(ctx, key)
	journeyAfter, journeyErr := r.stepJourneyFilings(ctx, key)
	cycleAfter, cycleErr := r.stepCycleHolds(ctx, key)
	after, displayClear, err := r.step(ctx, key)
	after = controlplane.Sooner(after, controlplane.Sooner(holdAfter, controlplane.Sooner(filingAfter, controlplane.Sooner(journeyAfter, cycleAfter))))
	resetAfter, resetErr := r.postResets(ctx, key)
	after = controlplane.Sooner(after, resetAfter)
	// Posting is independent of dispatch but waits for a known, unheld item.
	if displayClear {
		clear, checkErr := r.displayPublicationClear(ctx, key)
		err = errors.Join(err, checkErr)
		if clear {
			postAfter, postErr := r.postPlans(ctx, key)
			evidenceAfter, evidenceErr := r.publishEvidence(ctx, key)
			after = controlplane.Sooner(after, controlplane.Sooner(postAfter, evidenceAfter))
			err = errors.Join(err, postErr, evidenceErr)
		}
	}
	return after, errors.Join(holdErr, filingErr, journeyErr, cycleErr, err, resetErr)
}

func (r reconciler) displayPublicationClear(ctx context.Context, key controlplane.Key) (bool, error) {
	// advance can record a removal hold before it has a Decision row, or
	// record a stop hold after observe read the Decisions.
	merge, _, err := LoadMerge(ctx, r.store, key)
	if err != nil || merge.hasPendingRemovalHold() {
		return false, err
	}
	holds, err := decisions.ListHolds(ctx, r.store)
	if err != nil {
		return false, err
	}
	// Deliberate duplication: readSteering also matches active holds by
	// issue. Share the filter when another caller needs only active matches.
	return !slices.ContainsFunc(holds, func(hold decisions.HoldView) bool {
		return hold.Active() && strconv.Itoa(hold.Number) == key.ID
	}), nil
}

func (m MergeRecord) hasPendingRemovalHold() bool {
	return slices.ContainsFunc(m.Removals, MergeRemoval.holdPending)
}

func (r reconciler) step(ctx context.Context, key controlplane.Key) (_ time.Duration, displayClear bool, err error) {
	var labelErr error
	defer func() {
		if err != nil {
			r.leases.Withdraw(key.ID)
		}
		// A display write can retry independently of delivery and dispatch.
		if labelErr != nil {
			err = errors.Join(err, labelErr)
		}
	}()
	branchWait, err := r.moveBranch(ctx, key)
	if err != nil {
		return 0, false, err
	}
	row, err := r.store.Get(ctx, key)
	if err != nil {
		return 0, false, err
	}
	if row.Revision == 0 {
		// Branch moves are also queued for attempts predating WorkItem admission.
		r.leases.Withdraw(key.ID)
		delete(r.ciReports, key.ID)
		return branchWait, false, nil
	}
	wait := interval
	if branchWait > 0 {
		wait = min(wait, branchWait)
	}
	cfg, configCommit, configured := r.store.Target()
	if !configured {
		r.leases.Withdraw(key.ID)
		delete(r.ciReports, key.ID)
		return wait, false, nil
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return 0, false, fmt.Errorf("decode WorkItem %s: %w", key.ID, err)
	}
	observed, err := r.observeItem(ctx, key, item, cfg, false)
	if err != nil {
		return 0, false, err
	}
	facts := observed.Facts
	displayClear = !facts.Hold && !observed.holdUnknown
	manualWait, err := r.stepManualHold(ctx, key, item.Issue, observed)
	if err != nil {
		return 0, false, err
	}
	wait = controlplane.Sooner(wait, manualWait)
	if facts.pendingTriage() != nil {
		after, err := r.advance(ctx, key, row, item, facts, cfg, configCommit, nil)
		return controlplane.Sooner(after, manualWait), displayClear, err
	}
	priorityWriteDue := displayClear && (facts.priorityLabels.add != "" || len(facts.priorityLabels.remove) != 0)
	if priorityWriteDue || copyJourneyMarkDue(item, facts, cfg.Labels) {
		confirmed, err := r.confirmIssue(ctx, key, item.Issue, cfg, &facts)
		if err != nil || !confirmed {
			return 0, false, err
		}
	}
	seededWorkflow := false
	lookUpOrigin := item.FilingOrigin == nil && (!facts.IssueClosed || item.mergedJourneyMayNeedOrigin(facts))
	lookUpWorkflow := !item.WorkflowSeeded && !facts.IssueClosed
	if r.filer != nil && (lookUpOrigin || lookUpWorkflow) {
		workflows, err := r.filer.Workflows(ctx, item.Issue)
		if err != nil {
			return 0, displayClear, err
		}
		if lookUpWorkflow {
			item.seedWorkflow(workflows.Original)
			seededWorkflow = true
		}
		if draft := workflows.Original; item.FilingOrigin == nil && draft != nil && draft.Origin != nil {
			facts.filingOrigin = *draft.Origin
		}
	}
	seededOrigin := item.FilingOrigin == nil && (seededWorkflow || lookUpOrigin && r.filer != nil || facts.filingOrigin.Key != "")
	if seededOrigin {
		item.FilingOrigin = &facts.filingOrigin
	}
	if seededWorkflow || seededOrigin {
		if err := r.saveItemProgress(ctx, key, &row, item); err != nil {
			return 0, displayClear, err
		}
	}
	item.HeadRisk = facts.headRisk
	if displayClear {
		labelErr = r.writePriorityLabels(ctx, facts)
	}
	if err := r.recoverJourneySpec(ctx, key, &row, &item, facts.Attempts); err != nil {
		return 0, displayClear, err
	}
	if err := r.reconcileJourneyMark(ctx, key, &row, &item, facts, cfg.Labels); err != nil {
		return 0, displayClear, err
	}
	newHead := item.observeCheckHead(facts.PR, r.now())
	checks, err := r.observeChecks(ctx, key, cfg, Branch(item.Issue), item.Checks, &facts)
	if err != nil {
		if newHead {
			// Clear the previous head's evidence even if GitHub could not
			// report the checks. The revision fences this observation.
			err = errors.Join(err, r.writeItem(ctx, key, row, item, row.Phase, "observed pull request head"))
		}
		return 0, displayClear, err
	}
	gateWait, err := r.maintainGateChecks(ctx, key, facts.PR)
	if err != nil {
		return 0, displayClear, err
	}
	if gateWait > 0 {
		wait = min(wait, gateWait)
	}
	advanceWait, err := r.advance(ctx, key, row, item, facts, cfg, configCommit, checks)
	if advanceWait > 0 {
		wait = min(wait, advanceWait)
	}
	return wait, displayClear, err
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
	facts, err := r.observe(ctx, key, item, cfg, true)
	if err != nil {
		return 0, "", err
	}
	if facts.pendingTriage() != nil {
		return 0, "", nil
	}
	if facts.verdict() == review.Approve {
		item.observeCheckHead(facts.PR, r.now())
		if _, err := r.observeChecks(ctx, key, cfg, Branch(item.Issue), item.Checks, &facts); err != nil {
			return 0, "", err
		}
	}
	facts.DependencyWaiting = r.store.DependencyWaiting(item.Issue)
	pr, head := readyHead(facts)
	return pr, head, nil
}

func readyHead(f Facts) (int, string) {
	if phase, _ := Compute(f); phase == ReadyToMerge {
		return f.PR.Number, f.PR.Head
	}
	return 0, ""
}

func projectIssue(snapshot github.Issue, cfg target.Config) issueFacts {
	labels := slices.Collect(maps.Keys(snapshot.Labels))
	labelFacts := cfg.Labels.Read(labels, snapshot.Type)
	return issueFacts{
		kind:         labelFacts.Kind,
		closed:       snapshot.State == "CLOSED",
		actionNeeded: slices.ContainsFunc(labels, isActionNeeded),
		noPlan:       labelFacts.NoPlan,
		userFacing:   labelFacts.UserFacing,
		risk:         hasRiskLabel(snapshot, nil, cfg.Risk.Label),
	}
}

// confirmIssue checks the issue facts used to select work or write labels.
// A mismatch starts a new pass so derived facts are all read together.
func (r reconciler) confirmIssue(ctx context.Context, key controlplane.Key, issue int, cfg target.Config, f *Facts) (bool, error) {
	if f.confirmedIssue != nil {
		return true, nil
	}
	snapshot, err := r.issues.RefreshIssue(ctx, issue)
	if err != nil && !errors.Is(err, github.ErrNotFound) {
		return false, fmt.Errorf("confirm WorkItem issue %s: %w", key.ID, err)
	}
	live := issueFacts{closed: true}
	if err == nil {
		live = projectIssue(snapshot, cfg)
	}
	if live == f.issue {
		f.confirmedIssue = &snapshot
		return true, nil
	}
	// A resumable fix keeps its session deadline until the fresh pass
	// either replaces its demand or rules it out.
	r.leases.PauseDemand(key.ID)
	r.issues.InvalidateIssue(issue)
	r.store.Requeue(key)
	return false, nil
}

func (r reconciler) observe(ctx context.Context, key controlplane.Key, item itemRecord, cfg target.Config, liveIssue bool) (Facts, error) {
	observed, err := r.observeItem(ctx, key, item, cfg, liveIssue)
	return observed.Facts, err
}

type itemObservation struct {
	Facts
	holdUnknown   bool // The issue's labels were unavailable for display writes.
	issueLabelled bool
	labelledPR    int
}

func (r reconciler) observeItem(ctx context.Context, key controlplane.Key, item itemRecord, cfg target.Config, liveIssue bool) (itemObservation, error) {
	var observed itemObservation
	f := &observed.Facts
	*f = Facts{
		issueNumber:     item.Issue,
		Plans:           item.Plans,
		triageDecisions: item.TriageDecisions,
		prerequisites:   item.Prerequisites,
		ReviewRounds:    cfg.Work.ReviewRounds,
		headRisk:        item.HeadRisk,
		triageLimit:     cfg.Work.Triages,
	}
	if item.FilingOrigin != nil {
		f.filingOrigin = *item.FilingOrigin
	}
	f.DependencyWaiting, f.dependencyPendingOnly = r.store.DependencyWait(item.Issue)
	attempts, err := r.store.WorkItemAttempts(ctx, key.ID)
	if err != nil {
		return itemObservation{}, err
	}
	f.Attempts = attempts
	f.counterResets, err = r.store.CounterResets(ctx, item.Issue)
	if err != nil {
		return itemObservation{}, err
	}

	if item.ClosedObserved && !liveIssue && pendingTriage(item.TriageDecisions, true) == nil &&
		!item.journeyOutstandingAtClose(cfg.Journeys, f.resetThrough(math.MaxInt64)) {
		// After confirming closure, rely on the repository resync or an issue
		// webhook to surface a reopen. A cold cache or an evicted closed issue
		// needs no individual lookup. Attempts still need settlement.
		issue, err := item.cachedIssue(ctx, r.issues)
		if errors.Is(err, github.ErrNotFound) || err == nil && issue.State == "CLOSED" {
			f.IssueClosed = true
			f.issue = issueFacts{closed: true}
			if err == nil {
				f.issue = projectIssue(issue, cfg)
				observed.issueLabelled = f.issue.actionNeeded
				f.Hold = f.issue.actionNeeded
				f.IssueUserFacing = f.issue.userFacing
			}
			lateMark, markErr := r.observeLateJourneyMark(ctx, item, cfg.Labels)
			if markErr != nil || !lateMark {
				observed.holdUnknown = errors.Is(err, github.ErrNotFound)
				if markErr != nil {
					return observed, markErr
				}
				return observed, r.readHolds(ctx, item.Issue, f)
			}
			// Confirm the merged change from live facts before recording a
			// mark or commissioning a Planner for it.
			err = nil
		}
		if err != nil {
			return itemObservation{}, err
		}
	}

	prs, err := r.branchPullRequests(ctx, item)
	if err != nil {
		return itemObservation{}, fmt.Errorf("list pull requests for WorkItem %s: %w", key.ID, err)
	}
	merge, row, err := LoadMerge(ctx, r.store, key)
	if err != nil {
		return itemObservation{}, err
	}
	// The removal holds the item from the moment its statement is decided
	// until release is recorded, even if the Decision or the PR is absent.
	f.Hold = merge.hasPendingRemovalHold()
	pr := latestPullRequest(prs)
	for _, p := range prs {
		if p.Merged || p.State == "MERGED" {
			f.priorMergedPRs = append(f.priorMergedPRs, p.Number)
		}
	}
	if pr.Number != 0 {
		f.PR = &PRFact{
			Number:     pr.Number,
			Base:       pr.BaseRef,
			BaseOID:    pr.BaseOID,
			Head:       pr.HeadOID,
			AuthorID:   pr.Author.ID,
			Merged:     pr.Merged || pr.State == "MERGED",
			Closed:     pr.State == "CLOSED",
			MergedAt:   pr.MergedAt,
			UserFacing: cfg.Labels.Read(pr.Labels, "").UserFacing,
		}
		if merge.PR == pr.Number {
			f.Queued = row.Phase == MergeQueued
			f.PR.Merged = f.PR.Merged || row.Phase == MergeMerged
			if f.PR.MergedAt.IsZero() && row.Phase == MergeMerged && merge.Head == pr.HeadOID {
				f.PR.MergedAt = merge.Merged
			}
		}
		// Deliberate duplication: the closed shortcut and full issue observation
		// also check label lists. Share if the common predicate needs more context.
		if i := slices.IndexFunc(prs, func(pr github.PR) bool {
			return isOpenPullRequest(pr) && slices.ContainsFunc(pr.Labels, isActionNeeded)
		}); i >= 0 {
			observed.labelledPR = prs[i].Number
		}
		f.Hold = f.Hold || merge.Hold != "" || observed.labelledPR != 0
		f.Removal.Unsettled = merge.HasUnsettledRemoval(pr.Number, pr.HeadOID)
		f.Removal.Real = latestRealRemoval(merge, pr.Number, pr.HeadOID) != nil
		f.Removal.Judged = f.Removal.Real
		f.Removal.Handover = latestRebaseHandover(merge, pr.Number, pr.HeadOID) != nil
		f.JourneyFix = item.journeyToFix(f.PR) != nil
	}

	// A cached OPEN from before our close would look like a reopen once
	// the checkpoint exists. Read now both to distinguish those cases
	// and before writing the close.
	refresh := liveIssue || f.PR != nil && f.PR.Merged
	read := r.issues.Issue
	if refresh || f.pendingTriage() != nil {
		read = r.issues.RefreshIssue
	}
	snapshot, err := read(ctx, item.Issue)
	if refresh {
		f.confirmedIssue = &snapshot
	}
	if errors.Is(err, github.ErrNotFound) {
		f.IssueClosed = true
		observed.holdUnknown = true
		f.issue = issueFacts{closed: true}
		f.PR = nil
		if f.pendingTriage() != nil {
			err = r.readSteering(ctx, item.Issue, f)
			return observed, err
		}
		return observed, r.readHolds(ctx, item.Issue, f)
	}
	if err != nil {
		return itemObservation{}, fmt.Errorf("read WorkItem issue %s: %w", key.ID, err)
	}
	if !liveIssue && f.PR != nil && !f.PR.Merged && isOpenPullRequest(pr) {
		f.priorityLabels = r.priorityLabels(item, pr, cfg.Priority, snapshot.FieldValues[cfg.Priority.Field])
	}
	f.issue = projectIssue(snapshot, cfg)
	f.IssueClosed = f.issue.closed
	if f.PR != nil && f.PR.Merged && !f.IssueClosed {
		f.ReopenedAfterMerge, err = r.store.StepRecorded(ctx, key, closeStep(f.PR.Number))
		if err != nil {
			return itemObservation{}, err
		}
	}
	f.otherHold = f.Hold
	observed.issueLabelled = f.issue.actionNeeded
	f.Hold = f.Hold || f.issue.actionNeeded
	f.IssueUserFacing = f.issue.userFacing
	f.Spike = f.issue.kind == "spike"
	f.designReport = f.issue.kind == "design"
	f.NoPlan = f.issue.noPlan
	if f.pendingTriage() != nil {
		err = r.readSteering(ctx, item.Issue, f)
		return observed, err
	}
	if item.FilingOrigin == nil && (!f.IssueClosed || item.mergedJourneyMayNeedOrigin(*f)) {
		if _, ok := issues.MarkerKey(snapshot.Body, issues.ToolPrefix, filing.OriginKind); ok {
			app, err := r.repo.AppAccountID(ctx)
			if err != nil {
				return itemObservation{}, err
			}
			f.filingOrigin, _ = filing.ReadLoopOrigin(snapshot, app)
		}
	}
	if f.IssueClosed {
		// Display writes respect recorded holds after closure, and
		// journey dispatch waits for unanswered Decisions and Approvals.
		err = r.readSteering(ctx, item.Issue, f)
		return observed, err
	}
	f.headRisk, err = r.observeHeadRisk(ctx, item.HeadRisk, f.PR, cfg.Risk.Paths)
	if err != nil {
		return itemObservation{}, err
	}
	f.risk = riskMarks{
		Paths: f.PR != nil && f.headRisk != nil && f.headRisk.Head == f.PR.Head && f.headRisk.Paths,
		Label: f.issue.risk || hasPRRiskLabel(pr.Labels, cfg.Risk.Label),
	}
	open := r.issues.OpenIssues()
	if !slices.ContainsFunc(open, func(issue github.Issue) bool { return issue.Number == item.Issue }) {
		open = append(open, snapshot)
	}
	order := controlplane.OrderInput{
		Open:        make([]controlplane.OrderIssue, 0, len(open)),
		BlockedBy:   make(map[int][]int),
		TopPriority: cfg.Priority.TopRank(),
	}
	repository := r.store.Identity().Repository
	for _, issue := range open {
		entry, blockers, _ := selection.OrderEntry(cfg, repository, issue)
		order.Open = append(order.Open, entry)
		if len(blockers) != 0 {
			order.BlockedBy[issue.Number] = blockers
		}
	}
	f.P0 = controlplane.EffectiveTop(order, item.Issue)
	if err := r.readSteering(ctx, item.Issue, f); err != nil {
		return itemObservation{}, err
	}
	if !f.Hold && (!f.DependencyWaiting || f.dependencyPendingOnly) {
		f.prerequisiteWaiting, err = r.refusedPrerequisiteWaiting(ctx, item.Issue, item.Prerequisites)
		if err != nil {
			return itemObservation{}, err
		}
		f.dependencyPendingOnly = f.dependencyPendingOnly && !f.prerequisiteWaiting
	}
	if f.Spike && f.PR != nil && f.PR.Merged && !f.ReopenedAfterMerge {
		f.investigation, err = r.mergedInvestigation(ctx, *f)
		if err != nil {
			return itemObservation{}, err
		}
		f.StaleReport = f.StaleReport || f.supersededReport()
	}
	reviews, err := itemReviews(ctx, r.store, key)
	f.setReviews(reviews)
	return observed, err
}

type priorityLabelChanges struct {
	add    string
	remove []string
}

func (r reconciler) priorityLabels(item itemRecord, pr github.PR, priority issues.Priority, option string) priorityLabelChanges {
	if len(priority.PullRequestLabels) == 0 {
		return priorityLabelChanges{}
	}
	if _, err := priority.CheckFields(r.issues.IssueFields()); err != nil {
		return priorityLabelChanges{}
	}
	// A create can be visible before its gate labels are settled, even
	// before its number is checkpointed. Publication owns the first writes.
	marker, _ := issues.MarkerKey(pr.Body, issues.ToolPrefix, pullRequestKind)
	for attempt, open := range item.Opens {
		if !item.OpenLabelled[attempt] &&
			(open.ObjectID == int64(pr.Number) || open.ObjectID == 0 && marker == attemptKey(item.Issue, attempt)) {
			return priorityLabelChanges{}
		}
	}
	add, remove := priority.PullRequestLabelChanges(option, pr.Labels)
	return priorityLabelChanges{add: add, remove: remove}
}

func (r reconciler) writePriorityLabels(ctx context.Context, facts Facts) error {
	// The next branch lookup reads membership again, including writes whose
	// response was lost. Only the observed difference is sent to GitHub.
	if label := facts.priorityLabels.add; label != "" {
		if err := r.repo.AddLabel(ctx, facts.PR.Number, label); err != nil {
			return fmt.Errorf("add priority label %q to pull request #%d: %w", label, facts.PR.Number, err)
		}
	}
	for _, label := range facts.priorityLabels.remove {
		if err := r.repo.RemoveLabel(ctx, facts.PR.Number, label); err != nil {
			return fmt.Errorf("remove priority label %q from pull request #%d: %w", label, facts.PR.Number, err)
		}
	}
	return nil
}

// observeLateJourneyMark lets the closed-item shortcut remain cheap while
// a PR label can still establish a journey requirement after merge.
func (r reconciler) observeLateJourneyMark(ctx context.Context, item itemRecord, labels issues.Labels) (bool, error) {
	if item.JourneyRequired || len(labels.UserFacing) == 0 {
		return false, nil
	}
	if item.ClosedMergedPR == nil {
		// Existing closed records need one live observation to learn which
		// merged PR, if any, can acquire a mark.
		return true, nil
	}
	if *item.ClosedMergedPR == 0 {
		return false, nil
	}
	pr, err := r.issues.PR(ctx, *item.ClosedMergedPR)
	if errors.Is(err, github.ErrNotFound) {
		return false, nil
	}
	return err == nil && labels.Read(pr.Labels, "").UserFacing, err
}

func (r reconciler) reconcileJourneyMark(ctx context.Context, key controlplane.Key, row *controlplane.Resource, item *itemRecord, f Facts, labels issues.Labels) error {
	if !item.JourneyRequired && (f.IssueUserFacing || f.PR != nil && f.PR.UserFacing) {
		item.JourneyRequired = true
		if err := r.saveItemProgress(ctx, key, row, *item); err != nil {
			return err
		}
	}
	if !copyJourneyMarkDue(*item, f, labels) {
		return nil
	}
	// BranchPullRequests refreshes membership on each pass, including aliases;
	// EnsureLabel also detects a repeated write from its own live label read.
	if err := r.repo.EnsureLabel(ctx, f.PR.Number, labels.UserFacing[0]); err != nil {
		return fmt.Errorf("copy user-facing label to pull request #%d: %w", f.PR.Number, err)
	}
	return nil
}

func copyJourneyMarkDue(item itemRecord, f Facts, labels issues.Labels) bool {
	if !item.JourneyRequired && !f.IssueUserFacing || len(labels.UserFacing) == 0 ||
		f.PR == nil || f.PR.UserFacing || f.Hold || f.PR.Closed || f.IssueClosed && !f.PR.Merged {
		return false
	}
	// Finish delivery (including its initial CI labels) before copying the
	// mark, even if a previous create or gate-label response was lost.
	return !slices.ContainsFunc(f.Attempts, func(a controlplane.AttemptRecord) bool {
		return a.State == measures.StateEnded && (a.Role == implementer || a.Role == debugger || a.Role == investigator)
	})
}

func isActionNeeded(label string) bool {
	return issues.SameLabel(label, issues.ActionNeededLabel)
}

func (r reconciler) stepManualHold(ctx context.Context, key controlplane.Key, issue int, observed itemObservation) (time.Duration, error) {
	if r.decisions == nil {
		return 0, nil
	}
	if observed.manualHold != "" {
		state, next, err := r.decisions.PollHold(ctx, issue, decisions.HoldManual, observed.manualHold)
		r.stopHoldOutcome(key, issue, state, err)
		return next, err
	}
	if !observed.activeHold && (observed.issueLabelled || observed.labelledPR != 0) {
		err := r.decisions.RecordManualHold(ctx, issue, observed.labelledPR, observed.manualRelease)
		return interval, err
	}
	return 0, nil
}

func (r reconciler) readHolds(ctx context.Context, issue int, f *Facts) error {
	holds, err := decisions.ListHolds(ctx, r.store)
	if err != nil {
		return err
	}
	// Deliberate duplication: displayPublicationClear also matches active holds
	// by issue. Share the filter when another caller needs only active matches.
	for _, hold := range holds {
		if hold.Number != issue {
			continue
		}
		f.Hold = f.Hold || hold.Active()
		ownFiling := f.Spike && hold.Category == decisions.HoldFiling && strings.HasPrefix(hold.Cause, fmt.Sprintf("%d-", issue))
		ownGroom := f.Spike && f.PR != nil && hold.Category == decisions.HoldGrooming && hold.Cause == groomCause(f.PR)
		if hold.Active() {
			f.activeHold = true
			if hold.Category == decisions.HoldFiling && hold.PR == 0 {
				if suffix, ok := strings.CutPrefix(hold.Cause, strconv.Itoa(issue)+"-"); ok {
					seq, err := strconv.Atoi(suffix)
					f.sourceFilingHold = f.sourceFilingHold || err == nil && seq > 0 && strconv.Itoa(seq) == suffix
				}
			}
			if ownFiling || ownGroom {
				f.groomHolds = append(f.groomHolds, hold)
			}
			f.otherHold = f.otherHold || (!ownFiling && !ownGroom)
		}
		if ownGroom && hold.Phase == string(decisions.Released) {
			f.StaleReport = true
		}
		if !ownFiling && hold.Phase == string(decisions.Released) && hold.Released.After(f.lastRelease) {
			f.lastRelease = hold.Released
		}
		if hold.Category == decisions.HoldManual {
			if hold.Active() {
				f.manualHold = hold.Cause
			} else if hold.Phase == string(decisions.Released) && hold.Released.After(f.manualRelease) {
				f.manualRelease = hold.Released
			}
		}
		if hold.Category == decisions.HoldStop {
			if hold.Raised() {
				f.raisedStopHolds = append(f.raisedStopHolds, hold.Cause)
			}
			if hold.Phase == string(decisions.Released) {
				f.releasedStops = append(f.releasedStops, hold.Cause)
			} else if hold.Active() {
				f.activeStopHolds = append(f.activeStopHolds, hold.Cause)
			}
		}
	}
	return nil
}

func (r reconciler) readSteering(ctx context.Context, issue int, f *Facts) error {
	if err := r.readHolds(ctx, issue, f); err != nil {
		return err
	}
	asks, err := decisions.ListDecisions(ctx, r.store)
	if err != nil {
		return err
	}
	pending := f.pendingTriage()
	targetsItem := func(number int) bool {
		return number == issue || f.PR != nil && number == f.PR.Number ||
			pending != nil && pending.PR != 0 && number == pending.PR
	}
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

// advance settles attempts, dispatches work and maintains stopped-attempt holds.
func (r reconciler) advance(ctx context.Context, key controlplane.Key, row controlplane.Resource, item itemRecord, f Facts, cfg target.Config, configCommit string, checks *checkObservation) (after time.Duration, err error) {
	// A pass that a fresh issue read rules out (see confirmIssue) writes nothing
	// from its stale facts, so the stop holds wait for the next pass.
	var oversized, stale bool
	defer func() {
		if err == nil && !stale {
			after, err = r.stepStopHolds(ctx, key, item.Issue, f, oversized, after)
		}
	}()
	if d := f.pendingTriage(); d != nil {
		generation := d.Generation
		r.leases.WithdrawReview(key.ID)
		for _, attempt := range f.Attempts {
			if attempt.State == measures.StateEnded && !isReviewRole(attempt.Role) {
				r.leases.Withdraw(key.ID)
				return r.settleAttempt(ctx, key, item.Issue, f, attempt)
			}
		}
		phase, _ := Compute(f)
		if row.Phase != string(phase) || item.NextRole != "" {
			item.NextRole = ""
			if err := r.writeItem(ctx, key, row, item, string(phase), "recorded triage decision"); err != nil {
				return 0, err
			}
			row, err = r.store.Get(ctx, key)
			if err != nil {
				return 0, err
			}
			item = itemRecord{}
			if err := json.Unmarshal(row.Data, &item); err != nil {
				return 0, err
			}
		}
		if pending := pendingTriage(item.TriageDecisions, f.IssueClosed); pending != nil && pending.Generation == generation {
			return r.stepTriage(ctx, &row, item, pending, f, cfg)
		}
		r.leases.Withdraw(key.ID)
		return 0, nil
	}
	if slices.ContainsFunc(item.JourneyRuns, func(run journeyRun) bool {
		return run.State == journeyPending || run.needsJudge() && run.JudgeGeneration != 0
	}) {
		if err := r.recordJourneyRuns(ctx, key, &row, &item, f.Attempts); err != nil {
			return 0, err
		}
		f.JourneyFix = item.journeyToFix(f.PR) != nil
	}
	phase, rule := Compute(f)
	role := ""
	attemptBusy := slices.ContainsFunc(f.Attempts, busy)
	judgeDue := !attemptBusy && item.journeyToJudge(f, phase) != nil
	if !attemptBusy && !judgeDue {
		role = nextRole(phase, f)
	}
	requestJourney := !attemptBusy && phase != ToTriage && phase != ApplyReplan && phase != WaitBlockers &&
		item.needsJourneySpec(f.PR) && (!f.IssueClosed || f.PR.Merged)
	journeyPlannerDue := role == "" && requestJourney && !judgeDue && !f.Hold && !f.Unanswered
	if receivesWorkflow(role) || role == investigator || journeyPlannerDue {
		confirmed, err := r.confirmIssue(ctx, key, item.Issue, cfg, &f)
		if err != nil || !confirmed {
			stale = true
			return 0, err
		}
	}
	if phase == WaitBlockers && f.dependencyPendingOnly && !f.SplitBlocked {
		r.leases.PauseDemand(key.ID)
	} else if role == "" || item.NextRole != "" && item.NextRole != role {
		// A runner can sync before dispatch replaces the demand. Withdraw a job
		// for another role before recording the phase that rules it out. Demand
		// paused with no next role keeps its session deadline.
		r.leases.Withdraw(key.ID)
	}
	if rule != fixRule || role == "" {
		delete(r.ciReports, key.ID)
	}
	merged := phase == Done && f.PR != nil && f.PR.Merged
	var checkpointed bool
	if merged && f.IssueClosed {
		// Keep the close checkpoint durable before marking observation
		// complete, so a restart can still distinguish a reopen.
		checkpointed, err = r.recordIssueClosed(ctx, key, f.PR.Number)
		if err != nil {
			return 0, err
		}
	}
	// A still-open PR can merge while the issue is closed. Keep observing it
	// until the close checkpoint can record that merge.
	closedObserved := f.IssueClosed && (f.PR == nil || f.PR.Closed || f.PR.Merged)
	newlyClosed := closedObserved && !item.ClosedObserved
	if !closedObserved {
		item.ClosedMergedPR, item.ClosedMergedHead = nil, ""
	} else if newlyClosed || f.PR != nil || item.ClosedMergedPR == nil && (item.JourneyRequired || len(cfg.Labels.UserFacing) != 0) {
		number, head := 0, ""
		if f.PR != nil && f.PR.Merged {
			number, head = f.PR.Number, f.PR.Head
		}
		item.ClosedMergedPR, item.ClosedMergedHead = &number, head
	}
	item.NextRole = role
	item.ClosedObserved = closedObserved
	if newlyClosed || checkpointed {
		// Clear a cached OPEN on the pass that first observes or checkpoints
		// the close. ClosedObserved and the stored close step detect repeats.
		r.issues.InvalidateIssue(item.Issue)
	}
	err = r.writeItem(ctx, key, row, item, string(phase), fmt.Sprintf("rule %d: %s", rule, phase))
	if errors.Is(err, controlplane.ErrConflict) {
		r.leases.Withdraw(key.ID)
		r.store.Requeue(key)
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if phase == Done || f.PR == nil || f.PR.Closed || f.PR.Merged {
		if err := r.store.ClearHeadWait(ctx, key); err != nil {
			return 0, err
		}
	}
	// The attempt's state fences repeated settlement. The store's
	// notification schedules the next decision from the settled result.
	for _, attempt := range f.Attempts {
		if attempt.State == measures.StateEnded && !isReviewRole(attempt.Role) {
			return r.settleAttempt(ctx, key, item.Issue, f, attempt)
		}
	}
	stop := f.currentStop()
	linking := phase == ToTriage && len(stop.linkPrerequisites) != 0
	if linking || phase == Grooming || phase == WaitMaintainer && f.Spike && f.PR != nil && f.PR.Merged &&
		!f.otherHold && len(f.groomHolds) != 0 {
		// Phase publication can advance the revision. Effects checkpoint from
		// the current row rather than the snapshot used to compute the phase.
		row, err := r.store.Get(ctx, key)
		if err != nil {
			return 0, err
		}
		item = itemRecord{}
		if err := json.Unmarshal(row.Data, &item); err != nil {
			return 0, err
		}
		if linking {
			return r.stepPrerequisites(ctx, key, &row, item, f.lastRelease, stop)
		}
		return r.groom(ctx, key, row, item, f, cfg)
	}
	if merged && !f.IssueClosed && !f.Spike {
		return 0, r.closeAfterMerge(ctx, key, item.Issue, f.PR.Number)
	}
	if phase == SettleRemoval {
		return 0, r.decideRemoval(ctx, key, item.Issue, f, judgeDue)
	}
	if judgeDue {
		return 0, r.dispatchJourneyJudge(ctx, key, f, phase)
	}
	checkPhase := rule == fixRule+1 || rule == fixRule+2
	runGates := !attemptBusy && checkPhase && checks != nil && len(checks.runnerGates) != 0
	runJourney := !attemptBusy && role == "" &&
		(phase == Queued || checkPhase && f.verdict() == review.Approve || merged && f.IssueClosed && !f.Hold && !f.Unanswered)
	if (role != "" || runGates || requestJourney) && f.PR != nil && !f.PR.Closed && !f.PR.Merged {
		owned, err := r.openedByApp(ctx, f.PR)
		if err != nil || !owned {
			r.leases.Withdraw(key.ID)
			return 0, err
		}
	}
	if role != "" {
		var runs []github.MergeCheckRun
		if checks != nil {
			runs = checks.runs
		}
		oversized, err = r.dispatch(ctx, key, item, f, rule, role, nextGeneration(f.Attempts), cfg.Work.ReadyLabel, runs, nil)
		return 0, err
	}
	if runGates {
		wait, done, err := r.runnerGates(ctx, key, item.Issue, *f.PR, f.Attempts, cfg.Gates, configCommit, checks)
		if err != nil || !done {
			return wait, err
		}
		// The gates have evidence already. The missing spec can now use
		// the agent slot, even while the PR is waiting to merge.
		if requestJourney {
			specWait, err := r.requestJourneySpec(ctx, key, item, f, cfg.Work.ReadyLabel)
			if specWait > 0 {
				wait = min(wait, specWait)
			}
			return wait, err
		}
		if runJourney {
			return wait, r.stepJourney(ctx, key, item, f, cfg.Journeys)
		}
		return wait, nil
	}
	if requestJourney {
		return r.requestJourneySpec(ctx, key, item, f, cfg.Work.ReadyLabel)
	}
	if runJourney {
		return 0, r.stepJourney(ctx, key, item, f, cfg.Journeys)
	}
	return 0, nil
}

func (r reconciler) openedByApp(ctx context.Context, pr *PRFact) (bool, error) {
	app, err := r.repo.AppAccountID(ctx)
	return err == nil && app > 0 && pr.AuthorID == app, err
}

func (r reconciler) writeItem(ctx context.Context, key controlplane.Key, row controlplane.Resource, item itemRecord, phase, cause string) error {
	data, err := json.Marshal(item)
	if err != nil {
		return err
	}
	_, err = r.store.Write(ctx, key, controlplane.Change{
		ExpectedRevision: row.Revision,
		Phase:            phase,
		Data:             data,
		Cause:            cause,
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

type settleKind func(reconciler, context.Context, controlplane.Key, int, Facts, controlplane.AttemptRecord) (time.Duration, error)

var settleKinds map[controlplane.LeaseKind]settleKind

func init() {
	settleKinds = map[controlplane.LeaseKind]settleKind{
		controlplane.KindRole: reconciler.settleRoleAttempt,
		controlplane.KindGate: reconciler.settleGateAttempt,
		controlplane.KindRebase: func(r reconciler, ctx context.Context, key controlplane.Key, _ int, _ Facts, attempt controlplane.AttemptRecord) (time.Duration, error) {
			return 0, r.settleRebaseAttempt(ctx, key, attempt)
		},
	}
}

func (r reconciler) settleAttempt(ctx context.Context, key controlplane.Key, issue int, f Facts, attempt controlplane.AttemptRecord) (time.Duration, error) {
	return settleKinds[attempt.Kind()](r, ctx, key, issue, f, attempt)
}

func (r reconciler) settleGateAttempt(ctx context.Context, key controlplane.Key, _ int, f Facts, attempt controlplane.AttemptRecord) (time.Duration, error) {
	var after time.Duration
	if attempt.GateResult != nil {
		progress, err := r.keepFinishedGate(ctx, key, f.PR, attempt)
		if err != nil || !progress.Done {
			return progress.After, err
		}
		after = progress.After
	}
	_, err := r.store.SettleApplied(ctx, attempt.ID)
	return after, err
}

func (r reconciler) settleRoleAttempt(ctx context.Context, key controlplane.Key, issue int, f Facts, attempt controlplane.AttemptRecord) (time.Duration, error) {
	if attempt.Role == journeyRunner {
		return 0, r.settleJourneyRun(ctx, key, attempt)
	}
	if judgesJourney(attempt) {
		// advance records the verdict before acknowledging the attempt.
		_, err := r.store.SettleApplied(ctx, attempt.ID)
		return 0, err
	}
	if attempt.Role == logread.Role || attempt.Role == journeyjudge.Role {
		return 0, r.settleRemovalAttempt(ctx, key, issue, f.PR, attempt)
	}
	var after time.Duration
	var err error
	ready := true
	switch {
	case authorStop(attempt):
		if attempt.JourneyRequestGeneration != 0 {
			err = r.checkJourneyRequest(ctx, key, f.PR, attempt)
		}
		if err == nil {
			_, err = validateStop(attempt)
		}
	case attempt.EnvironmentError == "" && attempt.Outcome == measures.OutcomeDone:
		switch attempt.Role {
		case planner:
			if attempt.JourneyRequestGeneration != 0 {
				err = r.settleJourneySpec(ctx, key, f.PR, attempt)
			} else {
				err = recordPlan(ctx, r.store, issue, attempt.Generation, func(item *itemRecord) (Plan, error) {
					plan, err := r.readPlan(ctx, attempt)
					if err != nil {
						return Plan{}, err
					}
					return plan, r.checkWorkflowAnswer(ctx, item, f, attempt)
				})
			}
		case implementer, debugger:
			if workflowDiscovery(attempt) {
				err = r.recordWorkflowAnswer(ctx, issue, f, attempt)
			} else {
				ready, after, err = r.publishDelivery(ctx, key, issue, attempt)
			}
		case investigator:
			// Grooming reads the kept result, so validate it under the
			// grant's snapshot even when no push published a report.
			// Stored results may omit inactive or optional properties
			// added since they were written.
			var template *roles.Template
			template, err = roles.Load(investigator)
			if err == nil {
				cfg, _, _ := r.store.Target()
				err = template.ValidateStoredUnder(attempt.Result, resultContext(attempt.Grant, cfg.Intake.RequiredSection))
			}
			if err == nil {
				ready, after, err = r.publishDelivery(ctx, key, issue, attempt)
			}
		case triager:
			if recorded, readErr := r.store.StepRecorded(ctx, key, triageStep(attempt.Generation)); readErr != nil || recorded {
				err = readErr
				break
			}
			if attempt.JourneyRequestGeneration != 0 {
				err = r.checkJourneyRequest(ctx, key, f.PR, attempt)
				if err != nil {
					break
				}
			}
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
		_, err := r.settleInvalidResult(ctx, attempt, invalid)
		return 0, err
	case errors.Is(err, controlplane.ErrConflict):
		r.store.Requeue(key)
		return 0, nil
	case err != nil:
		return 0, err
	}
	if !ready {
		// The publish step has recorded its wait; the attempt settles once the delivery is ready.
		return after, nil
	}
	_, err = r.store.SettleApplied(ctx, attempt.ID)
	return after, err
}

func (r reconciler) settleInvalidResult(ctx context.Context, attempt controlplane.AttemptRecord, invalid *roles.Invalid) (bool, error) {
	for _, problem := range invalid.Problems {
		slog.Warn("rejected attempt result", "role", attempt.Role, "attempt", attempt.ID, "path", problem.LogPath())
	}
	return r.store.SettleFailed(ctx, attempt.ID)
}

func (r reconciler) readTriageDecision(ctx context.Context, attempt controlplane.AttemptRecord, f Facts) (triageDecision, error) {
	files, err := r.readResultFiles(ctx, attempt)
	if err != nil {
		return triageDecision{}, err
	}
	var result triageResult
	if err := json.Unmarshal(attempt.Result, &result); err != nil {
		return triageDecision{}, err
	}
	// Record unoffered final choices so stepTriage can report the refusal.
	// Role and file validation above still applies to every result.
	checkAction := attempt.Triage == nil || attempt.Triage.Mode != controlplane.TriageFinal ||
		(triageDecision{Input: attempt.Triage}).checkTriageChoice(result.Action) == nil
	if checkAction && result.Action == "change" {
		plan := latestPlan(f.Plans)
		if attempt.Triage != nil {
			plan = Plan{}
			for _, candidate := range f.Plans {
				if candidate.Generation == attempt.Triage.Plan {
					plan = candidate
					break
				}
			}
		}
		if !canChangePlan(plan) {
			return triageDecision{}, invalidStop("action", "change requires a readable plan")
		}
	}
	switch result.Action {
	case "change", "redo", "split":
		if checkAction && (attempt.BriefPR != 0) != (result.PRDisposition != "") {
			return triageDecision{}, &roles.Invalid{Problems: []roles.Problem{{Path: "pr_disposition", Message: "required exactly when the brief shows an open pull request"}}}
		}
	}
	cfg, _, _ := r.store.Target()
	name := cfg.Intake.RequiredSection
	if replacement, ok := files["replacement.md"]; ok && name != "" && !issues.HasSection(string(replacement), name) {
		return triageDecision{}, &roles.Invalid{Problems: []roles.Problem{{Path: "replacement.md", Message: fmt.Sprintf("replacement needs a nonempty %q section", name)}}}
	}
	decision := triageDecision{
		Generation:               attempt.Generation,
		Result:                   attempt.Result,
		Replacement:              string(files["replacement.md"]),
		Input:                    attempt.Triage,
		PR:                       attempt.BriefPR,
		Head:                     attempt.BriefPRHead,
		JourneyRequestGeneration: attempt.JourneyRequestGeneration,
	}
	for _, part := range result.Parts {
		decision.SplitParts = append(decision.SplitParts, part.checkedPart())
	}
	return decision, nil
}

func (r reconciler) readPlan(ctx context.Context, attempt controlplane.AttemptRecord) (Plan, error) {
	files, err := r.readResultFiles(ctx, attempt)
	if err != nil {
		return Plan{}, err
	}
	var result struct {
		Status   string                  `json:"status"`
		Risk     []PlanRisk              `json:"risk"`
		Workflow *roles.OperatorWorkflow `json:"workflow"`
		roles.JourneyResult
	}
	if err := json.Unmarshal(attempt.Result, &result); err != nil {
		return Plan{}, err
	}
	if result.Status != "plan" {
		return Plan{}, &roles.Invalid{Problems: []roles.Problem{{Path: "status", Message: "expected plan"}}}
	}
	// The planner runs before a pull request exists. Head names the PR head
	// a plan covers, so the default branch checkout does not belong here.
	return Plan{
		Generation:   attempt.Generation,
		Attempt:      attempt.ID,
		Text:         string(files["plan.md"]),
		Risk:         result.Risk,
		Journey:      result.Journey,
		Workflow:     result.Workflow,
		WorkflowBase: attempt.StartHead,
	}, nil
}

func validateStoredResult(attempt controlplane.AttemptRecord) (*roles.Template, error) {
	return validateStoredResultUnder(attempt, roles.Context{})
}

func validateStoredResultUnder(attempt controlplane.AttemptRecord, c roles.Context) (*roles.Template, error) {
	template, err := roles.Load(attempt.Role)
	if err != nil {
		return nil, err
	}
	if err := template.ValidateStoredUnder(attempt.Result, c); err != nil {
		return nil, err
	}
	return template, nil
}

func (r reconciler) readResultFiles(ctx context.Context, attempt controlplane.AttemptRecord) (map[string][]byte, error) {
	var c roles.Context
	if attempt.Role == triager {
		cfg, _, _ := r.store.Target()
		c.RequiredSection = cfg.Intake.RequiredSection
	}
	template, err := validateStoredResultUnder(attempt, c)
	if err != nil {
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
		if f.activeStop().phase == ToPlan && !f.Spike {
			return planner
		}
		role = planner
	case Ready, ToImplement, ToFix:
		role = implementer
	case ToTriage:
		if f.activeStop().grantTriager {
			return triager
		}
		return ""
	default:
		return ""
	}
	if f.Spike {
		// A spike skips the debugger fallback. Grooming reads the
		// Investigator result of the attempt that wrote the merged head, and a
		// debugger's result has no follow-ups and its paths are not limited to
		// documentation. The issue's attempt allowance bounds repeated failures.
		return investigator
	}
	if phase == ToFix && f.GateErrorRepeated {
		return debugger
	}
	// The store orders attempts by generation. The state of a single record
	// can change from expired to fenced without becoming a second failure.
	failures := 0
	reset := f.resetThrough(math.MaxInt64)
	for i := len(f.Attempts) - 1; i >= 0; i-- {
		a := f.Attempts[i]
		if reset != 0 && a.Generation <= reset {
			break
		}
		if a.Kind() != controlplane.KindRole || a.JourneyRequestGeneration != 0 || a.Role == triager || a.EnvironmentError != "" || a.Role == logread.Role || a.Role == journeyjudge.Role || a.Role == journeyRunner || isReviewRole(a.Role) {
			continue
		}
		if !failed(a) {
			break
		}
		// A change between planning and delivery starts a new run of
		// failures. A debugger between Planner attempts is transparent.
		if phase == ToPlan && a.Role == implementer || phase != ToPlan && a.Role == planner {
			break
		}
		if phase == ToPlan && a.Role == debugger {
			continue
		}
		failures++
		if failures == failuresBeforeDebugger {
			return debugger
		}
		if a.Role == debugger {
			role = debugger
		}
	}
	return role
}

func receivesWorkflow(role string) bool {
	return role == planner || role == implementer || role == debugger
}

func (r reconciler) dispatch(ctx context.Context, key controlplane.Key, item itemRecord, f Facts, rule int, role string, generation int64, readyLabel string, runs []github.MergeCheckRun, request *journeyRequest) (bool, error) {
	author := role == implementer || role == debugger || role == investigator
	profile, ok := r.budget.Choose(role, 0, nil, "")
	if !ok {
		r.leases.Withdraw(key.ID)
		return false, nil
	}
	cfg, defaultHead, _ := r.store.Target()
	grant := controlplane.Grant{
		WorkItem:  key.ID,
		Role:      role,
		Charged:   []int{item.Issue},
		StartHead: defaultHead,
		Profile:   profile.String(),
		Rates:     r.budget.Rates(profile),
	}
	if role == triager && f.PR != nil && !f.PR.Closed && !f.PR.Merged {
		grant.BriefPR, grant.BriefPRHead = f.PR.Number, f.PR.Head
	}
	if request != nil {
		grant.JourneyRequestGeneration = request.Generation
		if role == planner {
			admitted, err := r.material.HeadAdmitted(ctx, key, Branch(item.Issue), request.Head)
			if err != nil || !admitted {
				r.leases.Withdraw(key.ID)
				return false, err
			}
			grant.BriefPR, grant.BriefPRHead, grant.StartHead = request.PR, request.Head, request.Head
		}
	}
	if author {
		grant.WritesBranch, grant.Branch = true, Branch(item.Issue)
		if f.PR != nil && !f.PR.Closed && !f.PR.Merged {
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
	if role == investigator {
		if err := r.spikeSnapshot(ctx, *f.confirmedIssue, readyLabel, &grant); err != nil {
			return false, err
		}
	}
	var resultFacts *controlplane.ResultContext
	if receivesWorkflow(role) {
		resultFacts = &controlplane.ResultContext{
			MarkConfigured: len(cfg.Labels.UserFacing) != 0,
			Marked:         item.JourneyRequired,
			HasWorkflow:    item.currentWorkflow() != nil,
		}
		if role == planner {
			resultFacts.RequestKind = "plan"
			if grant.JourneyRequestGeneration != 0 {
				resultFacts.RequestKind = "journey"
			}
		}
	}
	brief, admitted, err := r.brief(ctx, item, f, &grant, resultFacts, generation, readyLabel, cfg.Intake.RequiredSection)
	if err != nil || !admitted {
		r.leases.Withdraw(key.ID)
		return false, err
	}
	job := controlplane.Job{
		Grant:         grant,
		Slots:         map[string]int{"agent": 1},
		Brief:         brief,
		Generation:    generation,
		P0:            f.P0,
		ResultContext: resultFacts,
	}
	var journeyBrief string
	if author && f.JourneyFix {
		run := item.journeyToFix(f.PR)
		text, record, err := r.journeyFixEvidence(ctx, *run, f.Attempts)
		if err != nil {
			return false, err
		}
		journeyBrief = text
		job.Files = map[string][]byte{journeyRecordFile: record}
		job.WholeFiles = []string{journeyRecordFile}
		if rule != fixRule {
			job.Brief += journeyBrief
		}
	}
	switch role {
	case investigator:
		c := resultContext(grant, cfg.Intake.RequiredSection)
		job.ResultContext = &controlplane.ResultContext{
			SpikeDependants:  c.SpikeDependants,
			SpikeFiledByLoop: c.SpikeFiledByLoop,
			RequiredSection:  c.RequiredSection,
		}
	case triager:
		job.ResultContext = &controlplane.ResultContext{RequiredSection: cfg.Intake.RequiredSection}
	}
	if rule == removalFixRule {
		merge, _, err := LoadMerge(ctx, r.store, key)
		if err != nil {
			return false, err
		}
		// Leave room in the sync reply for the lease's other fields.
		limit := min(removalEvidenceLimit, apitransport.MaxMessageSize*3/4-len(job.Brief)-apitransport.LeaseFilesSize(job.Files))
		if removal := latestRealRemoval(merge, f.PR.Number, f.PR.Head); removal != nil {
			if limit > 100 {
				reason := journeyjudge.EvidencePrefix(removal.VerdictReason, limit/4)
				job.Brief += "\n## Merge queue removal\n\n" + reason + "\n"
				job.Brief += removal.jobEvidence(nil, nil, limit-len(reason)-32)
			}
		} else if removal := latestRebaseHandover(merge, f.PR.Number, f.PR.Head); removal != nil {
			if limit > 0 {
				if attempt := findRemovalAttempt(f.Attempts, removal.RebaseGeneration, controlplane.KindRebase, "", removal.Head); attempt != nil {
					job.Brief += rebaseBrief(*attempt, limit)
				} else {
					job.Brief += journeyjudge.EvidencePrefix(rebaseInstruction(defaultHead)+"\nNo mechanical rebase ran because this head needs a journey fix.\n", limit)
				}
			}
		}
	}
	if role == triager && !apiserver.LeaseFits(r.leases.Assemble(job)) {
		r.leases.Withdraw(key.ID)
		return true, nil
	}
	if rule == fixRule && author {
		fixBrief, err := fixReviewBrief(f)
		if err != nil {
			return false, err
		}
		if f.ChecksFailed {
			report, err := r.failedChecks(ctx, key.ID, item.Checks, runs)
			if err != nil {
				return false, err
			}
			fixBrief += "\n## Failed checks\n\n"
			if f.GateErrorRepeated {
				fixBrief += "The same runner gate error remained after an earlier delivery.\n\n"
			}
			fixBrief += report.text
			if len(job.WholeFiles) == 0 {
				job.Files = report.files
			} else {
				files := maps.Clone(report.files)
				maps.Copy(files, job.Files)
				job.Files = files
			}
			job.TrimFileTails = true
		}
		fixBrief += journeyBrief
		job.Brief += fixBrief
		var guidance string
		if role == implementer && request == nil {
			guidance = f.triageGuidance()
		}
		if role == implementer && (fixBrief != "" || guidance != "") {
			for _, attempt := range slices.Backward(f.Attempts) {
				if attempt.Role != implementer {
					continue
				}
				if attempt.Session != "" && attempt.Profile == job.Profile {
					job.Resume, job.Holder = attempt.Session, attempt.Runner
					var resume strings.Builder
					appendWorkflowContext(&resume, item)
					if err := appendJourneyContext(&resume, item, resultFacts); err != nil {
						return false, err
					}
					resume.WriteString(guidance)
					resume.WriteString(fixBrief)
					job.ResumeBrief = resume.String()
				}
				break
			}
		}
	}
	if len(job.WholeFiles) != 0 && !apitransport.FitLeaseFiles(job.Files, nil, job.WholeFiles...) {
		return false, fmt.Errorf("journey record and logs cannot fit the %d byte lease files limit", apitransport.MaxLeaseFilesSize)
	}
	openPR := f.PR != nil && !f.PR.Closed && !f.PR.Merged
	if resultFacts != nil && (resultFacts.RequestKind == "plan" ||
		(role == implementer || role == debugger) && len(item.Plans) == 0 && !openPR) {
		if err := r.appendWorkflowProposals(ctx, &job, item); err != nil {
			return false, err
		}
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
	_, err := r.recordIssueClosed(ctx, key, pr)
	return err
}

func (r reconciler) recordIssueClosed(ctx context.Context, key controlplane.Key, pr int) (bool, error) {
	return r.store.RecordEventOnce(ctx, key, closeStep(pr), fmt.Sprintf("issue closed after merge of #%d", pr))
}

// spikeSnapshot fixes on the grant the spike's open dependants that its brief
// lists and whether the control loop filed the spike. The dependants come from
// the open issue cache, so a resync behind GitHub can omit a recent edge; the
// Investigator result is validated against what the brief showed.
func (r reconciler) spikeSnapshot(ctx context.Context, snapshot github.Issue, readyLabel string, grant *controlplane.Grant) error {
	dependants, err := r.spikeDependants(ctx, snapshot.Number, readyLabel)
	if err != nil {
		return err
	}
	grant.SpikeDependants = dependants
	app, err := r.repo.AppAccountID(ctx)
	if err != nil {
		return err
	}
	_, grant.SpikeFiledByLoop = filing.LoopOrigin(snapshot, app)
	return nil
}

func (r reconciler) spikeDependants(ctx context.Context, spike int, readyLabel string) ([]controlplane.SpikeDependant, error) {
	var numbers []int
	for _, issue := range r.issues.OpenIssues() {
		if issue.Number != spike && r.hasBlocker(issue, spike) {
			numbers = append(numbers, issue.Number)
		}
	}
	slices.Sort(numbers)
	var dependants []controlplane.SpikeDependant
	for _, n := range slices.Compact(numbers) {
		// The live read applies the admission rule: a withheld title
		// keeps its number but never reaches the brief.
		material, err := r.material.IssueMaterial(ctx, n, readyLabel)
		if err != nil {
			return nil, err
		}
		dependant := controlplane.SpikeDependant{Number: n}
		if material.Admitted {
			dependant.Title = material.Title.String()
		}
		dependants = append(dependants, dependant)
	}
	return dependants, nil
}
