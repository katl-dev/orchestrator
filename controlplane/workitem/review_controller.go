package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/sandboxlayout"
	"github.com/katl-dev/orchestrator/target"
)

const (
	reviewer      = "reviewer"
	riskyReviewer = "risky-change-reviewer"
	spikeReviewer = "spike-reviewer"
	checker       = "checker"
	rechecker     = "rechecker"
)

func isReviewerRole(role string) bool {
	return role == reviewer || role == riskyReviewer || role == spikeReviewer
}

func isReviewRole(role string) bool {
	return isReviewerRole(role) || role == checker || role == rechecker || role == roles.ArchitectureRole
}

func heldReviewResult(attempt controlplane.AttemptRecord) bool {
	return isReviewRole(attempt.Role) && attempt.State == measures.StateEnded &&
		attempt.Outcome == measures.OutcomeDone && attempt.EnvironmentError == ""
}

type reviewController struct {
	reconciler
}

// NewReviewController schedules and publishes reviews and files their follow-ups.
func NewReviewController(store *controlplane.Store, leases *controlplane.Leases, pacing *budget.Budget, repo repository, issues issueSource, material materialSource, filer *filing.Filer) (*controlplane.Controller, error) {
	r := reviewController{newReconciler(store, leases, pacing, repo, issues, material, nil)}
	if filer != nil {
		r.filer = filer
	}
	return controlplane.NewController(store, controlplane.WorkItem, interval, r.reconcile)
}

func (r reviewController) reconcile(ctx context.Context, key controlplane.Key) (time.Duration, error) {
	cfg, configCommit, configured := r.store.Target()
	if !configured {
		r.leases.WithdrawReview(key.ID)
		return interval, nil
	}
	row, err := r.store.Get(ctx, key)
	if err != nil || row.Revision == 0 {
		r.leases.WithdrawReview(key.ID)
		return interval, err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		r.leases.WithdrawReview(key.ID)
		return interval, fmt.Errorf("decode WorkItem %s: %w", key.ID, err)
	}
	f, err := r.observe(ctx, key, item, cfg, false)
	if err != nil {
		r.leases.WithdrawReview(key.ID)
		return interval, err
	}
	settled, stepErr := r.applyReviews(ctx, key, item, f)
	if snapshot, ok := r.reviewMatches[key.ID]; ok {
		finder, exists := reviewAttempt(f.Attempts, snapshot.finder)
		if settled || !exists || !heldReviewResult(finder) || !reviewStillCurrent(f, finder) {
			delete(r.reviewMatches, key.ID)
		}
	}
	var wanted bool
	if stepErr == nil && !settled {
		wanted, stepErr = r.stepReview(ctx, key, item, f, cfg, configCommit)
	}
	if !wanted || stepErr != nil {
		r.leases.WithdrawReview(key.ID)
	}
	after, postErr := r.publishReviews(ctx, key, f, cfg)
	filingAfter, filingErr := r.stepReviewFollowups(ctx, key, item, cfg, f)
	return controlplane.Sooner(controlplane.Sooner(interval, after), filingAfter), errors.Join(stepErr, postErr, filingErr)
}

func (r reviewController) stepReview(ctx context.Context, key controlplane.Key, item itemRecord, f Facts, cfg target.Config, configCommit string) (bool, error) {
	if f.IssueClosed || f.pendingTriage() != nil || f.PR == nil || f.PR.Closed || f.PR.Merged {
		return false, nil
	}
	owned, err := r.openedByApp(ctx, f.PR)
	if err != nil || !owned {
		return false, err
	}
	admitted, err := r.material.HeadAdmitted(ctx, key, Branch(item.Issue), f.PR.Head)
	if err != nil || !admitted {
		return false, err
	}
	role := f.reviewerRole()
	attempts := f.Attempts
	var held controlplane.AttemptRecord
	for i, a := range attempts {
		if !busy(a) {
			continue
		}
		if held.ID != "" || !heldReviewResult(a) || a.Role != role || !reviewStillCurrent(f, a) {
			return false, nil
		}
		held = a
		// Hide just the held review from phase computation. Its generation
		// still counts for the next grant, and it stays ended in the store.
		f.Attempts = slices.Delete(slices.Clone(attempts), i, i+1)
	}
	item.observeCheckHead(f.PR, r.now())
	if _, err := r.observeChecks(ctx, key, cfg, Branch(item.Issue), item.Checks, &f); err != nil {
		return false, err
	}
	phase, rule := Compute(f)
	if f.verdict() != "" {
		return false, nil
	}
	var current reviewerResult
	var recheck recheckInput
	if held.ID == "" {
		if phase != WaitChecks || slices.ContainsFunc(item.Checks.Gates, func(gate ciGateResult) bool {
			return len(cfg.Gates[gate.Gate].Command) != 0 && gate.Result != ciPass
		}) {
			return false, nil
		}
		ready, wanted, err := r.stepHeadArchitecture(ctx, key, item, f, cfg, configCommit)
		if err != nil || !ready {
			return wanted, err
		}
		recheck, err = r.recheckSource(ctx, key, item.Issue, f)
		if err != nil {
			return false, err
		}
		if recheck.source.Generation != 0 {
			role = rechecker
		}
	} else {
		if rule != fixRule && rule != fixRule+2 {
			return false, nil
		}
		current, err = readReviewer(held)
		if err != nil {
			return false, err
		}
		role = checker
	}
	f.Attempts = attempts
	return r.wantReview(ctx, key, item, f, cfg, role, held.ID, current, recheck)
}

type recheckInput struct {
	source Review
	author *string
}

func (r reviewController) recheckSource(ctx context.Context, key controlplane.Key, issue int, f Facts) (recheckInput, error) {
	pr := *f.PR
	if slices.ContainsFunc(f.Reviews, func(rv Review) bool {
		return (rv.PR == pr.Number || rv.PR == 0) && rv.Head == pr.Head
	}) || slices.ContainsFunc(f.Attempts, func(a controlplane.AttemptRecord) bool {
		return a.Role == rechecker && a.BriefPR == pr.Number && a.StartHead == pr.Head && a.EnvironmentError == ""
	}) {
		return recheckInput{}, nil
	}
	a, push, err := r.headPush(ctx, f.Attempts, pr.Head, false)
	if err != nil || a.Role != controlplane.RebaseRole {
		return recheckInput{}, err
	}
	pr.Head = push.Replaces
	previous := f
	previous.PR = &pr
	previous.setReviews(f.reviewRows)
	source := previous.verdictReview()
	if source.Verdict != review.Approve {
		return recheckInput{}, nil
	}
	source, ok := directReview(f.Reviews, source)
	if !ok || source.PR != pr.Number {
		return recheckInput{}, nil
	}
	admitted, err := r.material.HeadAdmitted(ctx, key, Branch(issue), source.Head)
	if err != nil || !admitted {
		return recheckInput{}, err
	}
	input := recheckInput{source: source}
	writer := resolver
	if a.RebaseResult != nil && a.RebaseResult.Commit == push.Commit && a.RebaseResult.FixerFolded {
		writer = fixer
	}
	for _, turn := range a.Turns {
		if turn.Role == writer {
			input.author = &turn.Profile
			break
		}
	}
	return input, nil
}

func (r reviewController) wantReview(ctx context.Context, key controlplane.Key, item itemRecord, f Facts, cfg target.Config, role, heldFinder string, current reviewerResult, recheck recheckInput) (bool, error) {
	var author *controlplane.AttemptRecord
	var authorProfile *string
	var err error
	if role == rechecker {
		authorProfile = recheck.author
	} else {
		author, err = r.reviewAuthor(ctx, f)
		if err != nil {
			return false, err
		}
		if author != nil && author.Profile != "" {
			authorProfile = &author.Profile
		}
	}
	var previous string
	for _, a := range slices.Backward(f.Attempts) {
		if a.Role == role && a.BriefPR == f.PR.Number && a.Outcome == measures.OutcomeDone && a.EnvironmentError == "" {
			previous = a.Profile
			break
		}
	}
	profile, ok := r.budget.Choose(role, 0, authorProfile, previous)
	if !ok {
		return false, nil
	}
	earlier := recheck.source
	var verified []findingResult
	if role == rechecker {
		verified, err = verifiedReviewFindings(earlier, f.Attempts)
	} else {
		earlier, verified, err = earlierReview(f, f.reviewerRole())
	}
	if err != nil {
		return false, err
	}
	generation := nextGeneration(f.Attempts)
	grant := controlplane.Grant{
		WorkItem:      key.ID,
		Role:          role,
		Profile:       profile.String(),
		Rates:         r.budget.Rates(profile),
		Charged:       []int{item.Issue},
		StartHead:     f.PR.Head,
		BriefPR:       f.PR.Number,
		BriefPRHead:   f.PR.Head,
		ReviewAttempt: heldFinder,
		ReviewedHead:  recheck.source.Head,
	}
	brief, admitted, err := r.brief(ctx, item, f, &grant, nil, generation, cfg.Work.ReadyLabel, cfg.Intake.RequiredSection)
	if err != nil || !admitted {
		return false, err
	}
	if isReviewerRole(role) || role == rechecker {
		architecture, err := r.architectureReviewBrief(ctx, key, *f.PR)
		if err != nil {
			return false, err
		}
		brief += architecture
	}
	var investigation *spikeInvestigation
	if role == spikeReviewer || role == checker && f.Spike {
		investigation, err = readSpikeInvestigation(author)
		if err != nil {
			return false, err
		}
		section, err := r.spikeReviewBrief(ctx, item.Issue, cfg.Work.ReadyLabel, author, investigation)
		if err != nil {
			return false, err
		}
		brief += section
	}
	brief += reviewFindingsBrief(earlier, verified, current)
	var followUpKeys []string
	var matches reviewMatchSnapshot
	if role == checker {
		finder, ok := reviewAttempt(f.Attempts, heldFinder)
		if !ok {
			return false, fmt.Errorf("missing held review attempt %q", heldFinder)
		}
		batch := filing.Batch{Source: f.PR.Number, Home: item.Issue}
		if !f.Spike {
			drafts, waiting, err := r.authorFollowUps(ctx, f.before(finder.Generation).Attempts, f.PR.Head)
			if err != nil || waiting {
				return false, err
			}
			brief += authorFollowUpBrief(drafts)
			followUpKeys = authorFollowUpKeys(drafts)
			batch.AuthorFollowUps = len(drafts) != 0
		}
		matches, err = r.checkerMatches(ctx, key, batch, cfg, finder, current)
		if err != nil {
			return false, err
		}
	}
	var files map[string][]byte
	var instructions string
	var resultContext *controlplane.ResultContext
	if role == rechecker {
		instructions = fmt.Sprintf("\nRe-check the approval of %s on current head %s.\n", grant.ReviewedHead, grant.StartHead)
	} else {
		files, instructions, err = r.reviewPatches(ctx, key, item.Issue, *f.PR, role, earlier)
		if err != nil {
			return false, err
		}
		resultContext = reviewResultContext(role, earlier, verified, current, investigation)
		if role == checker {
			if !f.Spike {
				resultContext.FollowUpKeys = followUpKeys
			}
		}
	}
	job := controlplane.Job{
		Grant:         grant,
		Owner:         controlplane.Review,
		P0:            f.P0,
		Generation:    generation,
		Brief:         brief + instructions,
		Slots:         map[string]int{"agent": 1},
		Files:         files,
		TrimFileTails: true,
		ResultContext: resultContext,
	}
	if matches.brief != "" {
		job.Brief = brief + matches.brief + instructions
		resultContext.OpenIssues = matches.numbers
		lease := r.leases.Assemble(job)
		// Require room for the patch entry. Sync can trim the patch itself.
		patch := files["review.patch"]
		lease.Files = map[string][]byte{"review.patch": patch[:min(1, len(patch))]}
		if !apiserver.LeaseFits(lease) {
			job.Brief = brief + instructions
			resultContext.OpenIssues = nil
		}
	}
	err = r.leases.Want(job)
	return err == nil, err
}

func (r reviewController) spikeReviewBrief(ctx context.Context, spike int, readyLabel string, author *controlplane.AttemptRecord, investigation *spikeInvestigation) (string, error) {
	dependants, err := r.spikeDependants(ctx, spike, readyLabel)
	if err != nil {
		return "", err
	}
	var brief strings.Builder
	brief.WriteString("\n## Investigation\n\n")
	if investigation != nil {
		encoded, err := json.MarshalIndent(investigation, "", "  ")
		if err != nil {
			return "", fmt.Errorf("encode investigation brief: %w", err)
		}
		fmt.Fprintln(&brief, field.CodeBlock(string(encoded)))
	} else {
		brief.WriteString("No Investigator result belongs to this head.\n")
		author = nil
	}
	appendSpikeDependants(&brief, dependants, author)
	return brief.String(), nil
}

func (r reviewController) reviewAuthor(ctx context.Context, f Facts) (*controlplane.AttemptRecord, error) {
	head := f.PR.Head
	attempts := f.Attempts
	for len(attempts) != 0 {
		a, push, err := r.headPush(ctx, attempts, head, false)
		if err != nil || a.ID == "" {
			return nil, err
		}
		if a.Role != controlplane.RebaseRole {
			return &a, nil
		}
		// A mechanical rebase inherits the author of the head it replaced.
		head = push.Replaces
		attempts = attempts[:slices.IndexFunc(attempts, func(candidate controlplane.AttemptRecord) bool {
			return candidate.ID == a.ID
		})]
	}
	return nil, nil
}

func (r reviewController) headPush(ctx context.Context, attempts []controlplane.AttemptRecord, head string, includePending bool) (controlplane.AttemptRecord, controlplane.PushRecord, error) {
	for _, a := range slices.Backward(attempts) {
		if !a.WritesBranch {
			continue
		}
		pushes, err := r.store.Pushes(ctx, a.ID)
		if err != nil {
			return controlplane.AttemptRecord{}, controlplane.PushRecord{}, err
		}
		for _, push := range slices.Backward(pushes) {
			if push.Commit == head && (push.Outcome == controlplane.PushMoved ||
				includePending && push.Kind == controlplane.PushPassing && push.Outcome == controlplane.PushPending) {
				return a, push, nil
			}
		}
	}
	return controlplane.AttemptRecord{}, controlplane.PushRecord{}, nil
}

func (r reviewController) reviewPatches(ctx context.Context, key controlplane.Key, issue int, pr PRFact, role string, earlier Review) (map[string][]byte, string, error) {
	diff, err := r.repo.ComparePatches(ctx, pr.comparisonBase(), pr.Head)
	if err != nil {
		return nil, "", err
	}
	files := map[string][]byte{"review.patch": diff}
	instructions := fmt.Sprintf("\nRead the comparison of head %s against its base at %s/review.patch.\n", pr.Head, sandboxlayout.OutDir)
	if role != checker && earlier.Generation != 0 {
		admitted, err := r.material.HeadAdmitted(ctx, key, Branch(issue), earlier.Head)
		if err != nil {
			return nil, "", err
		}
		if admitted {
			diff, err := r.repo.ComparePatches(ctx, earlier.Head, pr.Head)
			if err != nil && !reviewComparisonUnavailable(err) {
				return nil, "", err
			}
			if err == nil {
				files["earlier.patch"] = diff
			}
		}
		if _, ok := files["earlier.patch"]; ok {
			instructions += fmt.Sprintf("Read GitHub's comparison from the merge base of the earlier and current heads at %s/earlier.patch.\n", sandboxlayout.OutDir)
		} else {
			instructions += "The comparison with the earlier head is unavailable. Judge the current head with the earlier findings above.\n"
		}
	}
	if !apitransport.FitLeaseFiles(files, nil) {
		return nil, "", errors.New("review comparison files cannot fit in a lease")
	}
	instructions += "The comparisons may omit their beginning or patches for large files. The worktree has the files for the current head.\n"
	return files, instructions, nil
}

// An earlier commit or its comparison can disappear after a rewrite.
// Transient transport and service failures still get a retry.
func reviewComparisonUnavailable(err error) bool {
	if errors.Is(err, github.ErrNotFound) {
		return true
	}
	var status *github.StatusError
	if !errors.As(err, &status) {
		return false
	}
	switch status.Status {
	case http.StatusNotFound, http.StatusConflict, http.StatusGone, http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}
