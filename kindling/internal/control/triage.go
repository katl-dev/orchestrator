package control

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// unblock carries out an unblock decision or links a stop's named prerequisites.
// Each write looks for its earlier effect first. The terminal ledger entry
// records completion after the requested changes succeed.
func (s *Kindling) unblock(ctx context.Context, o observed, limits config.Limits) error {
	o.Ledger = o.Ledger.WithoutSpentDiagnosis()
	n, last := o.Issue.Number, o.Ledger.Last()
	stop := o.prerequisiteToLink(limits)
	if pending := o.Ledger.PendingCeilingSplit(); pending != nil {
		last, stop = pending, nil
	}
	ceilingFault := last != nil && last.Role == config.RoleDiagnoser && last.Purpose == ledger.PurposeCeilingDiagnosis && last.CeilingDiagnosis != nil
	var t ledger.Triage
	if stop != nil {
		t = ledger.Triage{Action: ledger.TriageExisting, BlockedBy: stop.Need.NamedIssues(n), Reason: stop.Need.Summary}
	} else {
		t = *last.Triage
	}
	refuse := func(problem string) error {
		// Once the refusal is recorded, the next pass retries cleanup and
		// derives the fallback without retrying the same links.
		if err := s.appendAttempt(ctx, nil, n, issue.RefusedDecision(problem)); err != nil {
			return err
		}
		if err := s.clearSplitMarker(ctx, n); err != nil {
			return err
		}
		s.sched.Add(n)
		return nil
	}

	if t.Replans() {
		if err := s.checkReplanTarget(ctx, o, last); err != nil {
			var rejected filing.Refusal
			if errors.As(err, &rejected) {
				return refuse(rejected.Error())
			}
			return err
		}
	}

	var blockers []int
	var splitPart int
	var released []github.Issue
	if t.Action == ledger.TriageSplit || t.Action == ledger.TriageExisting {
		var err error
		if released, err = s.releasable(ctx, o.Issue, t.ReleaseDependants); err != nil {
			return err
		}
	}
	switch t.Action {
	case ledger.TriageRetry, ledger.TriageChange, ledger.TriageRedo:
	case ledger.TriageExisting:
		named := t.ExistingBlockers()
		if len(named) == 0 {
			return refuse("The decision did not name any existing blockers.")
		}
		var links []filing.Link
		for _, number := range named {
			if number == n || number <= 0 {
				return refuse(fmt.Sprintf("The decision named issue %d as a blocker, which cannot block this one.", number))
			}
			b, problem, err := s.filer.OpenIssue(ctx, number)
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
			links = append(links, filing.Link{Waiting: o.Issue, Blocker: b})
		}
		if len(links) == 0 && (!ceilingFault || len(blockers) == 0) {
			return refuse(fmt.Sprintf("None of the named prerequisites (%s) is open.", issue.NumberList(named)))
		}
		// Released first, since a stale wait on this issue can be what makes a
		// new blocker close a cycle. What these issues needed has merged, so the
		// release stands even when a blocker below is refused.
		if err := s.releaseDependants(ctx, o.Issue, released); err != nil {
			return err
		}
		if err := s.filer.AddLinks(ctx, links, nil); err != nil {
			var rejected filing.Refusal
			if errors.As(err, &rejected) {
				return refuse(rejected.Error())
			}
			return err
		}
	case ledger.TriageTask, ledger.TriageDesign, ledger.TriageSplit:
		if strings.TrimSpace(t.Title) == "" || strings.TrimSpace(t.Body) == "" {
			return refuse("The decision asked for an issue without a title and a body.")
		}
		// The operation links the issue that stands for the draft, reads the link
		// back, and finds an earlier filing of this triage by its key.
		areas := areaLabels(o.Issue)
		kind := t.Action
		var markSplit func() error
		if kind == ledger.TriageSplit {
			kind = issue.DraftTask
			marker, err := issue.EncodeMarker(issue.KindSplit, last.Started)
			if err != nil {
				return err
			}
			// Validate the body before registering a filing that has no
			// effects to recover. The marker write itself stays under the
			// registration and a retry finds it on the source.
			if !strings.Contains(o.Issue.Body, marker) {
				marked := o.Issue
				marked.Body += "\n\n" + marker
				if len(marked.Body) > issue.MaxCommentBody || len(issue.ReplacementBody(marked, t.ReplacementBody)) > issue.MaxCommentBody {
					return refuse("There is no room to record the pending split in the source issue body.")
				}
				markSplit = func() error {
					if err := s.replaceIssueBody(ctx, o.Issue, marked.Body); err != nil {
						return err
					}
					o.Issue = marked
					return nil
				}
			}
		}
		blocks := []int{n}
		for _, d := range released {
			blocks = append(blocks, d.Number)
		}
		filed, err := s.filer.File(ctx, n, n, fmt.Sprintf("_Opened by kindling to unblock #%d._", n), []issue.Draft{{
			Key: issue.Origin{Started: last.Started}.DraftKey(), Title: ledger.OneLine(t.Title, 200), Body: t.Body,
			Kind: kind, Areas: areas, BlockedBy: t.BlockedBy, Blocks: blocks, Defect: t.Defect, Distinct: t.Action == ledger.TriageSplit,
			KindlingChange: t.KindlingChange, Generation: o.Generation + 1,
		}}, filing.Hooks{Before: markSplit})
		var refused filing.Refusal
		if errors.As(err, &refused) {
			return refuse(refused.Error())
		} else if err != nil {
			return err
		}
		b := filed[0].Issue
		if t.Action == ledger.TriageSplit {
			splitPart = b.Number
		}
		if b.State != "open" && t.Action != ledger.TriageSplit && (!ceilingFault || b.StateReason != "completed") {
			return refuse(fmt.Sprintf("The decision asked for an issue that repeats #%d, which is closed, so it unblocks nothing.", b.Number))
		}
		if b.State == "open" || ceilingFault {
			blockers = []int{b.Number}
		}
		// Filing read back each dependant's link to the part, so none is free to
		// start between the two writes.
		if err := s.releaseDependants(ctx, o.Issue, released); err != nil {
			return err
		}
	default:
		return refuse("The decision returned the unknown action " + t.Action + ".")
	}

	text := "**Unblocked: retrying.**\n\n" + issue.Neutralise(t.Reason)
	if len(blockers) > 0 {
		text = fmt.Sprintf("**Blocked by %s.** Kindling continues once all blockers close.\n\n%s", issue.NumberList(blockers), issue.Neutralise(t.Reason))
	}
	if t.Replans() {
		body := issue.ReplacementBody(o.Issue, t.ReplacementBody)
		// Check the live body even on a replay that observed the replacement.
		if err := s.replaceIssueBody(ctx, o.Issue, body); err != nil {
			var rejected filing.Refusal
			if errors.As(err, &rejected) {
				return refuse(rejected.Error())
			}
			return err
		}
		if t.PRDisposition == ledger.PrClose {
			if err := s.disposeTriagePR(ctx, n, last, "**Closed for replanning.**\n\n"+issue.Neutralise(t.Reason)); err != nil {
				var rejected filing.Refusal
				if errors.As(err, &rejected) {
					return refuse(rejected.Error())
				}
				return err
			}
		}
		if last.Purpose == ledger.PurposeCeilingTriage || t.Action == ledger.TriageRedo || t.Action == ledger.TriageSplit || t.PRDisposition == ledger.PrClose {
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
			text = "**Replanning.**\n\n" + issue.Neutralise(t.Reason)
		}
	}
	if len(released) > 0 {
		var numbers []int
		for _, d := range released {
			numbers = append(numbers, d.Number)
		}
		text += fmt.Sprintf("\n\nNo longer waiting on this issue: %s.", issue.NumberList(numbers))
	}
	if ceilingFault {
		text += "\n\nAffected attempts, with their recorded charges:"
		for _, a := range o.Ledger.SinceRelease() {
			if slices.ContainsFunc(last.CeilingDiagnosis.Affected, a.Started.Equal) {
				text += fmt.Sprintf("\n- %s %s: $%.4f", a.Role, a.Started.Format(time.RFC3339Nano), a.Cost)
			}
		}
		text += fmt.Sprintf("\n\nAll recorded spend ($%.2f) remains charged to this issue.", o.Spend.Total)
	}
	if err := s.stateBlocked(ctx, n, text); err != nil {
		return err
	}
	detail := t.Reason
	if len(blockers) > 0 {
		detail = fmt.Sprintf("blocked by %s: %s", issue.NumberList(blockers), t.Reason)
	}
	s.log.Info("unblocking", "issue", n, "action", t.Action, "reason", detail)
	completed := ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Detail: detail, Started: time.Now()}
	if ceilingFault {
		completed.CeilingDiagnosis = last.CeilingDiagnosis
	}
	if stop != nil {
		completed.Outcome = ledger.OutcomeLinked
	}
	if t.Replans() {
		completed.Outcome = ledger.OutcomeReplanned
		if last.Purpose == ledger.PurposeCeilingTriage {
			completed.Purpose = ledger.PurposeCeilingTriage
		}
		completed.Replan = &ledger.ReplanCompletion{TriageStarted: last.Started, Blockers: blockers, SplitPart: splitPart}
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
	dependants, err := s.gh.OpenDependants(ctx, source.Number)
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
		doc, err := s.store.Load(d.Number)
		if err != nil {
			return err
		}
		waits := func(a *ledger.Attempt) bool {
			return a != nil && slices.Contains(a.RecordedBlockers(), source.Number) && !slices.Contains(a.ReleasedBlockers, source.Number)
		}
		if waits(doc.Ledger.LastGrant()) {
			if err := s.store.Edit(d.Number, func(doc *issue.Document) {
				if grant := doc.Ledger.LastGrant(); waits(grant) {
					grant.ReleasedBlockers = append(grant.ReleasedBlockers, source.Number)
				}
			}); err != nil {
				return err
			}
		}
		if err := s.filer.RemoveLink(ctx, filing.Link{Waiting: d, Blocker: source}); err != nil {
			return err
		}
		s.log.Info("released dependant", "issue", d.Number, "from", source.Number)
	}
	return nil
}

// checkReplanTarget validates the model fields and the controller's recorded
// evidence before the decision can write issue scope or update a pull request.
func (s *Kindling) checkReplanTarget(ctx context.Context, o observed, a *ledger.Attempt) error {
	t, target := a.Triage, a.TriageTarget
	if o.AuthorRole() != config.RoleImplementer || target == nil {
		return filing.Refusal("Only an implementer issue can be replanned from recorded evidence.")
	}
	if a.Purpose == ledger.PurposeCeilingTriage {
		if issue.ClosureScope(o.Issue) == target.SourceScope {
			if problem := answers.ValidateCeilingChoice(o.Snapshot, a); problem != "" {
				return filing.Refusal(problem)
			}
		} else if !holdsReplacement(o.Issue, a) {
			return filing.Refusal("The source scope changed after ceiling triage.")
		}
	}
	if strings.TrimSpace(t.Reason) == "" || strings.TrimSpace(t.Guidance) == "" || issue.ReplacementScope(t.ReplacementBody) == "" {
		return filing.Refusal("Replanning requires a reason, guidance and a complete replacement issue body.")
	}
	if t.Action == ledger.TriageChange && (!o.ReadablePlan() || target.PlanStarted.IsZero() || !target.PlanStarted.Equal(o.Plan.Started)) {
		return filing.Refusal("The plan to revise is no longer in force or is unreadable.")
	}
	if len(issue.ReplacementBody(o.Issue, t.ReplacementBody)) > issue.MaxCommentBody {
		return filing.Refusal("The replacement issue body exceeds GitHub's body limit.")
	}
	if t.Action == ledger.TriageSplit && (strings.TrimSpace(t.Title) == "" || strings.TrimSpace(t.Body) == "" ||
		!slices.Contains([]string{issue.DefectNone, issue.DefectMerged, issue.DefectFailsCheck}, t.Defect)) {
		return filing.Refusal("A split requires a first part with a title, body and defect classification.")
	}
	if t.Action == ledger.TriageSplit && !issue.HasDoneWhen(t.Body) {
		return filing.Refusal("The first part of a split must state a Done when on a line that begins `" + issue.DoneWhenHeading + "`.")
	}

	if target.PR == 0 {
		if t.PRDisposition != "" || o.PR != nil {
			return filing.Refusal("Replanning without an open pull request requires an empty disposition and no replacement pull request.")
		}
		return nil
	}
	if (t.PRDisposition != ledger.PrKeep && t.PRDisposition != ledger.PrClose) || target.Head == "" {
		return filing.Refusal("An open pull request requires a keep or close disposition and a recorded head.")
	}
	_, err := s.checkTriagePR(ctx, o.Issue.Number, o.PR, o.BranchHead, target, t.PRDisposition == ledger.PrClose)
	return err
}

func (s *Kindling) checkTriagePR(ctx context.Context, n int, observedPR *github.PR, head string, target *ledger.TriageTarget, closing bool) (*github.PR, error) {
	refuse := filing.Refusal("The pull request or its head changed after triage.")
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
			return nil, filing.Refusal("The branch points to a different head than the one shown to triage.")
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
		if p.Number != pr && p.Base.Ref == issue.BranchName(n) {
			return filing.Refusal(fmt.Sprintf("Open PR #%d still uses the issue's branch as its base. Restack it before continuing.", p.Number))
		}
	}
	return nil
}

// holdsReplacement reports whether the issue already carries the decision's
// replacement, including the controller markers that replacementBody keeps.
// Replay and remainder delivery must accept the same form.
func holdsReplacement(ghIssue github.Issue, decision *ledger.Attempt) bool {
	return issue.ClosureScope(ghIssue) == decision.TriageTarget.ReplacementScope &&
		issue.ReplacementBody(ghIssue, decision.Triage.ReplacementBody) == ghIssue.Body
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
	for _, marker := range issue.MarkerRE.FindAllStringSubmatch(i.Body, -1) {
		if marker[1] == issue.KindSplit {
			clean = strings.ReplaceAll(clean, "\n\n"+marker[0], "")
			clean = strings.ReplaceAll(clean, marker[0], "")
		}
	}
	if clean == i.Body {
		return nil
	}
	return s.gh.SetIssueBody(ctx, n, clean, i.Body)
}

func (s *Kindling) disposeTriagePR(ctx context.Context, n int, a *ledger.Attempt, explanation string) error {
	target := a.TriageTarget
	branch := issue.BranchName(n)
	v, err := s.gh.Observe(ctx, n, branch)
	if err != nil {
		return err
	}
	pr, err := s.checkTriagePR(ctx, n, v.PR, v.BranchHead, target, true)
	if err != nil {
		return err
	}
	marker, err := issue.EncodeMarker(issue.KindPRClose, a.Started)
	if err != nil {
		return err
	}
	if err := s.recordDisplay(ctx, n, func(d *issue.Document) {
		d.EditPR(target.PR, func(p *issue.PullRequestRecords) {
			issue.AddRecord(&p.ReplanClosures, a.Started, target.PR, marker, explanation)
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
		return filing.Refusal("The pull request merged or changed before its closure could be confirmed.")
	}
	if pr.State != "closed" {
		return fmt.Errorf("PR #%d is not yet closed", target.PR)
	}

	v, err = s.gh.Observe(ctx, n, branch)
	if err != nil {
		return err
	}
	if v.PR != nil && (v.PR.State == "open" || v.PR.Merged) {
		return filing.Refusal("An open pull request appeared on the branch before deletion.")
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
		return filing.Refusal("The branch changed before deletion.")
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
