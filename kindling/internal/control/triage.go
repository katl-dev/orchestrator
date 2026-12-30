package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// triageJob records whether a stopped issue still holds and the decision
// about what happens next. The loop carries the decision out.
type triageJob struct {
	cfg  func() *config.Config
	base func() string
	text interface {
		triageBrief(ctx context.Context, o observed, order triageOrder) (string, error)
	}
}

// triageOrder is what the loop decided about the triage it wants.
type triageOrder struct {
	reason        string // why the issue stopped
	final         bool   // the ordinary allowance is spent
	restricted    bool   // one decision at the spend ceiling
	allowFiling   bool
	followClosure bool // the issue was just found to stand, so it may not be closed
}

func (j *triageJob) with(o triageOrder) modelJob { return triageWork{j, o} }

type triageWork struct {
	*triageJob
	order triageOrder
}

func (j triageWork) run(ctx context.Context, c jobContext, o observed) (jobUpdate, error) {
	order := j.order
	profile := escalate(o.ledger, config.RoleTriager, j.cfg().Roles[config.RoleTriager].Profiles, 0)
	started := time.Now()
	work, err := c.open(ctx, j.base())
	if err != nil {
		return nil, err
	}
	brief, err := j.text.triageBrief(ctx, o, order)
	if err != nil {
		return nil, err
	}
	rec := Attempt{Role: config.RoleTriager, Profile: profile, EnvID: work.envID(), Started: started, Final: order.final}
	if order.restricted {
		rec.Purpose = purposeCeilingTriage
		rec.TriageTarget = &triageTarget{SourceScope: closureScope(o.issue), Stop: order.reason, AllowFiling: order.allowFiling}
		if o.pr != nil && o.pr.State == "open" {
			rec.TriageTarget.PR, rec.TriageTarget.Head = o.pr.Number, o.pr.Head.SHA
		}
		if o.readablePlan() {
			rec.TriageTarget.PlanStarted = o.plan.Started
		}
	}
	if order.final {
		// Keep the reason the triager saw, including any refusal or closure
		// assessment, so a failed final triage can report it after restart.
		rec.TriageTarget = &triageTarget{Stop: order.reason}
	}
	turn := jobTurn{text: brief}
	if order.restricted {
		actions := `"close_issue", "maintainer"`
		if order.allowFiling && o.authorRole() == config.RoleImplementer {
			actions += `, "split"`
		}
		turn.schema = json.RawMessage(strings.Replace(string(triagerSchema),
			`"retry", "existing", "task", "design", "maintainer", "change", "redo", "split", "close_issue"`, actions, 1))
	}
	var run jobReply
	err = c.withSlot(ctx, func(slot jobSlot) (err error) {
		run, err = slot.ask(ctx, work, &rec, turn)
		return err
	})
	if err != nil {
		if !order.final && !order.restricted || stopping(ctx, err) {
			return nil, err
		}
		run.outcome, run.detail = outcomeFailed, err.Error()
	}

	rec.Outcome, rec.Detail = run.outcome, run.detail
	if run.outcome == "" {
		var t Triage
		if err := json.Unmarshal(run.result, &t); err != nil {
			rec.Outcome, rec.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
		} else {
			rec.Outcome, rec.Detail, rec.Triage = outcomeDone, t.Action+": "+t.Reason, &t
			switch {
			case order.restricted:
				if err := validateCeilingChoice(o, &rec); err != nil {
					rec.Outcome, rec.Detail, rec.Triage = outcomeFailed, err.Error(), nil
				} else if t.Action == triageSplit {
					replacement := o.issue
					replacement.Body = replacementBody(o.issue, t.ReplacementBody)
					rec.TriageTarget.ReplacementScope = closureScope(replacement)
				}
			case !order.final && t.Action == triageClose && order.followClosure:
				rec.Outcome, rec.Detail, rec.Triage = outcomeFailed, "closure is unavailable after the designer found that the issue stands", nil
			case !order.final && (t.replans() || t.Action == triageClose):
				rec.TriageTarget = &triageTarget{}
				if t.Action == triageClose {
					rec.TriageTarget.SourceScope = closureScope(o.issue)
					rec.TriageTarget.Stop = order.reason
				}
				if o.readablePlan() {
					rec.TriageTarget.PlanStarted = o.plan.Started
				}
				if o.pr != nil && o.pr.State == "open" {
					rec.TriageTarget.PR, rec.TriageTarget.Head = o.pr.Number, o.pr.Head.SHA
				}
			}
		}
	}
	return completed{rec}, nil
}

func (s *Kindling) triageBrief(ctx context.Context, o observed, order triageOrder) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	if err := s.writeLinkedWork(ctx, &b, o.issue.Number); err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "\n# Task\n\nKindling cannot proceed with issue #%d. Decide what unblocks it. /work holds the default branch, read-only.\n\n## Why it stopped\n\n%s\n", o.issue.Number, order.reason)
	s.writeStop(&b, o)
	if o.pr != nil && o.pr.State == "open" {
		if order.restricted {
			b.WriteString("A split must close the recorded PR.\n")
		} else if !order.final && o.authorRole() == config.RoleImplementer {
			b.WriteString("For a replan, choose keep or close.\n")
		}
	} else {
		b.WriteString("Leave pr_disposition empty.\n")
	}
	b.WriteString("\n## Allowed actions\n\n")
	if order.restricted {
		fmt.Fprintf(&b, "One ceiling decision. Spend $%.2f, ceiling $%.2f, cap $%.2f, remaining $%.2f.\n", o.spend.total, o.spend.ceiling, o.spend.cap, o.spend.cap-o.spend.total)
		b.WriteString("Choose close_issue or maintainer.")
		if order.allowFiling && o.authorRole() == config.RoleImplementer {
			b.WriteString(" You may also choose split, quoting moved_outcome verbatim from the original Done when. The remainder gets one fresh plan, two author grants and one normal review cycle.")
		}
		if !order.allowFiling {
			b.WriteString(" Closure may file no new drafts.")
		}
		b.WriteString("\nEvery other action is unavailable.\n")
		for _, a := range o.ledger.sinceRelease() {
			fmt.Fprintf(&b, "- %s %s: $%.4f\n", a.Role, a.Started.Format(time.RFC3339Nano), a.Cost)
		}
		doc, err := s.store.load(o.issue.Number)
		if err != nil {
			return "", err
		}
		for _, p := range doc.Plans {
			fmt.Fprintf(&b, "\nPrior plan (%s):\n%s\n", p.Value.Started.Format(time.RFC3339Nano), p.Value.Text)
		}
		for _, a := range o.ledger.sinceRelease() {
			if a.Replan != nil && a.Replan.SplitPart != 0 {
				part, err := s.recordedIssue(ctx, a.Replan.SplitPart)
				if err != nil {
					return "", err
				}
				state := part.State
				if state == "" {
					state = "missing"
				}
				if part.StateReason != "" {
					state += " (" + part.StateReason + ")"
				}
				fmt.Fprintf(&b, "\nPrior split part #%d: %s.\n", a.Replan.SplitPart, state)
			}
		}
	} else if order.final {
		if o.generation >= maxTriageGeneration {
			b.WriteString("This issue ends a chain of issues that triage filed, so it is ineligible for ordinary triage. ")
		} else {
			b.WriteString("This issue has spent its ordinary triage allowance. ")
		}
		if o.ledger.finalLinks() < maxFinalLinks {
			b.WriteString("Return `existing` if open issues provide what is needed. Name them in blocked_by and any stale dependants in release_dependants. Otherwise return `maintainer` with summary, why, do and category. Every other action is unavailable.\n")
		} else {
			b.WriteString("The final links since the last release are spent. Only `maintainer` may be returned; write summary, why, do and category for the maintainer.\n")
		}
	} else {
		b.WriteString("Choose from retry, existing, task, design and maintainer.\n")
		if o.authorRole() == config.RoleImplementer {
			b.WriteString("\nYou may choose redo or split.")
			if o.readablePlan() {
				b.WriteString(" You may also choose change to revise the plan above.")
			}
			b.WriteString("\n")
		}
		if !order.followClosure {
			b.WriteString("\nCheck whether the issue still holds against linked work, the tracker and the default branch before deciding what unblocks it. If it should close, choose close_issue with reason and evidence.\n")
		} else {
			b.WriteString("\nThe designer found that the issue still stands. close_issue is unavailable.\n")
		}
	}
	if err := s.writeOpenIssues(ctx, &b, o.issue.Number); err != nil {
		return "", err
	}
	return b.String(), nil
}

// writeStop writes the need from the stop being triaged, looking past a trailing
// spent diagnosis and any triage decisions and refusals. It also writes handovers,
// the last check report and review, the plan, the history and the open pull request.
func (s *Kindling) writeStop(b *strings.Builder, o observed) {
	var need *Need
	if last := o.ledger.withoutSpentDiagnosis().beforeTriage().last(); last != nil && last.Outcome == outcomeStopped && last.Need != nil {
		need = last.Need
	} else if last != nil && last.Requirement != nil {
		need = last.Need
		if stop := o.ledger.requirementAuthor(last.Requirement.Stop); stop != nil {
			writeRequirementNeed(b, *stop.Need)
		}
	} else if stop := o.releasedPrerequisite(); stop != nil && len(o.namedOpen) > 0 {
		// The release starts the history below, so the need is shown here.
		need = stop.Need
		fmt.Fprintf(b, "\nThe maintainer released the hold while %s, which the need below names, remained open.\n", issueRefs(o.namedOpen))
	}
	if need != nil {
		fmt.Fprintf(b, "\n**Need.** %s\n\n%s\n\n%s\n", neutralise(need.Kind), neutralise(need.What), neutralise(need.Why))
		if need.Kind == needSplit {
			fmt.Fprintf(b, "\n**Remains.** %s\n", neutralise(need.State))
		}
	}
	s.writeStopEvidence(b, o)
}

func (s *Kindling) writeStopEvidence(b *strings.Builder, o observed) {
	writeHandovers(b, o.ledger, o.authorRole())
	if report := s.lastCheckReport(o); report != "" {
		fmt.Fprintf(b, "\n## Last check report\n\n%s\n", neutralise(report))
	}
	if o.latestReview != nil {
		b.WriteString("\n## Latest review\n\n")
		writeReview(b, o.latestReview)
	}
	if o.readablePlan() {
		writePlan(b, o.plan)
	}
	b.WriteString("\n## History\n\n")
	for _, a := range o.ledger.sinceRelease() {
		fmt.Fprintf(b, "- %s %s `%s` %s: %s\n", a.Started.UTC().Format("2006-01-02 15:04 UTC"),
			a.Role, a.Profile, a.Outcome, oneLine(neutralise(a.Detail), 160))
	}
	if o.pr != nil && o.pr.State == "open" {
		fmt.Fprintf(b, "\nOpen pull request #%d at %s.\n", o.pr.Number, o.pr.Head.SHA)
	} else {
		b.WriteString("\nThere is no open pull request.\n")
	}
}

func (s *Kindling) writeOpenIssues(ctx context.Context, b *strings.Builder, except int) error {
	open, err := s.gh.OpenIssues(ctx, nil)
	if err != nil {
		return err
	}
	b.WriteString("\n## Other open issues\n\n")
	for _, i := range open {
		if i.Number != except && s.trusts(i.User.Login) {
			fmt.Fprintf(b, "- #%d: %s\n", i.Number, i.Title)
		}
	}
	return nil
}

func (o observed) readablePlan() bool {
	return o.planInForce() && strings.TrimSpace(o.plan.Text) != ""
}

// unblock carries out an unblock decision or links a stop's named prerequisites.
// Each write looks for its earlier effect first. The terminal ledger entry
// records completion after the requested changes succeed.
func (s *Kindling) unblock(ctx context.Context, o observed, limits config.Limits) error {
	o.ledger = o.ledger.withoutSpentDiagnosis()
	n, last := o.issue.Number, o.ledger.last()
	stop := o.prerequisiteToLink(limits)
	if pending := o.ledger.pendingCeilingSplit(); pending != nil {
		last, stop = pending, nil
	}
	ceilingFault := last != nil && last.Role == config.RoleDiagnoser && last.Purpose == purposeCeilingDiagnosis && last.CeilingDiagnosis != nil
	var t Triage
	if stop != nil {
		t = Triage{Action: triageExisting, BlockedBy: stop.Need.namedIssues(n), Reason: stop.Need.Summary}
	} else {
		t = *last.Triage
	}
	refuse := func(problem string) error {
		// Once the refusal is recorded, the next pass retries cleanup and
		// derives the fallback without retrying the same links.
		if err := s.appendAttempt(ctx, nil, n, Attempt{Role: roleKindling, Outcome: outcomeRefused, Detail: problem, Started: time.Now()}); err != nil {
			return err
		}
		if err := s.clearSplitMarker(ctx, n); err != nil {
			return err
		}
		s.queue.add(n)
		return nil
	}

	if t.replans() {
		if err := s.checkReplanTarget(ctx, o, last); err != nil {
			var rejected refusal
			if errors.As(err, &rejected) {
				return refuse(rejected.Error())
			}
			return err
		}
	}

	var blockers []int
	var splitPart int
	var released []github.Issue
	if t.Action == triageSplit || t.Action == triageExisting {
		var err error
		if released, err = s.releasable(ctx, o.issue, t.ReleaseDependants); err != nil {
			return err
		}
	}
	switch t.Action {
	case triageRetry, triageChange, triageRedo:
	case triageExisting:
		named := t.existingBlockers()
		if len(named) == 0 {
			return refuse("The decision did not name any existing blockers.")
		}
		var links []link
		for _, number := range named {
			if number == n || number <= 0 {
				return refuse(fmt.Sprintf("The decision named issue %d as a blocker, which cannot block this one.", number))
			}
			b, problem, err := s.openIssueByNumber(ctx, number)
			if err != nil {
				return err
			}
			if stop != nil && b.PullRequest != nil {
				return refuse(fmt.Sprintf("#%d is a pull request.", number))
			}
			if stop != nil && b.State == "closed" {
				continue
			}
			if ceilingFault && b.State == "closed" && b.PullRequest == nil && b.StateReason == "completed" {
				// The fix may have landed while applying this diagnosis.
				// Preserve its number for the rebuild verification.
				blockers = append(blockers, number)
				continue
			}
			if problem != "" {
				return refuse(problem)
			}
			blockers = append(blockers, number)
			links = append(links, link{waiting: o.issue, blocker: b})
		}
		if len(links) == 0 && (!ceilingFault || len(blockers) == 0) {
			return refuse(fmt.Sprintf("None of the named prerequisites (%s) is open.", issueRefs(named)))
		}
		// Released first, since a stale wait on this issue can be what makes a
		// new blocker close a cycle. What these issues needed has merged, so the
		// release stands even when a blocker below is refused.
		if err := s.releaseDependants(ctx, o.issue, released); err != nil {
			return err
		}
		if err := s.addLinks(ctx, links, nil); err != nil {
			var rejected refusal
			if errors.As(err, &rejected) {
				return refuse(rejected.Error())
			}
			return err
		}
	case triageTask, triageDesign, triageSplit:
		if strings.TrimSpace(t.Title) == "" || strings.TrimSpace(t.Body) == "" {
			return refuse("The decision asked for an issue without a title and a body.")
		}
		// The operation links the issue that stands for the draft, reads the link
		// back, and finds an earlier filing of this triage by its key.
		areas := areaLabels(o.issue)
		kind := t.Action
		var markSplit func() error
		if kind == triageSplit {
			kind = draftTask
			marker, err := encodeMarker(kindSplit, last.Started)
			if err != nil {
				return err
			}
			// Validate the body before registering a filing that has no
			// effects to recover. The marker write itself stays under the
			// registration and a retry finds it on the source.
			if !strings.Contains(o.issue.Body, marker) {
				marked := o.issue
				marked.Body += "\n\n" + marker
				if len(marked.Body) > maxCommentBody || len(replacementBody(marked, t.ReplacementBody)) > maxCommentBody {
					return refuse("There is no room to record the pending split in the source issue body.")
				}
				markSplit = func() error {
					if err := s.replaceIssueBody(ctx, o.issue, marked.Body); err != nil {
						return err
					}
					o.issue = marked
					return nil
				}
			}
		}
		blocks := []int{n}
		for _, d := range released {
			blocks = append(blocks, d.Number)
		}
		filed, err := s.fileDrafts(ctx, n, n, fmt.Sprintf("_Opened by kindling to unblock #%d._", n), []draft{{
			Key: origin{Started: last.Started}.key(), Title: oneLine(t.Title, 200), Body: t.Body,
			Kind: kind, Areas: areas, BlockedBy: t.BlockedBy, Blocks: blocks, Defect: t.Defect, Distinct: t.Action == triageSplit,
			KindlingChange: t.KindlingChange, Generation: o.generation + 1,
		}}, filingHooks{before: markSplit})
		var refused refusal
		if errors.As(err, &refused) {
			return refuse(refused.Error())
		} else if err != nil {
			return err
		}
		b := filed[0].Issue
		if t.Action == triageSplit {
			splitPart = b.Number
		}
		if b.State != "open" && t.Action != triageSplit && (!ceilingFault || b.StateReason != "completed") {
			return refuse(fmt.Sprintf("The decision asked for an issue that repeats #%d, which is closed, so it unblocks nothing.", b.Number))
		}
		if b.State == "open" || ceilingFault {
			blockers = []int{b.Number}
		}
		// Filing read back each dependant's link to the part, so none is free to
		// start between the two writes.
		if err := s.releaseDependants(ctx, o.issue, released); err != nil {
			return err
		}
	default:
		return refuse("The decision returned the unknown action " + t.Action + ".")
	}

	text := "**Unblocked: retrying.**\n\n" + neutralise(t.Reason)
	if len(blockers) > 0 {
		text = fmt.Sprintf("**Blocked by %s.** Kindling continues once all blockers close.\n\n%s", issueRefs(blockers), neutralise(t.Reason))
	}
	if t.replans() {
		body := replacementBody(o.issue, t.ReplacementBody)
		// Check the live body even on a replay that observed the replacement.
		if err := s.replaceIssueBody(ctx, o.issue, body); err != nil {
			var rejected refusal
			if errors.As(err, &rejected) {
				return refuse(rejected.Error())
			}
			return err
		}
		if t.PRDisposition == prClose {
			if err := s.disposeTriagePR(ctx, n, last, "**Closed for replanning.**\n\n"+neutralise(t.Reason)); err != nil {
				var rejected refusal
				if errors.As(err, &rejected) {
					return refuse(rejected.Error())
				}
				return err
			}
		}
		if last.Purpose == purposeCeilingTriage || t.Action == triageRedo || t.Action == triageSplit || t.PRDisposition == prClose {
			// The next author must not start with work from a failed approach,
			// a scope that was split or a closed pull request. A change that
			// closes no pull request revises a plan that mostly holds, so its
			// work stays. This precedes the completion row, and a repeated
			// drop finds no kept work.
			if err := s.ws.Drop(ctx, n); err != nil {
				return err
			}
		}
		if len(blockers) == 0 {
			text = "**Replanning.**\n\n" + neutralise(t.Reason)
		}
	}
	if len(released) > 0 {
		var numbers []int
		for _, d := range released {
			numbers = append(numbers, d.Number)
		}
		text += fmt.Sprintf("\n\nNo longer waiting on this issue: %s.", issueRefs(numbers))
	}
	if ceilingFault {
		text += "\n\nAffected attempts, with their recorded charges:"
		for _, a := range o.ledger.sinceRelease() {
			if slices.ContainsFunc(last.CeilingDiagnosis.Affected, a.Started.Equal) {
				text += fmt.Sprintf("\n- %s %s: $%.4f", a.Role, a.Started.Format(time.RFC3339Nano), a.Cost)
			}
		}
		text += fmt.Sprintf("\n\nAll recorded spend ($%.2f) remains charged to this issue.", o.spend.total)
	}
	if err := s.stateBlocked(ctx, n, text); err != nil {
		return err
	}
	detail := t.Reason
	if len(blockers) > 0 {
		detail = fmt.Sprintf("blocked by %s: %s", issueRefs(blockers), t.Reason)
	}
	s.log.Info("unblocking", "issue", n, "action", t.Action, "reason", detail)
	completed := Attempt{Role: roleKindling, Outcome: outcomeDeferred, Detail: detail, Started: time.Now()}
	if ceilingFault {
		completed.CeilingDiagnosis = last.CeilingDiagnosis
	}
	if stop != nil {
		completed.Outcome = outcomeLinked
	}
	if t.replans() {
		completed.Outcome = outcomeReplanned
		if last.Purpose == purposeCeilingTriage {
			completed.Purpose = purposeCeilingTriage
		}
		completed.Replan = &replanCompletion{TriageStarted: last.Started, Blockers: blockers, SplitPart: splitPart}
	} else {
		completed.Blockers = blockers
	}
	if err := s.appendAttempt(ctx, nil, n, completed); err != nil {
		return err
	}
	if err := s.clearSplitMarker(ctx, n); err != nil {
		return err
	}
	// A new blocker is only worked on once a resync selects it.
	s.jobs.Go(func() { s.resync(ctx) })
	return nil
}

// releasable returns the open dependants of source among the named issues. One
// released by an earlier pass no longer waits on source and is left out.
func (s *Kindling) releasable(ctx context.Context, source github.Issue, named []int) ([]github.Issue, error) {
	if len(named) == 0 {
		return nil, nil
	}
	dependants, err := s.openDependants(ctx, source.Number)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(dependants, func(d github.Issue) bool {
		return !slices.Contains(named, d.Number)
	}), nil
}

// releaseDependants stops the dependants waiting on source. A dependant that
// kindling blocked also holds source in its ledger, which counts without a link.
// That record is settled first, so a repeat finds any unfinished dependant by
// its link.
func (s *Kindling) releaseDependants(ctx context.Context, source github.Issue, dependants []github.Issue) error {
	for _, d := range dependants {
		doc, err := s.store.load(d.Number)
		if err != nil {
			return err
		}
		waits := func(a *Attempt) bool {
			return a != nil && slices.Contains(a.recordedBlockers(), source.Number) && !slices.Contains(a.ReleasedBlockers, source.Number)
		}
		if waits(doc.Ledger.lastGrant()) {
			if err := s.store.edit(d.Number, func(doc *issueDocument) {
				if grant := doc.Ledger.lastGrant(); waits(grant) {
					grant.ReleasedBlockers = append(grant.ReleasedBlockers, source.Number)
				}
			}); err != nil {
				return err
			}
		}
		if err := s.removeLink(ctx, link{waiting: d, blocker: source}); err != nil {
			return err
		}
		s.log.Info("released dependant", "issue", d.Number, "from", source.Number)
	}
	return nil
}

// checkReplanTarget validates the model fields and the controller's recorded
// evidence before the decision can write issue scope or update a pull request.
func (s *Kindling) checkReplanTarget(ctx context.Context, o observed, a *Attempt) error {
	t, target := a.Triage, a.TriageTarget
	if o.authorRole() != config.RoleImplementer || target == nil {
		return refusal("Only an implementer issue can be replanned from recorded evidence.")
	}
	if a.Purpose == purposeCeilingTriage {
		if closureScope(o.issue) == target.SourceScope {
			if err := validateCeilingChoice(o, a); err != nil {
				return err
			}
		} else if !holdsReplacement(o.issue, a) {
			return refusal("The source scope changed after ceiling triage.")
		}
	}
	if strings.TrimSpace(t.Reason) == "" || strings.TrimSpace(t.Guidance) == "" || replacementScope(t.ReplacementBody) == "" {
		return refusal("Replanning requires a reason, guidance and a complete replacement issue body.")
	}
	if t.Action == triageChange && (!o.readablePlan() || target.PlanStarted.IsZero() || !target.PlanStarted.Equal(o.plan.Started)) {
		return refusal("The plan to revise is no longer in force or is unreadable.")
	}
	if len(replacementBody(o.issue, t.ReplacementBody)) > maxCommentBody {
		return refusal("The replacement issue body exceeds GitHub's body limit.")
	}
	if t.Action == triageSplit && (strings.TrimSpace(t.Title) == "" || strings.TrimSpace(t.Body) == "" ||
		!slices.Contains([]string{defectNone, defectMerged, defectFailsCheck}, t.Defect)) {
		return refusal("A split requires a first part with a title, body and defect classification.")
	}
	if t.Action == triageSplit && !hasDoneWhen(t.Body) {
		return refusal("The first part of a split must state a Done when on a line that begins `" + doneWhenHeading + "`.")
	}

	if target.PR == 0 {
		if t.PRDisposition != "" || o.pr != nil {
			return refusal("Replanning without an open pull request requires an empty disposition and no replacement pull request.")
		}
		return nil
	}
	if (t.PRDisposition != prKeep && t.PRDisposition != prClose) || target.Head == "" {
		return refusal("An open pull request requires a keep or close disposition and a recorded head.")
	}
	_, err := s.checkTriagePR(ctx, o.issue.Number, o.pr, o.branchHead, target, t.PRDisposition == prClose)
	return err
}

func (s *Kindling) checkTriagePR(ctx context.Context, n int, observedPR *github.PR, head string, target *triageTarget, closing bool) (*github.PR, error) {
	refuse := refusal("The pull request or its head changed after triage.")
	if observedPR != nil && (observedPR.Number != target.PR || observedPR.Head.SHA != target.Head) {
		return nil, refuse
	}
	if target.PR == 0 {
		return nil, nil
	}
	pr, err := s.gh.PR(ctx, target.PR)
	if github.IsNotFound(err) {
		return nil, refuse
	}
	if err != nil {
		return nil, err
	}
	if pr == nil || target.Head == "" || pr.Merged || pr.Head.SHA != target.Head ||
		(pr.State != "open" && (!closing || pr.State != "closed")) {
		return nil, refuse
	}
	if closing {
		if head != "" && head != target.Head {
			return nil, refusal("The branch points to a different head than the one shown to triage.")
		}
		if err := s.checkStackBase(ctx, n, target.PR); err != nil {
			return nil, err
		}
	}
	return pr, nil
}

func (s *Kindling) checkStackBase(ctx context.Context, n, pr int) error {
	open, err := s.gh.OpenPRs(ctx)
	if err != nil {
		return err
	}
	for _, p := range open {
		if p.Number != pr && p.Base.Ref == branchName(n) {
			return refusal(fmt.Sprintf("Open PR #%d still uses the issue's branch as its base. Restack it before continuing.", p.Number))
		}
	}
	return nil
}

func replacementScope(text string) string {
	return strings.TrimSpace(neutralise(text))
}

// holdsReplacement reports whether the issue already carries the decision's
// replacement, including the controller markers that replacementBody keeps.
// Replay and remainder delivery must accept the same form.
func holdsReplacement(issue github.Issue, decision *Attempt) bool {
	return closureScope(issue) == decision.TriageTarget.ReplacementScope &&
		replacementBody(issue, decision.Triage.ReplacementBody) == issue.Body
}

func replacementBody(issue github.Issue, text string) string {
	body := replacementScope(text)
	for _, marker := range markerRE.FindAllStringSubmatch(issue.Body, -1) {
		if marker[1] == kindOrigin || marker[1] == kindSplit || marker[1] == kindClosingPending {
			body += "\n\n" + marker[0]
		}
	}
	return body
}

// clearSplitMarker removes only the scheduling marker, after the ledger
// records completion or refusal. A repeated cleanup finds no marker.
func (s *Kindling) clearSplitMarker(ctx context.Context, n int) error {
	i, err := s.gh.Issue(ctx, n)
	if err != nil {
		return err
	}
	if i.State != "open" {
		return nil
	}
	clean := i.Body
	for _, marker := range markerRE.FindAllStringSubmatch(i.Body, -1) {
		if marker[1] == kindSplit {
			clean = strings.ReplaceAll(clean, "\n\n"+marker[0], "")
			clean = strings.ReplaceAll(clean, marker[0], "")
		}
	}
	if clean == i.Body {
		return nil
	}
	return s.gh.SetIssueBody(ctx, n, clean, i.Body)
}

func (s *Kindling) disposeTriagePR(ctx context.Context, n int, a *Attempt, explanation string) error {
	target := a.TriageTarget
	branch := branchName(n)
	v, err := s.gh.Observe(ctx, n, branch)
	if err != nil {
		return err
	}
	pr, err := s.checkTriagePR(ctx, n, v.PR, v.BranchHead, target, true)
	if err != nil {
		return err
	}
	marker, err := encodeMarker(kindPRClose, a.Started)
	if err != nil {
		return err
	}
	if err := s.recordDisplay(ctx, n, func(d *issueDocument) {
		d.editPR(target.PR, func(p *pullRequestRecords) {
			addRecord(&p.ReplanClosures, a.Started, target.PR, marker, explanation)
		})
	}); err != nil {
		return err
	}
	// A retry reads a closed PR and skips the close, even if the first
	// response was lost. Confirm closure before touching its branch.
	if pr.State == "open" {
		if err := s.gh.ClosePR(ctx, target.PR); err != nil {
			return err
		}
		pr, err = s.gh.PR(ctx, target.PR)
		if err != nil {
			return err
		}
	}
	if pr.Merged || pr.Head.SHA != target.Head {
		return refusal("The pull request merged or changed before its closure could be confirmed.")
	}
	if pr.State != "closed" {
		return fmt.Errorf("PR #%d is not yet closed", target.PR)
	}

	v, err = s.gh.Observe(ctx, n, branch)
	if err != nil {
		return err
	}
	if v.PR != nil && (v.PR.State == "open" || v.PR.Merged) {
		return refusal("An open pull request appeared on the branch before deletion.")
	}
	switch v.BranchHead {
	case "":
		return nil
	case target.Head:
		if err := s.checkStackBase(ctx, n, target.PR); err != nil {
			return err
		}
		if err := s.ws.Sync(ctx); err != nil {
			return err
		}
		// The lease binds deletion to the recorded head even if the ref
		// changes between observation and push.
		if err := s.ws.Push(ctx, s.ws.Mirror(), branch, target.Head, ""); err != nil {
			return err
		}
	default:
		return refusal("The branch changed before deletion.")
	}
	v, err = s.gh.Observe(ctx, n, branch)
	if err == nil && v.BranchHead != "" {
		err = fmt.Errorf("branch %s is not yet absent", branch)
	}
	return err
}

func areaLabels(i github.Issue) []string {
	var areas []string
	for _, label := range i.Labels {
		if strings.HasPrefix(label.Name, "area/") {
			areas = append(areas, label.Name)
		}
	}
	return areas
}

func validateCeilingChoice(o observed, a *Attempt) error {
	t, target := a.Triage, a.TriageTarget
	if target == nil || closureScope(o.issue) != target.SourceScope {
		return refusal("The source scope changed after ceiling triage.")
	}
	switch t.Action {
	case triageMaintainer, triageClose:
		if t.MovedOutcome != "" {
			return refusal("Only a ceiling split may name a moved outcome.")
		}
		return nil
	case triageSplit:
		if !target.AllowFiling || o.authorRole() != config.RoleImplementer {
			return refusal("A ceiling split has no filing allowance.")
		}
		if target.PR != 0 && t.PRDisposition != prClose || target.PR == 0 && t.PRDisposition != "" {
			return refusal("A ceiling split must close its recorded PR, if any.")
		}
		source := replacementScope(stripMarkers(o.issue.Body))
		part := replacementScope(stripMarkers(t.Body))
		remainder := replacementScope(stripMarkers(t.ReplacementBody))
		// Compare in the same publication form as the bodies. Keep the original
		// quote in the decision for the remainder planner.
		if err := issues.ValidateCeilingSplit(source, part, remainder, neutralise(t.MovedOutcome), doneWhenName); err != nil {
			return refusal(err.Error())
		}
		return nil
	default:
		return refusal("Unavailable ceiling decision: " + t.Action)
	}
}
