package control

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	shared "github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/tracker"
)

const (
	requirementDecide = "decide"
	requirementDesign = "design"
	requirementRefuse = "refuse"
	requirementHold   = "hold"
)

type requirementAnswer struct {
	Action      string `json:"action"`
	Reason      string `json:"reason"`
	Evidence    string `json:"evidence"`
	Original    string `json:"original,omitempty"`
	Replacement string `json:"replacement,omitempty"`
	Rejected    string `json:"rejected,omitempty"`
	Question    string `json:"question,omitempty"`
	Missing     string `json:"missing,omitempty"`
	Steps       string `json:"steps,omitempty"`
}

type requirementJudgment struct {
	Stop        time.Time          `json:"stop"`
	Compactions int                `json:"compactions,omitempty"`
	Base        string             `json:"base,omitempty"`
	Inputs      requirementInputs  `json:"inputs"`
	Answer      *requirementAnswer `json:"answer,omitempty"`
	Disposition string             `json:"disposition,omitempty"`
	Applied     time.Time          `json:"applied,omitzero"`
	Detail      string             `json:"detail,omitempty"`
}

type requirementInputs struct {
	Issue    string `json:"issue_revision"`
	Comments string `json:"comments_revision"`
	PR       int    `json:"pr,omitempty"`
	Head     string `json:"head,omitempty"`
}

type requirementReversal struct {
	Stop    time.Time      `json:"stop"`
	Comment github.Comment `json:"comment"`
}

func requirementStop(a *Attempt) bool {
	return a != nil && a.Outcome == outcomeStopped && a.Need != nil &&
		a.Need.Kind == needMaintainer && a.Need.Category == categoryRequirement
}

func localRequirementStop(a *Attempt) bool {
	if !requirementStop(a) || !a.class().active(kindAuthor) || a.Need.Scope != requirementLocal ||
		a.Purpose == purposeCeilingRecovery || a.Purpose == purposeCeilingRemainder {
		return false
	}
	switch a.Role {
	case config.RolePlanner, roleArchitect, config.RoleImplementer, config.RoleDesigner, config.RoleInvestigator:
		return len(validateNeed(a.Role, *a.Need)) == 0
	default:
		return false
	}
}

func (l Ledger) requirementGrantSpent() bool {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		if a.Outcome == outcomeReleased {
			break
		}
		if a.Role == config.RoleRequirementJudge {
			return true
		}
	}
	return false
}

func (l Ledger) requirementAuthor(stop time.Time) *Attempt {
	for i := range l.Attempts {
		if l.Attempts[i].Started.Equal(stop) && requirementStop(&l.Attempts[i]) {
			return &l.Attempts[i]
		}
	}
	return nil
}

// releasedRequirement keeps the saved stop across unfinished attempts and
// unrelated releases. An author settles it by finishing, with or without a
// change, or by stopping again with a need. A finished plan settles only a
// planner's stop.
func (l Ledger) releasedRequirement() *Attempt {
	plannerFinished := false
	for i, a := range slices.Backward(l.Attempts) {
		if a.Outcome == outcomeReleased {
			if i == 0 {
				continue
			}
			hold := l.Attempts[i-1]
			if hold.Outcome != outcomeEscalated || hold.Statement == nil {
				continue
			}
			prior := Ledger{Attempts: l.Attempts[:i-1]}
			stop := prior.requirementAuthor(hold.Statement.Raised)
			if judge := prior.last(); stop == nil && judge != nil && judge.Requirement != nil {
				stop = prior.requirementAuthor(judge.Requirement.Stop)
			}
			if stop != nil {
				if plannerFinished && authored(*stop, config.RolePlanner) {
					return nil
				}
				return stop
			}
		}
		if !a.class().active(kindAuthor) {
			continue
		}
		switch a.Outcome {
		case outcomeStopped, outcomeMet, outcomeMetUnchecked, outcomeNoChanges:
			return nil
		case outcomeDone:
			if !authored(a, config.RolePlanner) {
				return nil
			}
			plannerFinished = true
		}
	}
	return nil
}

func maintainerNeedStatement(n Need) Statement {
	return Statement{Summary: n.Summary, Blocks: n.What, Why: n.Why, Do: n.Do, Category: n.Category, Cause: causeNeed}
}

func requirementRoute(o observed, limits config.Limits, stop *Attempt) action {
	st := maintainerNeedStatement(*stop.Need)
	hold := action{kind: actEscalate, reason: st.Summary, statement: &st}
	if !localRequirementStop(stop) || o.ledger.ceilingRemainder() != nil || o.ledger.ceilingTriage() != nil ||
		o.recoveryProblem != nil || o.needsBuild != nil || o.suspended != nil || o.mergeQueue.Queued {
		return hold
	}
	role := o.authorRole()
	if authored(*stop, config.RolePlanner) {
		role = config.RolePlanner
	}
	switch {
	case o.ledger.requirementGrantSpent():
		st.Blocks += "\n\nThe Requirement judge grant between maintainer releases is spent."
	case o.spend.outcome == issues.AtCeiling || o.spend.outcome == issues.AtCap:
		st.Blocks += fmt.Sprintf("\n\nThe Requirement judge needs spend below the issue ceiling. Recorded spend is $%.2f, ceiling $%.2f, cap $%.2f.", o.spend.total, o.spend.ceiling, o.spend.cap)
	case o.ledger.spentAttempts(role) >= o.ledger.attemptAllowance(role, limits.Attempts, o.blockedBy):
		st.Blocks += "\n\nThere is no ordinary attempt left for the interrupted job."
	default:
		return action{kind: actJudgeRequirement, reason: st.Summary, statement: &st}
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

func requirementInput(issue github.Issue, pr *github.PR, comments []github.Comment) requirementInputs {
	revisions := make([]string, 0, len(comments))
	for _, c := range comments {
		revisions = append(revisions, fmt.Sprintf("%d %s %s %s %s", c.ID, c.User.Login, c.CreatedAt, c.UpdatedAt, tracker.BodyRevision(c.Body)))
	}
	input := requirementInputs{
		Issue:    tracker.BodyRevision(issue.User.Login + "\n" + issue.Title + "\n" + issue.Body),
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
	judges judges
	git    interface {
		Head(ctx context.Context, work string) (string, error)
		Git(ctx context.Context, dir string, stdin []byte, args ...string) (string, error)
	}
	// live reads the issue as it is now, after what the pass observed.
	live interface {
		Observe(ctx context.Context, issue int, branch string) (github.Observation, error)
	}
	facts interface {
		selects(issue github.Issue) bool
		requirementComments(ctx context.Context, n int) ([]github.Comment, error)
		requirementBrief(o observed, comments []github.Comment, stop *Attempt, j requirementJudgment) string
	}
}

func (j *requirementJob) run(ctx context.Context, c jobContext, o observed) (jobUpdate, error) {
	stop := o.ledger.last()
	rec := Attempt{
		Role: config.RoleRequirementJudge, Started: time.Now(),
		Requirement: &requirementJudgment{Stop: stop.Started},
	}
	if launched, err := j.ask(ctx, c, o, stop, &rec); err != nil {
		// A stop before the launch was recorded leaves the grant available.
		if (ctx.Err() != nil || errors.Is(err, errSwitching)) && !launched {
			return nil, err
		}
		rec.Outcome, rec.Detail = outcomeFailed, err.Error()
	}
	return completed{rec}, nil
}

// ask takes the judgment into rec and reports whether the judge was launched.
func (j *requirementJob) ask(ctx context.Context, c jobContext, o observed, stop, rec *Attempt) (launched bool, err error) {
	n := o.issue.Number
	cfg := j.cfg()
	rec.Profile, err = shared.SelectIndependent(cfg.Roles[rec.Role].Profiles, &stop.Profile, "", j.judges.family)
	if err != nil {
		return false, err
	}
	template := cfg.Templates[rec.Role]
	if template == nil {
		return false, fmt.Errorf("the Requirement judge template is unavailable")
	}
	// Read a separate default-branch tree. Delivery's checked and kept
	// work stays available to the author, and only the PR diff reaches /launch.
	work, err := c.checkout(ctx, j.base(), true)
	if err != nil {
		return false, err
	}
	report, err := work.shell(ctx, false)
	if err == nil && report != "" {
		err = fmt.Errorf("judge development shell: %s", report)
	}
	if err != nil {
		return false, err
	}
	rec.EnvID = work.envID()
	judgment := rec.Requirement
	judgment.Base, err = j.git.Head(ctx, work.dir())
	if err != nil {
		return false, err
	}
	comments, err := j.facts.requirementComments(ctx, n)
	if err != nil {
		return false, err
	}
	judgment.Inputs = requirementInput(o.issue, o.pr, comments)
	live, err := j.live.Observe(ctx, n, branchName(n))
	if err != nil {
		return false, err
	}
	live.PR = o.ledger.withoutCompletedPR(live.Issue, live.PR)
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
		patch, err := j.git.Git(ctx, work.dir(), nil, "diff", judgment.Base+"..."+judgment.Inputs.Head)
		if err != nil {
			return false, err
		}
		files = map[string]string{"diff.patch": patch}
	}
	read := func(run jobReply) ([]string, error) {
		rec.Outcome, rec.Detail = run.outcome, run.detail
		if run.outcome != "" {
			return nil, nil
		}
		answer, problems := decodeRequirementAnswer(template, run.result)
		if len(problems) == 0 {
			judgment.Answer = answer
			rec.Outcome, rec.Detail = outcomeDone, answer.Action+": "+answer.Reason
		}
		return problems, nil
	}
	// The judge is asked once, so that an interrupted judgment spends the grant.
	turn := jobTurn{
		text: brief, files: files, once: true,
		timeout:     boundedTurn(template.Limits.TurnRuntime, cfg.Limits.AttemptTimeout.Duration),
		compactions: &compactionLimit{max: template.Limits.Compactions, exceeded: errRequirementCompactions},
	}
	err = c.withSlot(ctx, func(slot jobSlot) error {
		reply, err := slot.ask(ctx, work, rec, turn)
		launched = reply.launched
		if err != nil {
			return err
		}
		problems, err := read(reply)
		if err != nil {
			return err
		}
		return askRepair(ctx, slot, work, rec, turn, "review", reply, problems, read)
	})
	return launched, err
}

// applyRequirement settles the stored result with the currently admitted
// inputs. Recording the disposition and its keyed display together lets
// publication recover without applying a late answer or asking again.
func (s *Kindling) applyRequirement(ctx context.Context, o observed) error {
	last := o.ledger.last()
	j := last.Requirement
	n := o.issue.Number
	v, err := s.gh.Observe(ctx, n, branchName(n))
	if err != nil {
		return err
	}
	v.PR = o.ledger.withoutCompletedPR(v.Issue, v.PR)
	if held(v.Issue, v.PR) {
		return s.recordHold(ctx, observed{issue: v.Issue, pr: v.PR})
	}
	if v.Issue.State != "open" || v.PR != nil && v.PR.Merged {
		return nil
	}
	stop := o.ledger.requirementAuthor(j.Stop)
	why := ""
	switch {
	case !s.selects(v.Issue):
		why = "The issue is no longer admitted."
	case !localRequirementStop(stop):
		why = "The original stop no longer grants local authority."
	case j.Answer == nil || last.Outcome != outcomeDone:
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

	err = s.recordDisplay(ctx, n, func(d *issueDocument) {
		if a := d.Ledger.last(); a == nil || !a.Started.Equal(last.Started) {
			return
		}
		entry := d.Ledger.last().Requirement
		if entry.Disposition != "" {
			return
		}
		entry.Applied = time.Now()
		entry.Disposition, entry.Detail = requirementHold, why
		if why == "" {
			entry.Disposition = entry.Answer.Action
		}
		switch entry.Disposition {
		case requirementDecide:
			addRecord(&d.Requirements, entry.Stop, n, keyMarker(kindRequirement, timeKey(entry.Stop)), entry.account())
		case requirementDesign:
			a := entry.Answer
			d.Ledger.last().Need = &Need{Kind: needDesign, Summary: oneLine(a.Question, 120), What: a.Question, Why: a.Reason + "\n\n" + a.Evidence}
		}
	})
	if err == nil {
		s.queue.add(n)
	}
	return err
}

func (j requirementJudgment) account() string {
	a := j.Answer
	return fmt.Sprintf("## Requirement decision\n\n**Original.** %s\n\n**Replacement.** %s\n\n**Reason.** %s\n\n**Evidence.** %s\n\n**Rejected alternatives.** %s\n\nJudged against default-branch revision `%s`.",
		neutralise(a.Original), neutralise(a.Replacement), neutralise(a.Reason), neutralise(a.Evidence), neutralise(a.Rejected), j.Base)
}

func requirementNext(o observed, limits config.Limits, a *Attempt) (action, bool) {
	j := a.Requirement
	switch j.Disposition {
	case "":
		return action{kind: actApplyRequirement, reason: "apply the recorded requirement judgment"}, true
	case requirementDesign:
		return action{
			kind: actTriage, final: !triageable(o, limits),
			reason: "The Requirement judge identified a separate design question.\n\n" +
				a.Need.What + "\n\n" + a.Need.Why,
		}, true
	case requirementHold, requirementRefuse:
		stop := o.ledger.requirementAuthor(j.Stop)
		if !requirementStop(stop) {
			return escalation(causeNeed, "Requirement judgment has no live author stop", j.Detail), true
		}
		st := maintainerNeedStatement(*stop.Need)
		if j.Disposition == requirementRefuse {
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

// requirementDirection returns the last accepted change to the delivery
// criterion. A release with qualifying direction binds it to the old decision.
func (l Ledger) requirementDirection() (*Attempt, time.Time) {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := &l.Attempts[i]
		switch {
		case a.Reversal != nil:
			return a, a.Started
		case a.Requirement != nil && a.Requirement.Disposition == requirementDecide:
			return a, a.Requirement.Applied
		}
	}
	return nil, time.Time{}
}

func (l Ledger) requirementDecisions() []*requirementJudgment {
	var decisions []*requirementJudgment
	var reversed []time.Time
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		if a.Reversal != nil {
			reversed = append(reversed, a.Reversal.Stop)
		}
		j := a.Requirement
		if j != nil && j.Disposition == requirementDecide && !slices.ContainsFunc(reversed, j.Stop.Equal) {
			decisions = append(decisions, j)
		}
	}
	slices.Reverse(decisions)
	return decisions
}

// resumeRequirement keeps the old head out of review and merge until the
// interrupted author has delivered under the changed criterion.
func resumeRequirement(o observed, limits config.Limits) (action, bool) {
	direction, since := o.ledger.requirementDirection()
	saved := o.ledger.releasedRequirement()
	if direction == nil && saved == nil {
		return action{}, false
	}
	var stop *Attempt
	reason := "resume delivery under the Requirement judge's decision"
	switch {
	case saved != nil:
		stop = saved
		reason = "revisit the saved requirement stop after release"
	case direction.Reversal != nil:
		reason = "deliver the maintainer's replacement direction"
	case direction.Requirement != nil:
		stop = o.ledger.requirementAuthor(direction.Requirement.Stop)
	}
	role := o.authorRole()
	if stop != nil && authored(*stop, config.RolePlanner) {
		role = config.RolePlanner
	}
	// A delivery satisfies this direction across releases and deferrals.
	if saved == nil && slices.ContainsFunc(o.ledger.Attempts, func(a Attempt) bool {
		return a.Outcome == outcomeDone && a.Started.After(since) && authored(a, role)
	}) {
		return action{}, false
	}
	if len(o.blockedBy) > 0 {
		return action{kind: actWait, reason: "blocked by " + issueRefs(o.blockedBy)}, true
	}
	if role == config.RolePlanner {
		act := plan(o, limits)
		if act.kind == actPlan {
			act.reason = reason
		}
		return act, true
	}
	if o.pr == nil {
		if act, wait := atCap(o, limits); wait {
			return act, true
		}
		act := implement(o, limits, nil, reason)
		act.freshAuthor = true
		return act, true
	}
	fix := &fixInput{
		head: o.pr.Head.SHA, review: o.latestReview, asked: o.asked, requested: o.requested,
		ci: o.ciFailed, interrupted: o.groupInterrupted, repair: o.ledger.failedRebaseRepair(o.pr.Head.SHA),
	}
	if len(o.groupFailed) > 0 || o.groupOwnCause {
		fix.ci, fix.group = o.groupFailed, true
	}
	if fix.review != nil && fix.review.Verdict == outcomeApprove {
		fix.review = nil
	}
	act := implement(o, limits, fix, reason)
	act.freshAuthor = true
	return act, true
}

func (s *Kindling) requirementReversal(ctx context.Context, o observed, l Ledger) (*requirementReversal, error) {
	active := l.requirementDecisions()
	if len(active) == 0 {
		return nil, nil
	}
	j := active[len(active)-1]
	// The label event can predate Kindling's first observation of a manual
	// hold. Read the interval from GitHub, with the observed hold as fallback.
	hold := l.last()
	start := hold.Started
	since := j.Applied
	for i := len(l.Attempts) - 2; i >= 0; i-- {
		if prior := l.Attempts[i]; prior.Outcome == outcomeReleased {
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
	numbers := []int{o.issue.Number}
	if o.pr != nil && o.pr.State == "open" && !o.pr.Merged {
		numbers = append(numbers, o.pr.Number)
	}
	// Covered PRs kept the hold in force even after closing.
	covered := hold.coveredPRs()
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
	comments, err := s.requirementComments(ctx, o.issue.Number)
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
	return &requirementReversal{Stop: j.Stop, Comment: latest}, nil
}

// linkRequirementDecisions stages a pointer on each open PR for the issue.
// The issue notice URL is the persisted address and the stop key recovers
// the pointer after a lost POST.
func (s *Kindling) linkRequirementDecisions(ctx context.Context, o observed, doc issueDocument) error {
	if o.pr == nil || o.pr.State != "open" || o.held() {
		return nil
	}
	pr := o.pr.Number
	var missing []displayRecord[time.Time]
	for _, j := range o.ledger.requirementDecisions() {
		for _, notice := range doc.Requirements {
			if notice.Value.Equal(j.Stop) && notice.Display.URL != "" &&
				!slices.ContainsFunc(doc.PullRequests[pr].RequirementLinks, func(link displayRecord[time.Time]) bool {
					return link.Value.Equal(j.Stop)
				}) {
				missing = append(missing, notice)
			}
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return s.recordDisplay(ctx, o.issue.Number, func(d *issueDocument) {
		d.editPR(pr, func(p *pullRequestRecords) {
			for _, notice := range missing {
				addRecord(&p.RequirementLinks, notice.Value, pr, keyMarker(kindRequirementLink, timeKey(notice.Value)),
					fmt.Sprintf("See the [recorded requirement decision](%s) for this work.", notice.Display.URL))
			}
		})
	})
}
