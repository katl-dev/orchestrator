package control

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/judges"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// reviewJob has a finder report on the pull request head and, when it finds
// anything, a checker verify it, and returns the verdict with both attempts.
type reviewJob struct {
	cfg    func() *config.Config
	base   func() string
	log    *slog.Logger
	judges judges.Chooser
	git    interface {
		answers.BlobReader
		Diff(ctx context.Context, dir, base string) (string, error)
		ChangesSince(ctx context.Context, dir, prev string) (string, error)
	}
	text interface {
		planHistory(ctx context.Context, n int, plan *issue.Plan, head string) issue.PlanHistory
		reviewBrief(ctx context.Context, o issue.Snapshot, haveChanges bool) (string, error)
		checkerBrief(ctx context.Context, o issue.Snapshot, findings []finderFinding, haveChanges bool) (string, error)
	}
	// filing previews whether what the review would file can be filed.
	filing interface {
		previewArchitectureDrafts(ctx context.Context, o *issue.Snapshot) ([]issue.Draft, error)
		checkDrafts(ctx context.Context, source int, drafts []issue.Draft) (map[int]github.Issue, error)
		checkDraftCount(count int) error
	}
}

// reviewing is one run of a reviewJob.
type reviewing struct {
	*reviewJob
	c    jobs.Context
	o    issue.Snapshot
	work jobs.Work

	files          map[string]string
	added          map[string]map[int]bool // lines added since the earlier review
	haveChanges    bool
	fileFollowUps  bool
	archDrafts     []issue.Draft
	checkerProfile string
	rec, checker   issue.Attempt
}

func (j *reviewJob) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	head := o.PR.Head.SHA
	role := o.ReviewRole()
	previous := ""
	if o.LatestReview != nil && o.LatestReview.Risky == (role == config.RoleRiskyReviewer) {
		previous = o.LatestReview.Profile
	}
	profile, err := j.judges.Profile(o, role, previous)
	if err != nil {
		return nil, err
	}
	// Both are chosen before either runs, so that no finding is paid for
	// without a profile to check it.
	r := &reviewing{reviewJob: j, c: c, o: o, fileFollowUps: !o.Spike() && !o.Design()}
	r.checkerProfile, err = j.judges.Profile(o, config.RoleChecker, o.Ledger.LastProfile(config.RoleChecker))
	if err != nil {
		return nil, err
	}
	started := time.Now()

	brief, err := r.prepare(ctx)
	if err != nil {
		return nil, err
	}
	r.rec = issue.Attempt{
		Role: role, Profile: profile, Head: head, EnvID: r.work.EnvID(), Started: started,
		PlanStarted: o.PlanScope(),
	}
	result, err := r.find(ctx, brief)
	if err != nil {
		return jobs.FailedRepair(ctx, r.rec, err)
	}
	if r.rec.Outcome != "" {
		return issue.Completed{r.rec}, nil
	}
	if len(result.Findings) == 0 {
		return r.verdict(judgeReview(result, nil, o.Review, r.added, r.fileFollowUps, o.HeadFollowUps)), nil
	}
	return r.check(ctx, result)
}

// prepare checks out the head and returns the finder's brief with what goes
// beside it.
func (r *reviewing) prepare(ctx context.Context) (string, error) {
	n, head := r.o.Issue.Number, r.o.PR.Head.SHA
	work, err := r.c.Open(ctx, head)
	if err != nil {
		return "", err
	}
	r.work = work
	diff, err := r.git.Diff(ctx, work.Dir(), r.base())
	if err != nil {
		return "", err
	}
	r.o.PlanHistory = r.text.planHistory(ctx, n, r.o.Plan, head)
	r.files = map[string]string{"diff.patch": diff}
	if r.fileFollowUps {
		r.archDrafts, err = r.filing.previewArchitectureDrafts(ctx, &r.o)
		if err != nil {
			return "", fmt.Errorf("preview architectural follow-ups: %w", err)
		}
	}
	if r.o.Review != nil {
		changes, err := r.git.ChangesSince(ctx, work.Dir(), r.o.Review.Head)
		if err != nil {
			if ctx.Err() != nil {
				return "", err
			}
			r.log.Warn("read the changes since the earlier review without capping findings", "issue", n, "from", r.o.Review.Head, "err", err)
		} else {
			r.files["changes.patch"] = changes
			r.haveChanges = true
			r.added = gitws.AddedLines(changes)
		}
	}
	return r.text.reviewBrief(ctx, r.o, r.haveChanges)
}

func (r *reviewing) find(ctx context.Context, brief string) (reviewerResult, error) {
	o, head, rec := r.o, r.o.PR.Head.SHA, &r.rec
	turn := jobs.Turn{Text: brief, Files: r.files}
	if o.Returnable() {
		extended, err := withLowRisk(r.cfg().Templates[rec.Role].Schema())
		if err != nil {
			return reviewerResult{}, err
		}
		turn.Schema = extended
	}
	counts := answers.HeadLines{Git: r.git, Ctx: ctx, Rev: head, Counts: map[string]int{}, Contents: map[string][]string{}}
	validation := reviewContext(o.Review)
	validation.HeadLine = counts.Line
	var result reviewerResult
	// read takes the run's result into rec and returns what makes it unusable.
	read := func(run jobs.Reply) ([]string, error) {
		if run.Outcome != "" {
			rec.Outcome, rec.Detail = run.Outcome, run.Detail
			return nil, nil
		}
		raw := run.Result
		var reason string
		if o.Returnable() {
			var problems []string
			raw, reason, problems = splitLowRisk(raw)
			if len(problems) > 0 {
				return problems, nil
			}
		}
		var problems []string
		result, problems = decodeReviewer(r.cfg().Templates[rec.Role], raw, validation)
		if counts.Err != nil {
			return nil, counts.Err
		}
		if len(problems) > 0 {
			return problems, nil
		}
		if reason != "" {
			if len(result.Findings) > 0 || result.OpenDecision {
				return []string{lowRiskField + ": use null when you return findings or an open decision"}, nil
			}
			rec.Outcome, rec.Detail = issue.OutcomeLowRisk, reason
			return nil, nil
		}
		return r.refusals(ctx, o, result.Findings)
	}
	err := r.c.WithSlot(ctx, func(slot jobs.Slot) error {
		return jobs.AskChecked(ctx, slot, r.work, rec, turn, read)
	})
	return result, err
}

// check has the checker verify the findings. A checker that fails ends both
// attempts, so that the finder's spend and result stay recorded.
func (r *reviewing) check(ctx context.Context, result reviewerResult) (issue.Update, error) {
	o := r.o
	// The finder's checkpoint keeps its spend while the checker runs.
	r.checker = issue.Attempt{
		Role: config.RoleChecker, Profile: r.checkerProfile, Head: o.PR.Head.SHA, EnvID: r.work.EnvID(), Started: time.Now(),
		PlanStarted: o.PlanScope(),
	}
	var review issue.Review
	checkBrief, err := r.text.checkerBrief(ctx, o, result.Findings, r.haveChanges)
	if err != nil {
		return nil, err
	}
	c := reviewContext(o.Review)
	for _, f := range result.Findings {
		c.Elsewhere = append(c.Elsewhere, f.Facts.Elsewhere)
	}
	for _, d := range o.HeadFollowUps {
		c.FollowUpKeys = append(c.FollowUpKeys, d.Key)
	}
	readChecks := func(run jobs.Reply) ([]string, error) {
		r.checker.Outcome, r.checker.Detail = run.Outcome, run.Detail
		if run.Outcome != "" {
			return nil, nil
		}
		checks, problems := decodeChecker(r.cfg().Templates[config.RoleChecker], run.Result, c)
		if len(problems) > 0 {
			return problems, nil
		}
		review = judgeReview(result, checks, o.Review, r.added, r.fileFollowUps, o.HeadFollowUps)
		for _, d := range followUpDrafts(review.Findings) {
			if len(d.Body) > maxDraftBody {
				problems = append(problems, fmt.Sprintf("%s: use separate group keys or null so the sites and Done-when fit in each draft", d.Key))
			}
		}
		return problems, nil
	}
	err = r.c.WithSlot(ctx, func(slot jobs.Slot) error {
		return jobs.AskChecked(ctx, slot, r.work, &r.checker, jobs.Turn{Text: checkBrief, Files: r.files}, readChecks)
	})
	if err != nil || r.checker.Outcome != "" {
		if jobs.Stopping(ctx, err) {
			return nil, errors.Join(err, ctx.Err())
		}
		r.rec.Outcome, r.rec.Detail = issue.OutcomeFailed, issue.CheckerFailedDetail
		if err != nil {
			r.checker.Outcome, r.checker.Detail = issue.OutcomeFailed, err.Error()
		}
		return issue.Completed{r.rec, r.checker}, err
	}
	return r.verdict(review), nil
}

// verdict completes the review with the attempts that reached it.
func (r *reviewing) verdict(review issue.Review) issue.Update {
	o, head := r.o, r.o.PR.Head.SHA
	checked := !r.checker.Started.IsZero()
	if review.Verdict == issue.OutcomeApprove && slices.ContainsFunc(review.Findings, func(f issue.Finding) bool { return f.Disposition == reviewpolicy.Nit }) {
		review.Nits.Status = issue.NitPending
	}
	review.Head, review.Profile, review.PlanStarted = head, r.rec.Profile, o.PlanScope()
	_, review.RequirementRevision = o.Ledger.RequirementDirection()
	review.ReviewerRole = r.rec.Role
	review.Risky = r.rec.Role == config.RoleRiskyReviewer
	review.Family, review.Author = r.judges.Relation(o.Ledger.Writer(head), r.rec.Profile)
	if checked {
		if family, author := r.judges.Relation(o.Ledger.Writer(head), r.checker.Profile); family == "same" {
			review.CheckerSameFamily, review.Author = true, author
		}
	}
	if r.fileFollowUps {
		// Surface the combined filing limit before merge. It does not decide
		// the verdict, and filing checks it again against the merged batch.
		count := len(o.HeadFollowUps) + len(followUpDrafts(review.Findings)) + len(r.archDrafts)
		if err := r.filing.checkDraftCount(count); err != nil {
			review.FilingWarning = err.Error()
		}
	}
	r.rec.Outcome = review.Verdict
	update := recordedReview{pr: o.PR.Number, review: review, rec: r.rec}
	if checked {
		r.checker.Outcome = issue.OutcomeVerified
		update.checks = []issue.Attempt{r.checker}
	}
	return update
}

// recordedReview stores a verdict with the attempts that reached it. Publication can
// retry the comment by its marker without running either again.
type recordedReview struct {
	pr     int
	review issue.Review
	rec    issue.Attempt
	checks []issue.Attempt
}

func (r recordedReview) Apply(n int, d *issue.Document) error {
	d.CompleteAttempt(n, r.rec)
	for _, a := range r.checks {
		d.CompleteAttempt(n, a)
	}
	d.EditPR(r.pr, func(p *issue.PullRequestRecords) {
		issue.AddRecord(&p.Reviews, r.review, r.pr, issue.KeyMarker(issue.KindReview, issue.TimeKey(r.rec.Started)), issue.RenderReview(r.review))
	})
	return nil
}

// refusals checks every finding's draft before the checker runs, since
// any of the findings could become a follow-up.
func (j *reviewJob) refusals(ctx context.Context, o issue.Snapshot, findings []finderFinding) ([]string, error) {
	var problems []string
	for i, f := range findings {
		path := fmt.Sprintf("findings[%d]", i)
		d, _ := findingDraft(draftFinding{number: i + 1, finding: f.templateFinding, elsewhere: f.Elsewhere})
		drafts := []issue.Draft{d}
		if strings.TrimSpace(f.DoneWhen) == "" {
			problems = append(problems, path+".done_when: state the observable behaviour the follow-up requires")
		}
		if len(d.Body) > maxDraftBody {
			problems = append(problems, path+": the sites and Done-when exceed the filing size limit")
		}
		if _, err := j.filing.checkDrafts(ctx, o.Issue.Number, drafts); err != nil {
			var r refusal
			if !errors.As(err, &r) {
				return nil, err
			}
			problems = append(problems, path+": draft cannot be filed: "+r.Error())
		}
	}
	return problems, nil
}
