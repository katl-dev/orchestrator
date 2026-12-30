package control

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/tracker"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// The source changing is found when assessing and again when transferring.
const (
	sourceChanged               = filing.Refusal(issue.SourceChanged)
	sourceChangedDuringTransfer = filing.Refusal("The source issue scope changed during the transfer.")
)

func (s *Kindling) applyClosure(ctx context.Context, o Observation) error {
	decision, assessment := o.PendingClosure()
	var rejected filing.Refusal
	err := s.transferClosure(ctx, o, decision, assessment)
	if errors.As(err, &rejected) {
		doc, err := s.store.Load(o.Issue.Number)
		if err != nil {
			return err
		}
		if doc.EpicSplit.RefusedAgain(o.Issue.Number) {
			return s.appendAttempt(ctx, nil, o.Issue.Number, ledger.Attempt{
				Role: ledger.RoleKindling, Outcome: ledger.OutcomeFilingRefused, Started: time.Now(), Detail: rejected.Error(),
			})
		}
		// The same condition the assessment checks takes the same route here.
		if rejected == sourceChanged || rejected == sourceChangedDuringTransfer {
			if err := s.appendAttempt(ctx, nil, o.Issue.Number, issue.RefusedDecision(rejected.Error())); err != nil {
				return err
			}
			s.sched.Add(o.Issue.Number)
			return nil
		}
		if assessment.Purpose == ledger.PurposeCeilingClosure || decision.Purpose == ledger.PurposeCeilingTriage {
			return s.handOver(ctx, o, *decide.CeilingHold(o.Facts, rejected.Error()).Statement)
		}
		return s.handOver(ctx, o, decide.FixedStatement(ledger.CauseTriage, rejected.Error()))
	}
	return err
}

func (s *Kindling) transferClosure(ctx context.Context, o Observation, decision, assessment *ledger.Attempt) error {
	if assessment.Outcome != issue.ClosureClose {
		return filing.Refusal("The designer could not establish that the issue should close. " + assessment.Detail)
	}
	target, n := decision.TriageTarget, o.Issue.Number
	if target == nil || issue.ClosureScope(o.Issue) != target.SourceScope {
		return sourceChanged
	}
	doc, err := s.store.Load(n)
	if err != nil {
		return err
	}
	key := issue.KeyMarker(issue.KindClosure, ledger.TimeKey(decision.Started))
	k := slices.IndexFunc(doc.ClosureAssessments, func(rec issue.DisplayRecord[issue.ClosureResult]) bool {
		return rec.Display.Marker == key
	})
	if k < 0 || doc.ClosureAssessments[k].Value.Verdict != issue.ClosureClose {
		return filing.Refusal("The recorded closure account is missing or does not match the ledger.")
	}
	r := doc.ClosureAssessments[k].Value
	if assessment.Purpose == ledger.PurposeCeilingClosure && (assessment.TriageTarget == nil || !assessment.TriageTarget.AllowFiling) && len(r.Drafts) > 0 {
		return filing.Refusal("The ceiling closure cannot file drafts at the filing bound.")
	}
	if problem := answers.ValidateClosure(r, o.Issue); problem != "" {
		return filing.Refusal(problem)
	}
	if _, err := s.checkTriagePR(ctx, n, o.PR, o.BranchHead, target, true); err != nil {
		return err
	}
	destinations, err := s.closureDestinations(ctx, r.Replacements)
	if err != nil {
		return err
	}
	deps, err := s.readDirectDependencies(ctx, n)
	if err != nil {
		return err
	}

	// Keep the source scheduled if a later pass must finish after the PR
	// closes. The marker contributes no authority and does not change scope.
	marker, err := issue.EncodeMarker(issue.KindClosingPending, decision.Started)
	if err != nil {
		return err
	}
	prepare := func() error {
		if target.PR != 0 && !strings.Contains(o.Issue.Body, marker) {
			marked := o.Issue.Body + "\n\n" + marker
			if len(marked) > issue.MaxCommentBody {
				return filing.Refusal("There is no room in the source issue for the pending closure marker.")
			}
			if err := s.replaceIssueBody(ctx, o.Issue, marked); err != nil {
				return err
			}
		}
		for k, move := range r.Replacements {
			i := destinations[k]
			if err := s.replaceIssueBody(ctx, i, issue.ReplacementBody(i, move.Body)); err != nil {
				return err
			}
		}
		return nil
	}
	drafts := slices.Clone(r.Drafts)
	for k := range drafts {
		drafts[k].Distinct = true
		drafts[k].Generation = o.Generation + 1
		drafts[k].OriginKey = issue.ClosureDraftKey(decision.Started, drafts[k].Key)
	}
	var verified []github.Issue
	verify := func(filed []filing.Standing) error {
		for _, f := range filed {
			destinations = append(destinations, f.Issue)
		}
		if err := s.transferClosureLinks(ctx, deps, destinations); err != nil {
			return err
		}
		if target.PR != 0 {
			explanation := fmt.Sprintf("**Closed as obsolete.**\n\n%s\n\nSee the closure assessment on issue #%d.", issue.Neutralise(assessment.Detail), n)
			if err := s.disposeTriagePR(ctx, n, decision, explanation); err != nil {
				return err
			}
		}

		// Recheck the bodies, filed destinations and live waits after PR
		// disposal. Transfers stay visible if a changed endpoint needs repair.
		verified, err = s.closureDestinations(ctx, r.Replacements)
		if err != nil {
			return err
		}
		for k, move := range r.Replacements {
			if i := verified[k]; i.Body != issue.ReplacementBody(i, move.Body) {
				return filing.Refusal(fmt.Sprintf("The replacement for #%d is no longer visible.", i.Number))
			}
		}
		for _, f := range filed {
			i, problem, err := s.filer.OpenIssue(ctx, f.Issue.Number)
			if err != nil {
				return err
			}
			if problem != "" || i.ID != f.Issue.ID {
				return filing.Refusal(fmt.Sprintf("The filed destination #%d is no longer open.", f.Issue.Number))
			}
			verified = append(verified, i)
		}
		deps, err = s.readDirectDependencies(ctx, n)
		if err != nil {
			return err
		}
		if err := s.transferClosureLinks(ctx, deps, verified); err != nil {
			return err
		}

		return nil
	}
	filed, err := s.filer.File(ctx, n, n, fmt.Sprintf("_Opened by kindling to carry work from #%d._", n), drafts, filing.Hooks{
		Before: prepare, Verify: verify, Destinations: destinations,
	})
	if err != nil {
		return err
	}

	return s.finishClosure(ctx, n, decision, r, verified, filed)
}

func (s *Kindling) closureDestinations(ctx context.Context, moves []issue.ClosureReplacement) ([]github.Issue, error) {
	var destinations []github.Issue
	for _, move := range moves {
		i, problem, err := s.filer.OpenIssue(ctx, move.Issue)
		if err != nil {
			return nil, err
		}
		if problem != "" {
			return nil, filing.Refusal(problem)
		}
		i.Parent = s.gh.ParentOf(i)
		visible, admitted := s.facts.Render(i.User.Login, i.Body)
		if !admitted {
			return nil, filing.Refusal(fmt.Sprintf("The body of #%d is withheld, so its requirements cannot be preserved.", i.Number))
		}
		body := issue.ReplacementBody(i, move.Body)
		if len(body) > issue.MaxCommentBody {
			return nil, filing.Refusal(fmt.Sprintf("The replacement for #%d exceeds GitHub's body limit.", i.Number))
		}
		if i.Body != body && tracker.BodyRevision(visible) != move.Revision {
			return nil, filing.Refusal(fmt.Sprintf("The body of #%d changed after the designer read it. Its edit has been preserved.", i.Number))
		}
		destinations = append(destinations, i)
	}
	return destinations, nil
}

func (s *Kindling) replaceIssueBody(ctx context.Context, i github.Issue, body string) error {
	err := s.gh.SetIssueBody(ctx, i.Number, body, i.Body)
	if errors.Is(err, github.ErrIssueBodyChanged) {
		return filing.Refusal(fmt.Sprintf("Issue #%d changed before Kindling could rewrite its body.", i.Number))
	}
	return err
}

type directDependencies struct {
	blockers, dependants []github.Issue
}

func (s *Kindling) readDirectDependencies(ctx context.Context, n int) (directDependencies, error) {
	var deps directDependencies
	var err error
	if deps.blockers, err = s.gh.BlockedBy(ctx, n); err != nil {
		return deps, err
	}
	deps.dependants, err = s.gh.Blocking(ctx, n)
	return deps, err
}

func (s *Kindling) transferClosureLinks(ctx context.Context, deps directDependencies, destinations []github.Issue) error {
	var links []filing.Link
	for _, d := range destinations {
		for _, b := range deps.blockers {
			links = append(links, filing.Link{Waiting: d, Blocker: b})
		}
		for _, w := range deps.dependants {
			links = append(links, filing.Link{Waiting: w, Blocker: d})
		}
	}
	for _, l := range links {
		if l.Waiting.State != "open" || l.Blocker.State != "open" || l.Waiting.ID == l.Blocker.ID {
			continue
		}
		for _, i := range []github.Issue{l.Waiting, l.Blocker} {
			if !strings.EqualFold(s.gh.RepositoryOf(i), s.gh.Repo) {
				return filing.Refusal(fmt.Sprintf("Cannot safely transfer an edge involving %s#%d.", s.gh.RepositoryOf(i), i.Number))
			}
		}
	}
	return s.filer.ApplyLinks(ctx, links)
}

func (s *Kindling) finishClosure(ctx context.Context, n int, decision *ledger.Attempt, r issue.ClosureResult, destinations []github.Issue, filed []filing.Standing) error {
	target := decision.TriageTarget
	var moved []int
	for _, i := range destinations {
		moved = append(moved, i.Number)
	}
	slices.Sort(moved)
	closing := issue.Closing{Moved: slices.Compact(moved)}
	var b strings.Builder
	b.WriteString("**Closing as not planned.**\n\n" + issue.Neutralise(r.Reason))
	if target.PR != 0 {
		fmt.Fprintf(&b, "\n\nClosed PR #%d without merging. Its work remains available through the pull-request ref.", target.PR)
	}
	draftNumbers := map[string]int{}
	for k, d := range r.Drafts {
		draftNumbers[d.Key] = filed[k].Issue.Number
	}
	for _, row := range r.Account {
		fmt.Fprintf(&b, "\n\n- %s — %s", ledger.OneLine(issue.Neutralise(row.Quote), issue.MaxCommentBody), row.Disposition)
		if row.Issue > 0 {
			fmt.Fprintf(&b, " into #%d", row.Issue)
		}
		if row.Draft != "" {
			fmt.Fprintf(&b, " filed as #%d", draftNumbers[row.Draft])
		}
		if row.Evidence != "" {
			fmt.Fprintf(&b, ". %s", issue.Neutralise(row.Evidence))
		}
	}
	if open, err := s.closureSourceOpen(ctx, n, target); err != nil || !open {
		return err
	}

	// The keyed comment and a fresh issue read settle a replay. The close
	// request is the last write after the account and its transfers are visible.
	if err := s.publisher.Closing(ctx, n, b.String(), &closing, &ledger.Completion{Decision: decision.Started}); err != nil {
		return err
	}
	if open, err := s.closureSourceOpen(ctx, n, target); err != nil || !open {
		return err
	}
	if err := s.gh.CloseObsoleteIssue(ctx, n); err != nil {
		return err
	}
	current, err := s.gh.Issue(ctx, n)
	if err != nil {
		return err
	}
	if current.State != "closed" || current.StateReason != "not_planned" {
		return fmt.Errorf("issue #%d is not yet closed as not planned", n)
	}
	return s.publisher.Completed(n)
}

func (s *Kindling) closureSourceOpen(ctx context.Context, n int, target *ledger.TriageTarget) (bool, error) {
	i, err := s.gh.Issue(ctx, n)
	if err != nil || i.State != "open" {
		return false, err
	}
	pr, err := s.gh.PRForBranch(ctx, issue.BranchName(n))
	if err != nil || issue.Held(i, pr) {
		return false, err
	}
	i.Parent = s.gh.ParentOf(i)
	if issue.ClosureScope(i) != target.SourceScope {
		return false, sourceChangedDuringTransfer
	}
	return true, nil
}
