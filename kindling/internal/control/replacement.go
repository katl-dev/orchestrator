package control

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func (s *Kindling) applyReplacement(ctx context.Context, o observe.Observation) error {
	n := o.Issue.Number
	doc, err := s.store.Load(n)
	if err != nil {
		return err
	}
	batch := doc.ReplacementBatch
	decision := doc.Ledger.PendingReviewedReplacement()
	if batch.Pending() {
		decision = doc.Ledger.ReviewedReplacementAt(batch.Grant)
	}
	err = s.replaceReviewedDelivery(ctx, o, batch, decision)
	if github.IsRefused(err) {
		err = filing.Refusal(err.Error())
	}
	var refused filing.Refusal
	switch {
	case errors.Is(err, filing.ErrReplacementHeld), errors.Is(err, filing.ErrSplitPending):
		return nil
	case errors.As(err, &refused):
		current, loadErr := s.store.Load(n)
		if loadErr != nil {
			return loadErr
		}
		if !current.ReplacementBatch.Pending() {
			if err := s.publisher.Append(ctx, n, issue.RefusedDecision(refused.Error())); err != nil {
				return err
			}
			s.sched.Add(n)
			return nil
		}
		if !current.ReplacementBatch.DisposalStarted {
			if err := s.store.CancelUnstartedReplacement(n, current.ReplacementBatch.Grant, refused.Error()); err != nil {
				return err
			}
			s.sched.Add(n)
			return nil
		}
		b := current.ReplacementBatch
		progress := fmt.Sprintf("Verified part numbers %v. Recorded incoming edges %d and outgoing edges %d.",
			b.Verified, countVerifiedEdges(b.Graph.Blockers), countVerifiedEdges(b.Graph.Dependants))
		hold := decide.CeilingHold(o.Facts, "The replacement is still fenced. "+refused.Error()+" "+progress)
		hold.Statement.Do = "Check the recorded parts and dependency links, repair the conflict and remove the Action needed labels to resume the saved transfer."
		if decision != nil && decision.TriageTarget != nil {
			pr, err := s.gh.PR(ctx, decision.TriageTarget.PR)
			if err != nil && !github.IsNotFound(err) {
				return err
			}
			o.PR = pr
		}
		return s.handOver(ctx, o, *hold.Statement)
	default:
		return err
	}
}

func countVerifiedEdges(edges []issue.ReplacementEdge) int {
	count := 0
	for _, e := range edges {
		if e.Verified {
			count++
		}
	}
	return count
}

func (s *Kindling) replaceReviewedDelivery(ctx context.Context, o observe.Observation, batch *issue.ReplacementBatch, decision *ledger.Attempt) error {
	if decision == nil || decision.TriageTarget == nil || decision.TriageTarget.ReviewReplacement == nil {
		return filing.Refusal("The saved replacement is missing its original grant and offer.")
	}
	n, target := o.Issue.Number, decision.TriageTarget
	drafts, err := answers.ReviewedReplacement(o.Snapshot, decision)
	if err != nil {
		return filing.Refusal(err.Error())
	}
	current, pr, err := s.replacementTarget(ctx, n, decision, batch)
	if err != nil {
		return err
	}
	if pr.Merged {
		// Merge won before disposal. Only a reservation with no outside
		// effects can be retired so normal merge filing resumes.
		return s.supersedeReplacement(n, batch)
	}
	if !batch.Pending() {
		if current.State != "open" || pr.State != "open" ||
			!o.MatchesDiagnosisScope(ledger.CeilingDiagnosis{Scope: &ledger.ScopeEvidence{Source: target.ReviewReplacement.Source}}) {
			return filing.Refusal("The reviewed delivery or the plan it implements changed before replacement.")
		}
		deps, err := s.readReplacementDependencies(ctx, current, issue.ReplacementGraph{})
		if err != nil {
			return err
		}
		if err := s.filer.CheckReplacementTransfers(ctx, current, deps.blockers, deps.dependants); err != nil {
			return err
		}
		err = s.filer.ReserveReplacement(ctx, filing.Replacement{
			Grant:          decision.Started,
			Action:         issues.FileReviewedReplacementPart,
			Allowance:      target.ReviewReplacement.Allowance,
			Source:         current,
			PR:             pr,
			Parts:          drafts,
			Graph:          deps.graph,
			WorkflowLabels: s.config().Issues.UserFacing,
		})
		if err != nil {
			return err
		}
		doc, err := s.store.Load(n)
		if err != nil {
			return err
		}
		batch = doc.ReplacementBatch
	}

	dispose := func() error {
		current, pr, err := s.replacementTarget(ctx, n, decision, batch)
		if err != nil {
			return err
		}
		if pr.Merged {
			if err := s.supersedeReplacement(n, batch); err != nil {
				return err
			}
			return issue.ErrDiagnosisReobserve
		}
		if batch.Disposed {
			return nil
		}
		if !batch.DisposalStarted {
			deps, err := s.readReplacementDependencies(ctx, current, batch.Graph)
			if err != nil {
				return err
			}
			if err := s.filer.CheckReplacementTransfers(ctx, current, deps.blockers, deps.dependants); err != nil {
				return err
			}
			batch.Graph = deps.graph
			if err := s.store.Edit(n, func(d *issue.Document) { d.ReplacementBatch.Graph = deps.graph }); err != nil {
				return err
			}
			if err := s.store.Edit(n, func(d *issue.Document) { d.ReplacementBatch.DisposalStarted = true }); err != nil {
				return err
			}
			batch.DisposalStarted = true
		}
		explanation := fmt.Sprintf("**Closed for reviewed replacement.**\n\n%s\n\nSee the replacement of issue #%d.", issue.Neutralise(decision.Triage.Reason), n)
		if err := s.unblocker.PullRequests.Dispose(ctx, n, decision, explanation); err != nil {
			return err
		}
		// Drop removes local work by issue identity. A repeat finds no work.
		if err := s.ws.Drop(ctx, n); err != nil {
			return err
		}
		batch.Disposed = true
		return s.store.Edit(n, func(d *issue.Document) { d.ReplacementBatch.Disposed = true })
	}
	verify := func(parts []filing.Standing) error {
		next, _, err := s.replacementTarget(ctx, n, decision, batch)
		if err != nil {
			return err
		}
		return s.transferReplacementDependencies(ctx, next, batch, parts)
	}
	parts, err := s.filer.FileReplacement(ctx, n, decision.Started, filing.Hooks{Before: dispose, Verify: verify})
	if errors.Is(err, issue.ErrDiagnosisReobserve) {
		return nil
	}
	if err != nil {
		return err
	}
	// FileReplacement's closed-source path verifies the filing payload but
	// cannot assume that an earlier dependency transfer is still visible.
	if err := verify(parts); err != nil {
		return err
	}
	if err := s.confirmReplacementClosure(ctx, decision, batch, parts, verify, n); err != nil {
		return err
	}
	if err := s.filer.FinishReplacement(ctx, n, decision.Started); err != nil {
		return err
	}
	s.sched.Add(n)
	s.unblocker.Refresh(ctx)
	return nil
}

func (s *Kindling) supersedeReplacement(n int, batch *issue.ReplacementBatch) error {
	if batch.Pending() {
		if err := s.store.CancelUnstartedReplacement(n, batch.Grant, "The pull request merged before replacement disposal."); err != nil {
			return err
		}
	}
	s.sched.Add(n)
	return nil
}

func (s *Kindling) replacementTarget(ctx context.Context, n int, a *ledger.Attempt, batch *issue.ReplacementBatch) (github.Issue, *github.PR, error) {
	v, err := s.gh.Observe(ctx, n, issue.BranchName(n))
	if err != nil {
		return v.Issue, nil, err
	}
	target := a.TriageTarget
	if !s.works.Selects(v.Issue) || s.reader.AuthorRole(v.Issue) != config.RoleImplementer ||
		issue.ClosureScope(v.Issue) != target.SourceScope ||
		batch.Pending() && v.Issue.MilestoneNumber() != batch.Milestone {
		return v.Issue, nil, filing.Refusal("The replacement issue changed scope, placement or admission.")
	}
	if issue.Held(v.Issue, v.PR) {
		return v.Issue, nil, filing.ErrReplacementHeld
	}
	if v.PR != nil && v.PR.Number == target.PR && v.PR.Merged && (!batch.Pending() || !batch.DisposalStarted) {
		return v.Issue, v.PR, nil
	}
	if v.Issue.State != "open" && (!batch.Pending() || v.Issue.StateReason != "not_planned" || !batch.CloseReady) {
		return v.Issue, nil, filing.Refusal("The replacement source closed before the transfer was verified.")
	}
	pr, err := s.unblocker.PullRequests.Check(ctx, n, v.PR, v.BranchHead, target, true)
	if err != nil {
		return v.Issue, nil, err
	}
	if pr.State == "closed" && (!batch.Pending() || !batch.DisposalStarted) ||
		batch.Pending() && batch.Disposed && (pr.State != "closed" || v.BranchHead != "") {
		return v.Issue, nil, filing.Refusal("The recorded pull request, its base or its branch changed after the review.")
	}
	if issue.Held(v.Issue, pr) {
		return v.Issue, nil, filing.ErrReplacementHeld
	}
	if pr.State == "open" {
		queue, err := s.gh.MergeQueue(ctx, s.id.defaultBranch, pr.Number)
		if err != nil {
			return v.Issue, nil, err
		}
		if queue.Queued {
			return v.Issue, nil, filing.ErrReplacementHeld
		}
	}
	return v.Issue, pr, nil
}

func (s *Kindling) confirmReplacementClosure(ctx context.Context, decision *ledger.Attempt, batch *issue.ReplacementBatch, parts []filing.Standing, verify func([]filing.Standing) error, n int) error {
	var ordered []int
	var text strings.Builder
	text.WriteString("**Closing as not planned after reviewed replacement.**\n\n")
	text.WriteString(issue.Neutralise(decision.Triage.Reason))
	fmt.Fprintf(&text, "\n\nClosed PR #%d without merging. Its work remains available through the pull-request ref.", decision.TriageTarget.PR)
	for i, st := range parts {
		ordered = append(ordered, st.Issue.Number)
		fmt.Fprintf(&text, "\n\n%d. #%d — %s", i+1, st.Issue.Number, issue.Neutralise(decision.Triage.Parts[i].Outcome))
	}
	key := ledger.Completion{Decision: decision.Started}
	if err := s.publisher.Closing(ctx, n, text.String(), &issue.Closing{Moved: ordered}, &key); err != nil {
		return err
	}
	// Resume confirms the same keyed account and saved transfer even when a
	// previous close response was lost. The close reason is checked before
	// releasing the filing fence.
	if err := verify(parts); err != nil {
		return err
	}
	current, _, err := s.replacementTarget(ctx, n, decision, batch)
	if err != nil {
		return err
	}
	if current.State == "open" {
		if !batch.CloseReady {
			if err := s.store.Edit(n, func(d *issue.Document) { d.ReplacementBatch.CloseReady = true }); err != nil {
				return err
			}
		}
		if err := s.gh.CloseObsoleteIssue(ctx, n); err != nil {
			return err
		}
	}
	current, err = s.gh.Issue(ctx, n)
	if err != nil {
		return err
	}
	if current.State != "closed" || current.StateReason != "not_planned" {
		return fmt.Errorf("the not planned close of replacement source #%d is not yet confirmed", n)
	}
	return s.publisher.Completed(n)
}

type replacementDependencies struct {
	graph                issue.ReplacementGraph
	blockers, dependants []github.Issue
}

func (s *Kindling) readReplacementDependencies(ctx context.Context, source github.Issue, graph issue.ReplacementGraph) (replacementDependencies, error) {
	blockers, dependants, err := s.closer.DirectDependencies(ctx, source.Number)
	if err != nil {
		return replacementDependencies{}, err
	}
	doc, err := s.store.Load(source.Number)
	if err != nil {
		return replacementDependencies{}, err
	}
	for _, n := range doc.Ledger.RecordedPrerequisites() {
		// The source may have received an ordinary prerequisite before the
		// restricted decision. Its ledger need survives a lagging link read.
		if !slices.ContainsFunc(blockers, func(b github.Issue) bool { return b.Number == n }) {
			b, err := s.gh.Issue(ctx, n)
			if err != nil {
				return replacementDependencies{}, err
			}
			blockers = append(blockers, b)
		}
	}
	var strict []int
	for _, w := range doc.Ledger.DeliveryWaits {
		b, err := s.filer.DeliveryBlocker(ctx, w)
		if err != nil {
			return replacementDependencies{}, err
		}
		if b.Number != 0 {
			if w.CompletedOnly {
				strict = append(strict, b.Number)
			}
			if !slices.ContainsFunc(blockers, func(existing github.Issue) bool { return existing.ID == b.ID }) {
				blockers = append(blockers, b)
			}
		}
	}
	held, err := s.store.RecordedDependants(ctx, source.Number)
	if err != nil {
		return replacementDependencies{}, err
	}
	for _, n := range held {
		if !slices.ContainsFunc(dependants, func(i github.Issue) bool { return i.Number == n }) {
			i, err := s.gh.Issue(ctx, n)
			if err != nil {
				return replacementDependencies{}, err
			}
			dependants = append(dependants, i)
		}
	}
	prs, err := s.openPRsByIssue(ctx)
	if err != nil {
		return replacementDependencies{}, err
	}
	graph.Blockers, blockers, err = s.replacementEdges(ctx, graph.Blockers, blockers, prs, false)
	if err != nil {
		return replacementDependencies{}, err
	}
	for i := range graph.Blockers {
		e := &graph.Blockers[i]
		e.CompletedOnly = e.CompletedOnly || slices.Contains(strict, e.Number)
	}
	graph.Dependants, dependants, err = s.replacementEdges(ctx, graph.Dependants, dependants, prs, true)
	return replacementDependencies{graph, blockers, dependants}, err
}

func (s *Kindling) replacementEdges(ctx context.Context, saved []issue.ReplacementEdge, live []github.Issue, prs map[int]*github.PR, completion bool) ([]issue.ReplacementEdge, []github.Issue, error) {
	edges := slices.Clone(saved)
	for _, i := range live {
		if i.State != "open" {
			continue
		}
		if i.PullRequest != nil || !strings.EqualFold(s.gh.RepositoryOf(i), s.gh.Repo) {
			return nil, nil, filing.Refusal(fmt.Sprintf("Cannot transfer the dependency involving #%d outside the target issue graph.", i.Number))
		}
		if !slices.ContainsFunc(edges, func(e issue.ReplacementEdge) bool { return e.ID == i.ID }) {
			edges = append(edges, issue.ReplacementEdge{Number: i.Number, ID: i.ID, CompletedOnly: completion})
		}
	}
	var open []github.Issue
	for _, e := range edges {
		i, err := s.gh.Issue(ctx, e.Number)
		if github.IsNotFound(err) {
			return nil, nil, filing.Refusal(fmt.Sprintf("Replacement dependency #%d disappeared.", e.Number))
		}
		if err != nil {
			return nil, nil, err
		}
		if i.ID != e.ID {
			return nil, nil, filing.Refusal(fmt.Sprintf("Replacement dependency #%d changed identity.", e.Number))
		}
		if issue.Held(i, prs[i.Number]) {
			return nil, nil, filing.ErrReplacementHeld
		}
		if i.State == "open" {
			open = append(open, i)
		}
	}
	return edges, open, nil
}

func (s *Kindling) transferReplacementDependencies(ctx context.Context, source github.Issue, batch *issue.ReplacementBatch, parts []filing.Standing) error {
	deps, err := s.readReplacementDependencies(ctx, source, batch.Graph)
	if err != nil {
		return err
	}
	if len(parts) < 2 {
		return filing.Refusal("The ordered replacement parts are missing.")
	}
	first, last := parts[0].Issue, parts[len(parts)-1].Issue
	var links []filing.Link
	for _, b := range deps.blockers {
		links = append(links, filing.Link{Waiting: first, Blocker: b})
	}
	for _, w := range deps.dependants {
		links = append(links, filing.Link{Waiting: w, Blocker: last})
	}
	if err := s.filer.CheckTransferLinks(ctx, links); err != nil {
		return err
	}
	for _, group := range [][]issue.ReplacementEdge{deps.graph.Blockers, deps.graph.Dependants} {
		for _, edge := range group {
			if !edge.Verified {
				continue
			}
			for _, link := range links {
				if edge.ID != link.Waiting.ID && edge.ID != link.Blocker.ID {
					continue
				}
				if ok, err := s.filer.Linked(ctx, link); err != nil {
					return err
				} else if !ok {
					return filing.Refusal(fmt.Sprintf("A verified replacement wait of #%d on #%d was removed.", link.Waiting.Number, link.Blocker.Number))
				}
			}
		}
	}
	if err := s.store.Edit(source.Number, func(d *issue.Document) { d.ReplacementBatch.Graph = deps.graph }); err != nil {
		return err
	}
	if err := s.filer.ApplyLinks(ctx, links); err != nil {
		return err
	}
	for i := range deps.graph.Blockers {
		e := &deps.graph.Blockers[i]
		if !slices.ContainsFunc(deps.blockers, func(b github.Issue) bool { return b.ID == e.ID }) {
			continue
		}
		if err := s.store.Edit(first.Number, func(d *issue.Document) {
			d.Ledger.AddDeliveryWait(ledger.DeliveryWait{Blocker: e.Number, CompletedOnly: e.CompletedOnly})
		}); err != nil {
			return err
		}
		e.Verified = true
	}
	for k := 1; k < len(parts); k++ {
		err := s.store.Edit(parts[k].Issue.Number, func(d *issue.Document) {
			d.Ledger.AddDeliveryWait(ledger.DeliveryWait{Blocker: parts[k-1].Issue.Number, CompletedOnly: true})
		})
		if err != nil {
			return err
		}
	}
	for i := range deps.graph.Dependants {
		e := &deps.graph.Dependants[i]
		if slices.ContainsFunc(deps.dependants, func(w github.Issue) bool { return w.ID == e.ID }) {
			e.Verified = true
		}
	}
	if err := s.store.Edit(source.Number, func(d *issue.Document) { d.ReplacementBatch.Graph = deps.graph }); err != nil {
		return err
	}
	batch.Graph = deps.graph
	for _, w := range deps.dependants {
		link := filing.Link{Waiting: w, Blocker: last}
		if linked, err := s.filer.Linked(ctx, link); err != nil {
			return err
		} else if !linked {
			return filing.Refusal(fmt.Sprintf("Dependant #%d has no verified wait on #%d.", w.Number, last.Number))
		}
		if err := s.unblocker.TransferDependant(ctx, source, w, last); err != nil {
			return err
		}
		s.sched.Add(w.Number)
	}
	return nil
}
