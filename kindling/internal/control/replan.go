package control

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

var (
	errDeliveryTarget  = errors.New("replan delivery target changed")
	errPredecessorPlan = errors.New("the recorded predecessor plan could not be found")
)

func (s *Kindling) finishReplanDelivery(ctx context.Context, o observed, rec Attempt) error {
	retained := 0
	if o.replan.Triage.PRDisposition == dispositionKeep {
		retained = o.replan.ReplanTarget.PR
	}
	err := s.ensurePR(ctx, o.issue, rec.Detail, retained, rec.Head)
	if errors.Is(err, errDeliveryTarget) {
		return s.refuseReplan(ctx, o, *o.replan, err.Error())
	}
	if err != nil {
		return err
	}
	// A replay reads the pushed head from this same attempt. The desired
	// title and body identify a metadata update whose response was lost.
	return s.editLedger(ctx, o.issue.Number, func(l *Ledger) {
		for i := range l.Attempts {
			a := &l.Attempts[i]
			if a.Started.Equal(rec.Started) && a.Replan.Equal(rec.Replan) {
				a.PRUpdated = true
				break
			}
		}
	})
}

func (s *Kindling) refuseReplan(ctx context.Context, o observed, decision Attempt, problem string) error {
	return s.handOver(ctx, o, fixedStatement(causeTriage, strings.TrimSpace(decision.Triage.Reason+"\n\n"+problem)))
}

// applyReplan completes the side effects recorded by a triager. The deferral
// comes last, making it safe to restart between any two effects.
func (s *Kindling) applyReplan(ctx context.Context, o observed, decision Attempt) error {
	n, t, target := o.issue.Number, decision.Triage, decision.ReplanTarget
	refuse := func(problem string) error { return s.refuseReplan(ctx, o, decision, problem) }
	if target == nil {
		return refuse("The replan has no recorded target.")
	}
	issue, err := s.gh.Issue(ctx, n)
	if err != nil {
		return err
	}
	if issue.State != "open" {
		return refuse("The issue closed after triage.")
	}

	from := origin{For: n, Started: decision.Started.UTC()}
	marker, err := encodeMarker(kindReplan, from)
	if err != nil {
		return err
	}
	bodyUnchanged := issueBodyHash(issue.Body) == target.BodyHash
	if !bodyUnchanged && !strings.Contains(issue.Body, marker) {
		return refuse("The issue body changed after triage.")
	}
	if t.Action == triageChangePlan && (!o.planInForce() || !o.plan.Started.Equal(target.Predecessor)) {
		return refuse("The active plan changed after triage.")
	}

	closeMarker, err := encodeMarker(kindReplanClose, from)
	if err != nil {
		return err
	}
	pr, problem, err := s.replanPR(ctx, o, *target, t.PRDisposition, closeMarker)
	if err != nil {
		return err
	}
	if problem != "" {
		return refuse(problem)
	}

	var blocker github.Issue
	if t.Action == triageSplit {
		blocker, err = s.ensureBlockerIssue(ctx, from, *t, bodyUnchanged)
		if err != nil {
			return err
		}
		if blocker.ID == 0 {
			return refuse("The first issue for this split could not be found.")
		}
	}
	var replacement strings.Builder
	replacement.WriteString(strings.TrimSpace(neutralise(t.RevisedBody)))
	if blocker.ID != 0 {
		fmt.Fprintf(&replacement, "\n\n_The first part of this work is tracked in #%d._", blocker.Number)
	}
	for _, original := range target.OriginMarkers {
		fmt.Fprintf(&replacement, "\n\n%s", original)
	}
	fmt.Fprintf(&replacement, "\n\n%s\n", marker)
	// The exact replacement, including its identity, detects a completed PATCH.
	if body := replacement.String(); issue.Body != body {
		if !bodyUnchanged {
			return refuse("The rewritten issue body was edited after the replan began.")
		}
		if err := s.gh.EditIssueBody(ctx, n, body); err != nil {
			return err
		}
	}
	if t.PRDisposition == dispositionClose {
		problem, err := s.closeReplanPR(ctx, o, *target, pr, closeMarker, t.Reason)
		if err != nil {
			return err
		}
		if problem != "" {
			return refuse(problem)
		}
	}

	statement := "**Plan superseded.** "
	switch t.Action {
	case triageChangePlan:
		statement += "The planner will revise the predecessor plan."
	case triageRedoPlan:
		statement += "The planner will start afresh."
	case triageSplit:
		statement += "The planner will write a fresh plan for the remainder."
	}
	switch t.PRDisposition {
	case dispositionKeep:
		statement += fmt.Sprintf(" Pull request #%d will be updated and reviewed again.", target.PR)
	case dispositionClose:
		statement += fmt.Sprintf(" Pull request #%d was closed and its branch removed.", target.PR)
	}
	if blocker.ID != 0 {
		// Check by ID across all states, including a blocker closed during recovery.
		blockers, err := s.gh.BlockedBy(ctx, n)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(blockers, func(b github.Issue) bool { return blocker.ID == b.ID }) {
			if err := s.gh.AddBlockedBy(ctx, n, blocker.ID); err != nil {
				return err
			}
		}
		statement += fmt.Sprintf(" Planning resumes after #%d closes.", blocker.Number)
	}
	if err := s.stateBlocked(ctx, n, statement+"\n\n"+neutralise(t.Reason)); err != nil {
		return err
	}
	if issue.HasLabel(labelStuck) {
		if err := s.gh.RemoveLabel(ctx, n, labelStuck); err != nil {
			return err
		}
	}
	if err := s.appendAttempt(ctx, n, Attempt{
		Role: "kindling", Outcome: outcomeDeferred, Detail: t.Reason, Started: time.Now(), Replan: decision.Started,
	}); err != nil {
		return err
	}
	go s.resync(ctx)
	return nil
}

// replanPR checks the object triage saw before applying issue or PR writes.
// Closed unmerged PRs disappear from normal delivery observation, so a close
// is recoverable only by number and by the decision's reason comment.
func (s *Kindling) replanPR(ctx context.Context, o observed, target replanTarget, disposition, marker string) (*github.PR, string, error) {
	if target.PR == 0 {
		if o.pr != nil {
			return nil, fmt.Sprintf("Pull request #%d appeared after triage.", o.pr.Number), nil
		}
		return nil, "", nil
	}
	if o.pr != nil && o.pr.Number != target.PR {
		return nil, fmt.Sprintf("Pull request #%d replaced the triaged pull request #%d.", o.pr.Number, target.PR), nil
	}
	if o.branchHead != "" && o.branchHead != target.Head {
		return nil, fmt.Sprintf("The branch moved from %s to %s after triage.", target.Head, o.branchHead), nil
	}
	pr, err := s.gh.PR(ctx, target.PR)
	if err != nil {
		return nil, "", err
	}
	if pr.Head.Ref != branchName(o.issue.Number) || pr.Merged {
		return nil, fmt.Sprintf("Pull request #%d no longer targets the unmerged kindling branch.", target.PR), nil
	}
	if pr.State == "open" && o.pr != nil && pr.Head.SHA == target.Head && o.branchHead == target.Head {
		return pr, "", nil
	}
	if disposition == dispositionClose && pr.State == "closed" {
		comments, err := s.gh.Comments(ctx, pr.Number)
		if err != nil {
			return nil, "", err
		}
		if slices.ContainsFunc(comments, func(c github.Comment) bool {
			return c.User.Login == s.self && strings.Contains(c.Body, marker)
		}) {
			return pr, "", nil
		}
	}
	return nil, fmt.Sprintf("Pull request #%d no longer has the open head %s that triage saw.", target.PR, target.Head), nil
}

func (s *Kindling) closeReplanPR(ctx context.Context, o observed, target replanTarget, pr *github.PR, marker, reason string) (string, error) {
	if pr.State == "open" {
		body := "**Closing this pull request for replanning.**\n\n" + neutralise(reason) + "\n\n" + marker
		if err := s.gh.UpsertComment(ctx, pr.Number, s.self, marker, body); err != nil {
			return "", err
		}
		// Recheck the head just before the state-only PATCH.
		current, err := s.gh.PR(ctx, pr.Number)
		if err != nil {
			return "", err
		}
		if current.State != "open" || current.Merged || current.Head.Ref != pr.Head.Ref || current.Head.SHA != target.Head {
			return fmt.Sprintf("Pull request #%d changed before closure.", pr.Number), nil
		}
		if err := s.gh.ClosePR(ctx, pr.Number); err != nil {
			return "", err
		}
	}
	branch := branchName(o.issue.Number)
	v, err := s.gh.Observe(ctx, o.issue.Number, branch)
	if err != nil {
		return "", err
	}
	if (v.PR != nil && (v.PR.State == "open" || v.PR.Merged)) || (v.BranchHead != "" && v.BranchHead != target.Head) {
		return "The branch or its pull request changed before deletion.", nil
	}
	if v.BranchHead == "" {
		return "", nil
	}
	if err := s.ws.sync(ctx); err != nil {
		return "", err
	}
	// The lease protects a ref that moves after the GitHub observation.
	return "", s.ws.deleteBranch(ctx, branch, target.Head)
}
