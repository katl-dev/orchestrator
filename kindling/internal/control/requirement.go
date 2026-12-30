package control

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func localRequirementStop(a *ledger.Attempt) bool {
	if !ledger.RequirementStop(a) || !a.Class().Active(ledger.KindAuthor) || a.Need.Scope != ledger.RequirementLocal ||
		a.Purpose == ledger.PurposeCeilingRecovery || a.Purpose == ledger.PurposeCeilingRemainder {
		return false
	}
	switch a.Role {
	case config.RolePlanner, ledger.RoleArchitect, config.RoleImplementer, config.RoleDesigner, config.RoleInvestigator:
		return len(answers.ValidateNeed(a.Role, *a.Need)) == 0
	default:
		return false
	}
}

func maintainerNeedStatement(n ledger.Need) ledger.Statement {
	return ledger.Statement{Summary: n.Summary, Blocks: n.What, Why: n.Why, Do: n.Do, Category: n.Category, Cause: ledger.CauseNeed}
}

func (c cascade) requirementRoute(o observed, limits config.Limits, stop *ledger.Attempt) action {
	st := maintainerNeedStatement(*stop.Need)
	hold := action{kind: actEscalate, reason: st.Summary, statement: &st}
	if !localRequirementStop(stop) || o.Ledger.CeilingRemainder() != nil || o.Ledger.CeilingTriage() != nil ||
		o.recoveryProblem != nil || o.needsBuild != nil || o.Suspended != nil || o.mergeQueue.Queued {
		return hold
	}
	role := o.AuthorRole()
	if ledger.Authored(*stop, config.RolePlanner) {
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

// RequirementComments admits exactly the human comments that can affect the
// choice. The revision includes edits even when the text is restored.
func (s *Kindling) RequirementComments(ctx context.Context, n int) ([]github.Comment, error) {
	comments, err := s.gh.Comments(ctx, n)
	if err != nil {
		return nil, err
	}
	comments = slices.DeleteFunc(comments, func(c github.Comment) bool {
		return !s.facts.Admitted(c) || strings.HasSuffix(c.User.Login, "[bot]") ||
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

// applyRequirement settles the stored result with the currently admitted
// inputs. Recording the disposition and its keyed display together lets
// publication recover without applying a late answer or asking again.
func (s *Kindling) applyRequirement(ctx context.Context, o observed) error {
	last := o.Ledger.Last()
	j := last.Requirement
	n := o.Issue.Number
	v, err := s.gh.Observe(ctx, n, issue.BranchName(n))
	if err != nil {
		return err
	}
	v.PR = o.Ledger.WithoutCompletedPR(v.Issue, v.PR)
	if issue.Held(v.Issue, v.PR) {
		return s.recordHold(ctx, observed{Snapshot: issue.Snapshot{Issue: v.Issue, PR: v.PR}})
	}
	if v.Issue.State != "open" || v.PR != nil && v.PR.Merged {
		return nil
	}
	stop := o.Ledger.RequirementAuthor(j.Stop)
	why := ""
	switch {
	case !s.Selects(v.Issue):
		why = "The issue is no longer admitted."
	case !localRequirementStop(stop):
		why = "The original stop no longer grants local authority."
	case j.Answer == nil || last.Outcome != ledger.OutcomeDone:
		why = "The Requirement judge did not produce a usable answer. " + last.Detail
	default:
		comments, err := s.RequirementComments(ctx, n)
		if err != nil {
			return err
		}
		input := issue.RequirementInputsOf(v.Issue, v.PR, comments)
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
		entry.Disposition, entry.Detail = ledger.RequirementHold, why
		if why == "" {
			entry.Disposition = entry.Answer.Action
		}
		switch entry.Disposition {
		case ledger.RequirementDecide:
			issue.AddRecord(&d.Requirements, entry.Stop, n, issue.KeyMarker(issue.KindRequirement, ledger.TimeKey(entry.Stop)), issue.RequirementAccount(*entry))
		case ledger.RequirementDesign:
			a := entry.Answer
			d.Ledger.Last().Need = &ledger.Need{Kind: ledger.NeedDesign, Summary: ledger.OneLine(a.Question, 120), What: a.Question, Why: a.Reason + "\n\n" + a.Evidence}
		}
	})
	if err == nil {
		s.sched.Add(n)
	}
	return err
}

func (c cascade) requirementNext(o observed, limits config.Limits, a *ledger.Attempt) (action, bool) {
	j := a.Requirement
	switch j.Disposition {
	case "":
		return action{kind: actApplyRequirement, reason: "apply the recorded requirement judgment"}, true
	case ledger.RequirementDesign:
		return c.ordinaryTriageStep(o, limits, "The Requirement judge identified a separate design question.\n\n"+
			a.Need.What+"\n\n"+a.Need.Why), true
	case ledger.RequirementHold, ledger.RequirementRefuse:
		stop := o.Ledger.RequirementAuthor(j.Stop)
		if !ledger.RequirementStop(stop) {
			return escalation(ledger.CauseNeed, "Requirement judgment has no live author stop", j.Detail), true
		}
		st := maintainerNeedStatement(*stop.Need)
		if j.Disposition == ledger.RequirementRefuse {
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
	var stop *ledger.Attempt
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
	if stop != nil && ledger.Authored(*stop, config.RolePlanner) {
		role = config.RolePlanner
	}
	// A delivery satisfies this direction across releases and deferrals.
	if saved == nil && slices.ContainsFunc(o.Ledger.Attempts, func(a ledger.Attempt) bool {
		return a.Outcome == ledger.OutcomeDone && a.Started.After(since) && ledger.Authored(a, role)
	}) {
		return action{}, false
	}
	if len(o.blockedBy) > 0 {
		return action{kind: actWait, reason: "blocked by " + issue.NumberList(o.blockedBy)}, true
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
	fix := &issue.Fix{
		Head: o.PR.Head.SHA, Review: o.LatestReview, Asked: o.asked, Requested: o.requested,
		CI: o.CIFailed, Interrupted: o.groupInterrupted, Repair: o.Ledger.FailedRebaseRepair(o.PR.Head.SHA),
	}
	if len(o.groupFailed) > 0 || o.groupOwnCause {
		fix.CI, fix.Group = o.groupFailed, true
	}
	if fix.Review != nil && fix.Review.Verdict == ledger.OutcomeApprove {
		fix.Review = nil
	}
	return c.withFreshAuthor(c.implement(o, limits, fix, reason), fix), true
}

func (s *Kindling) requirementReversal(ctx context.Context, o observed, l ledger.Ledger) (*ledger.RequirementReversal, error) {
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
		if prior := l.Attempts[i]; prior.Outcome == ledger.OutcomeReleased {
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
	covered := coveredPRs(hold)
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
			if e.Label.Name == issue.LabelActionNeeded && e.CreatedAt.After(since) && (e.Event == "labeled" || e.Event == "unlabeled") {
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
	comments, err := s.RequirementComments(ctx, o.Issue.Number)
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
	return &ledger.RequirementReversal{Stop: j.Stop, Comment: latest}, nil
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
				issue.AddRecord(&p.RequirementLinks, notice.Value, pr, issue.KeyMarker(issue.KindRequirementLink, ledger.TimeKey(notice.Value)),
					fmt.Sprintf("See the [recorded requirement decision](%s) for this work.", notice.Display.URL))
			}
		})
	})
}
