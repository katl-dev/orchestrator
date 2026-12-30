package control

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/judges"

	shared "github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/tracker"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func localRequirementStop(a *issue.Attempt) bool {
	if !issue.RequirementStop(a) || !a.Class().Active(issue.KindAuthor) || a.Need.Scope != issue.RequirementLocal ||
		a.Purpose == issue.PurposeCeilingRecovery || a.Purpose == issue.PurposeCeilingRemainder {
		return false
	}
	switch a.Role {
	case config.RolePlanner, issue.RoleArchitect, config.RoleImplementer, config.RoleDesigner, config.RoleInvestigator:
		return len(answers.ValidateNeed(a.Role, *a.Need)) == 0
	default:
		return false
	}
}

func maintainerNeedStatement(n issue.Need) issue.Statement {
	return issue.Statement{Summary: n.Summary, Blocks: n.What, Why: n.Why, Do: n.Do, Category: n.Category, Cause: issue.CauseNeed}
}

func (c cascade) requirementRoute(o observed, limits config.Limits, stop *issue.Attempt) action {
	st := maintainerNeedStatement(*stop.Need)
	hold := action{kind: actEscalate, reason: st.Summary, statement: &st}
	if !localRequirementStop(stop) || o.Ledger.CeilingRemainder() != nil || o.Ledger.CeilingTriage() != nil ||
		o.recoveryProblem != nil || o.needsBuild != nil || o.Suspended != nil || o.mergeQueue.Queued {
		return hold
	}
	role := o.AuthorRole()
	if issue.Authored(*stop, config.RolePlanner) {
		role = config.RolePlanner
	}
	switch {
	case o.Ledger.RequirementGrantSpent():
		st.Blocks += "\n\nThe Requirement judge grant between maintainer releases is spent."
	case o.Spend.Outcome == issues.AtCeiling || o.Spend.Outcome == issues.AtCap:
		st.Blocks += fmt.Sprintf("\n\nThe Requirement judge needs spend below the issue ceiling. Recorded spend is $%.2f, ceiling $%.2f, cap $%.2f.", o.Spend.Total, o.Spend.Ceiling, o.Spend.Cap)
	case o.Ledger.SpentAttempts(role) >= attemptAllowance(o.Ledger, role, limits.Attempts, o.blockedBy):
		st.Blocks += "\n\nThere is no ordinary attempt left for the interrupted job."
	default:
		return action{kind: actJudgeRequirement, reason: st.Summary, statement: &st, job: c.jobs.requirement}
	}
	return hold
}

// requirementComments admits exactly the human comments that can affect the
// choice. The revision includes edits even when the text is restored.
func (s *Kindling) requirementComments(ctx context.Context, n int) ([]github.Comment, error) {
	comments, err := s.gh.Comments(ctx, n)
	if err != nil {
		return nil, err
	}
	comments = slices.DeleteFunc(comments, func(c github.Comment) bool {
		return !s.admitted(c) || strings.HasSuffix(c.User.Login, "[bot]") ||
			c.User.Login == s.self && !slices.Contains(s.trusted, c.User.Login)
	})
	slices.SortFunc(comments, func(a, b github.Comment) int {
		if order := a.CreatedAt.Compare(b.CreatedAt); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return comments, nil
}

func requirementInput(ghIssue github.Issue, pr *github.PR, comments []github.Comment) issue.RequirementInputs {
	revisions := make([]string, 0, len(comments))
	for _, c := range comments {
		revisions = append(revisions, fmt.Sprintf("%d %s %s %s %s", c.ID, c.User.Login, c.CreatedAt, c.UpdatedAt, tracker.BodyRevision(c.Body)))
	}
	input := issue.RequirementInputs{
		Issue:    tracker.BodyRevision(ghIssue.User.Login + "\n" + ghIssue.Title + "\n" + ghIssue.Body),
		Comments: tracker.BodyRevision(strings.Join(revisions, "\n")),
	}
	if pr != nil && pr.State == "open" && !pr.Merged {
		input.PR, input.Head = pr.Number, pr.Head.SHA
	}
	return input
}

var errRequirementCompactions = errors.New("requirement judge exceeded the compaction limit")

// requirementJob judges a stop that is a conflict between requirements. A
// stop is granted one judgment, so a launched one is recorded however it ends.
type requirementJob struct {
	cfg    func() *config.Config
	base   func() string
	judges judges.Chooser
	git    interface {
		Head(ctx context.Context, work string) (string, error)
		Git(ctx context.Context, dir string, stdin []byte, args ...string) (string, error)
	}
	// live reads the issue as it is now, after what the pass observed.
	live interface {
		Observe(ctx context.Context, number int, branch string) (github.Observation, error)
	}
	facts interface {
		selects(ghIssue github.Issue) bool
		requirementComments(ctx context.Context, n int) ([]github.Comment, error)
		requirementBrief(o issue.Snapshot, comments []github.Comment, stop *issue.Attempt, j issue.RequirementJudgment) string
	}
}

func (j *requirementJob) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	stop := o.Ledger.Last()
	rec := issue.Attempt{
		Role: config.RoleRequirementJudge, Started: time.Now(),
		Requirement: &issue.RequirementJudgment{Stop: stop.Started},
	}
	if launched, err := j.ask(ctx, c, o, stop, &rec); err != nil {
		// A stop before the launch was recorded leaves the grant available.
		if (ctx.Err() != nil || errors.Is(err, jobs.ErrSuspended)) && !launched {
			return nil, err
		}
		rec.Outcome, rec.Detail = issue.OutcomeFailed, err.Error()
	}
	return issue.Completed{rec}, nil
}

// ask takes the judgment into rec and reports whether the judge was launched.
func (j *requirementJob) ask(ctx context.Context, c jobs.Context, o issue.Snapshot, stop, rec *issue.Attempt) (launched bool, err error) {
	n := o.Issue.Number
	cfg := j.cfg()
	rec.Profile, err = shared.SelectIndependent(cfg.Roles[rec.Role].Profiles, &stop.Profile, "", j.judges.Family)
	if err != nil {
		return false, err
	}
	template := cfg.Templates[rec.Role]
	if template == nil {
		return false, fmt.Errorf("the Requirement judge template is unavailable")
	}
	// Read a separate default-branch tree. Delivery's checked and kept
	// work stays available to the author, and only the PR diff reaches /launch.
	work, err := c.Checkout(ctx, j.base(), true)
	if err != nil {
		return false, err
	}
	report, err := work.Shell(ctx, false)
	if err == nil && report != "" {
		err = fmt.Errorf("judge development shell: %s", report)
	}
	if err != nil {
		return false, err
	}
	rec.EnvID = work.EnvID()
	judgment := rec.Requirement
	judgment.Base, err = j.git.Head(ctx, work.Dir())
	if err != nil {
		return false, err
	}
	comments, err := j.facts.requirementComments(ctx, n)
	if err != nil {
		return false, err
	}
	judgment.Inputs = requirementInput(o.Issue, o.PR, comments)
	live, err := j.live.Observe(ctx, n, branchName(n))
	if err != nil {
		return false, err
	}
	live.PR = o.Ledger.WithoutCompletedPR(live.Issue, live.PR)
	if held(live.Issue, live.PR) {
		return false, fmt.Errorf("a maintainer hold arrived before the Requirement judge ran")
	}
	if live.Issue.State != "open" || live.PR != nil && live.PR.Merged || !j.facts.selects(live.Issue) ||
		judgment.Inputs != requirementInput(live.Issue, live.PR, comments) {
		return false, fmt.Errorf("the admitted issue or pull request changed before judgment")
	}
	brief := j.facts.requirementBrief(o, comments, stop, *judgment)
	var files map[string]string
	if judgment.Inputs.PR != 0 {
		patch, err := j.git.Git(ctx, work.Dir(), nil, "diff", judgment.Base+"..."+judgment.Inputs.Head)
		if err != nil {
			return false, err
		}
		files = map[string]string{"diff.patch": patch}
	}
	read := func(run jobs.Reply) ([]string, error) {
		rec.Outcome, rec.Detail = run.Outcome, run.Detail
		if run.Outcome != "" {
			return nil, nil
		}
		answer, problems := decodeRequirementAnswer(template, run.Result)
		if len(problems) == 0 {
			judgment.Answer = answer
			rec.Outcome, rec.Detail = issue.OutcomeDone, answer.Action+": "+answer.Reason
		}
		return problems, nil
	}
	// The judge is asked once, so that an interrupted judgment spends the grant.
	turn := jobs.Turn{
		Text: brief, Files: files, Once: true,
		Timeout:     boundedTurn(template.Limits.TurnRuntime, cfg.Limits.AttemptTimeout.Duration),
		Compactions: &jobs.CompactionLimit{Max: template.Limits.Compactions, Exceeded: errRequirementCompactions},
	}
	err = c.WithSlot(ctx, func(slot jobs.Slot) error {
		reply, err := slot.Ask(ctx, work, rec, turn)
		launched = reply.Launched
		if err != nil {
			return err
		}
		problems, err := read(reply)
		if err != nil {
			return err
		}
		return jobs.AskRepair(ctx, slot, work, rec, turn, "review", reply, problems, read)
	})
	return launched, err
}

// applyRequirement settles the stored result with the currently admitted
// inputs. Recording the disposition and its keyed display together lets
// publication recover without applying a late answer or asking again.
func (s *Kindling) applyRequirement(ctx context.Context, o observed) error {
	last := o.Ledger.Last()
	j := last.Requirement
	n := o.Issue.Number
	v, err := s.gh.Observe(ctx, n, branchName(n))
	if err != nil {
		return err
	}
	v.PR = o.Ledger.WithoutCompletedPR(v.Issue, v.PR)
	if held(v.Issue, v.PR) {
		return s.recordHold(ctx, observed{Snapshot: issue.Snapshot{Issue: v.Issue, PR: v.PR}})
	}
	if v.Issue.State != "open" || v.PR != nil && v.PR.Merged {
		return nil
	}
	stop := o.Ledger.RequirementAuthor(j.Stop)
	why := ""
	switch {
	case !s.selects(v.Issue):
		why = "The issue is no longer admitted."
	case !localRequirementStop(stop):
		why = "The original stop no longer grants local authority."
	case j.Answer == nil || last.Outcome != issue.OutcomeDone:
		why = "The Requirement judge did not produce a usable answer. " + last.Detail
	default:
		comments, err := s.requirementComments(ctx, n)
		if err != nil {
			return err
		}
		input := requirementInput(v.Issue, v.PR, comments)
		switch {
		case j.Inputs.Issue != input.Issue:
			why = "The admitted issue revision changed during judgment."
		case j.Inputs.Comments != input.Comments:
			why = "The admitted issue comments changed during judgment."
		case j.Inputs.PR != input.PR || j.Inputs.Head != input.Head:
			why = "The open pull request or its head changed during judgment."
		}
	}

	err = s.recordDisplay(ctx, n, func(d *issue.Document) {
		if a := d.Ledger.Last(); a == nil || !a.Started.Equal(last.Started) {
			return
		}
		entry := d.Ledger.Last().Requirement
		if entry.Disposition != "" {
			return
		}
		entry.Applied = time.Now()
		entry.Disposition, entry.Detail = issue.RequirementHold, why
		if why == "" {
			entry.Disposition = entry.Answer.Action
		}
		switch entry.Disposition {
		case issue.RequirementDecide:
			issue.AddRecord(&d.Requirements, entry.Stop, n, issue.KeyMarker(issue.KindRequirement, issue.TimeKey(entry.Stop)), entry.Account())
		case issue.RequirementDesign:
			a := entry.Answer
			d.Ledger.Last().Need = &issue.Need{Kind: issue.NeedDesign, Summary: issue.OneLine(a.Question, 120), What: a.Question, Why: a.Reason + "\n\n" + a.Evidence}
		}
	})
	if err == nil {
		s.sched.Add(n)
	}
	return err
}

func (c cascade) requirementNext(o observed, limits config.Limits, a *issue.Attempt) (action, bool) {
	j := a.Requirement
	switch j.Disposition {
	case "":
		return action{kind: actApplyRequirement, reason: "apply the recorded requirement judgment"}, true
	case issue.RequirementDesign:
		return c.ordinaryTriageStep(o, limits, "The Requirement judge identified a separate design question.\n\n"+
			a.Need.What+"\n\n"+a.Need.Why), true
	case issue.RequirementHold, issue.RequirementRefuse:
		stop := o.Ledger.RequirementAuthor(j.Stop)
		if !issue.RequirementStop(stop) {
			return escalation(issue.CauseNeed, "Requirement judgment has no live author stop", j.Detail), true
		}
		st := maintainerNeedStatement(*stop.Need)
		if j.Disposition == issue.RequirementRefuse {
			a := j.Answer
			st.Blocks += "\n\nOptions in the original stop: " + st.Do +
				"\n\nThe Requirement judge refused. " + a.Missing + "\n\n" + a.Reason + "\n\n" + a.Evidence
			st.Do = a.Steps
		} else {
			st.Blocks += "\n\n" + j.Detail
		}
		return action{kind: actEscalate, reason: st.Summary, statement: &st}, true
	}
	return action{}, false
}

// resumeRequirement keeps the old head out of review and merge until the
// interrupted author has delivered under the changed criterion.
func (c cascade) resumeRequirement(o observed, limits config.Limits) (action, bool) {
	direction, since := o.Ledger.RequirementDirection()
	saved := o.Ledger.ReleasedRequirement()
	if direction == nil && saved == nil {
		return action{}, false
	}
	var stop *issue.Attempt
	reason := "resume delivery under the Requirement judge's decision"
	switch {
	case saved != nil:
		stop = saved
		reason = "revisit the saved requirement stop after release"
	case direction.Reversal != nil:
		reason = "deliver the maintainer's replacement direction"
	case direction.Requirement != nil:
		stop = o.Ledger.RequirementAuthor(direction.Requirement.Stop)
	}
	role := o.AuthorRole()
	if stop != nil && issue.Authored(*stop, config.RolePlanner) {
		role = config.RolePlanner
	}
	// A delivery satisfies this direction across releases and deferrals.
	if saved == nil && slices.ContainsFunc(o.Ledger.Attempts, func(a issue.Attempt) bool {
		return a.Outcome == issue.OutcomeDone && a.Started.After(since) && issue.Authored(a, role)
	}) {
		return action{}, false
	}
	if len(o.blockedBy) > 0 {
		return action{kind: actWait, reason: "blocked by " + issueRefs(o.blockedBy)}, true
	}
	if role == config.RolePlanner {
		act := c.plan(o, limits)
		if act.kind == actPlan {
			act.reason = reason
		}
		return act, true
	}
	if o.PR == nil {
		if act, wait := atCap(o, limits); wait {
			return act, true
		}
		return c.withFreshAuthor(c.implement(o, limits, nil, reason), nil), true
	}
	fix := &fixInput{
		head: o.PR.Head.SHA, review: o.LatestReview, asked: o.asked, requested: o.requested,
		ci: o.CIFailed, interrupted: o.groupInterrupted, repair: o.Ledger.FailedRebaseRepair(o.PR.Head.SHA),
	}
	if len(o.groupFailed) > 0 || o.groupOwnCause {
		fix.ci, fix.group = o.groupFailed, true
	}
	if fix.review != nil && fix.review.Verdict == issue.OutcomeApprove {
		fix.review = nil
	}
	return c.withFreshAuthor(c.implement(o, limits, fix, reason), fix), true
}

func (s *Kindling) requirementReversal(ctx context.Context, o observed, l issue.Ledger) (*issue.RequirementReversal, error) {
	active := l.RequirementDecisions()
	if len(active) == 0 {
		return nil, nil
	}
	j := active[len(active)-1]
	// The label event can predate Kindling's first observation of a manual
	// hold. Read the interval from GitHub, with the observed hold as fallback.
	hold := l.Last()
	start := hold.Started
	since := j.Applied
	for i := len(l.Attempts) - 2; i >= 0; i-- {
		if prior := l.Attempts[i]; prior.Outcome == issue.OutcomeReleased {
			if prior.Started.After(since) {
				since = prior.Started
			}
			break
		}
	}
	type labelEvent struct {
		item  int
		event github.IssueEvent
	}
	var labels []labelEvent
	numbers := []int{o.Issue.Number}
	if o.PR != nil && o.PR.State == "open" && !o.PR.Merged {
		numbers = append(numbers, o.PR.Number)
	}
	// Covered PRs kept the hold in force even after closing.
	covered := hold.CoveredPRs()
	for _, n := range covered {
		if !slices.Contains(numbers, n) {
			numbers = append(numbers, n)
		}
	}
	for _, n := range numbers {
		events, err := s.gh.IssueEvents(ctx, n)
		if github.IsNotFound(err) && slices.Contains(covered, n) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, e := range events {
			if e.Label.Name == labelActionNeeded && e.CreatedAt.After(since) && (e.Event == "labeled" || e.Event == "unlabeled") {
				labels = append(labels, labelEvent{n, e})
			}
		}
	}
	slices.SortStableFunc(labels, func(a, b labelEvent) int { return a.event.CreatedAt.Compare(b.event.CreatedAt) })
	var end time.Time
	labeled := make(map[int]bool)
	for _, e := range labels {
		switch e.event.Event {
		case "labeled":
			if len(labeled) == 0 {
				start, end = e.event.CreatedAt, time.Time{}
			}
			labeled[e.item] = true
		case "unlabeled":
			if labeled[e.item] {
				delete(labeled, e.item)
				if len(labeled) == 0 {
					end = e.event.CreatedAt
				}
			}
		}
	}
	comments, err := s.requirementComments(ctx, o.Issue.Number)
	if err != nil {
		return nil, err
	}
	var latest github.Comment
	var latestAt time.Time
	for _, c := range comments {
		at := c.UpdatedAt
		if at.Before(c.CreatedAt) {
			at = c.CreatedAt
		}
		if slices.Contains(s.trusted, c.User.Login) && !at.Before(start) &&
			(end.IsZero() || !at.After(end)) && at.After(latestAt) {
			latest, latestAt = c, at
		}
	}
	if latestAt.IsZero() {
		return nil, nil
	}
	return &issue.RequirementReversal{Stop: j.Stop, Comment: latest}, nil
}

// linkRequirementDecisions stages a pointer on each open PR for the issue.
// The issue notice URL is the persisted address and the stop key recovers
// the pointer after a lost POST.
func (s *Kindling) linkRequirementDecisions(ctx context.Context, o observed, doc issue.Document) error {
	if o.PR == nil || o.PR.State != "open" || o.held() {
		return nil
	}
	pr := o.PR.Number
	var missing []issue.DisplayRecord[time.Time]
	for _, j := range o.Ledger.RequirementDecisions() {
		for _, notice := range doc.Requirements {
			if notice.Value.Equal(j.Stop) && notice.Display.URL != "" &&
				!slices.ContainsFunc(doc.PullRequests[pr].RequirementLinks, func(link issue.DisplayRecord[time.Time]) bool {
					return link.Value.Equal(j.Stop)
				}) {
				missing = append(missing, notice)
			}
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return s.recordDisplay(ctx, o.Issue.Number, func(d *issue.Document) {
		d.EditPR(pr, func(p *issue.PullRequestRecords) {
			for _, notice := range missing {
				issue.AddRecord(&p.RequirementLinks, notice.Value, pr, issue.KeyMarker(issue.KindRequirementLink, issue.TimeKey(notice.Value)),
					fmt.Sprintf("See the [recorded requirement decision](%s) for this work.", notice.Display.URL))
			}
		})
	})
}
