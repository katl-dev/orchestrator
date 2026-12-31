package workitem

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/katl-dev/orchestrator/controlplane/dependency"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

const errNoOpenTriageBlockers = triageRefusal("None of the named blockers is open.")

type triageRelease struct {
	Waiting  int  `json:"waiting"`
	Blocker  int  `json:"blocker"`
	Intent   bool `json:"intent,omitempty"`
	Verified bool `json:"verified,omitempty"`
}

// planTriageWaits reads all named issues before the decision can write
// dependencies. Only open blockers and dependants with a live wait are staged.
func (r reconciler) planTriageWaits(ctx context.Context, source int, choice triageChoice) ([]triageTransfer, []triageRelease, error) {
	var transfers []triageTransfer
	var releases []triageRelease
	var endpoints []github.Issue
	seen := make(map[int]bool)
	for _, number := range choice.BlockedBy {
		if number == source {
			return nil, nil, triageRefusal("The source issue cannot block itself.")
		}
		if seen[number] {
			continue
		}
		seen[number] = true
		issue, err := r.readTriageIssue(ctx, number)
		if err != nil {
			return nil, nil, err
		}
		if issue.State == "OPEN" {
			transfers = append(transfers, triageTransfer{Waiting: source, Successor: number})
			endpoints = append(endpoints, issue)
		} else if filesTriagePrerequisite(choice.Action) {
			return nil, nil, closedTriagePrerequisite(number)
		}
	}
	if len(transfers) == 0 {
		return nil, nil, errNoOpenTriageBlockers
	}
	clear(seen)
	for _, number := range choice.ReleaseDependants {
		if number == source || seen[number] {
			continue
		}
		seen[number] = true
		issue, err := r.readTriageIssue(ctx, number)
		if err != nil {
			return nil, nil, err
		}
		if r.canReleaseTriageWait(issue, source) {
			releases = append(releases, triageRelease{Waiting: number, Blocker: source})
			endpoints = append(endpoints, issue)
		}
	}
	for _, issue := range endpoints {
		if err := r.checkTriageIssueHolds(ctx, issue); err != nil {
			return nil, nil, err
		}
	}
	return transfers, releases, nil
}

type triageTransfer struct {
	Waiting           int  `json:"waiting"`
	Old               int  `json:"old,omitempty"`
	Successor         int  `json:"successor"`
	RequireCompleted  bool `json:"require_completed,omitempty"`
	AddIntent         bool `json:"add_intent,omitempty"`
	SuccessorVerified bool `json:"successor_verified,omitempty"`
	OldUnlinked       bool `json:"old_unlinked,omitempty"`
}

// blocker is the durable wait. A stale relationship read cannot settle it.
func (t triageTransfer) blocker() int {
	if t.SuccessorVerified {
		return t.Successor
	}
	return t.Old
}

func (t triageTransfer) done() bool {
	return t.SuccessorVerified && (t.Old == 0 || t.OldUnlinked)
}

func (r reconciler) preflightTriageEffects(ctx context.Context, d triageDecision, requireOpen bool) error {
	for _, part := range d.Progress.Parts {
		if err := part.validateWorkflow(); err != nil {
			return triageRefusal(fmt.Sprintf("Invalid workflow for replacement part %q: %v", part.Key, err))
		}
	}
	for _, t := range d.Progress.Transfers {
		if err := t.validate(); err != nil {
			return err
		}
		if requireOpen && t.done() {
			continue
		}
		if _, err := r.readTransferEndpoints(ctx, t, requireOpen); err != nil {
			return err
		}
	}
	for _, release := range d.Progress.Releases {
		if !release.Verified {
			if _, err := r.readTriageRelease(ctx, release); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r reconciler) checkTriageCycles(ctx context.Context, transfers []triageTransfer) error {
	proposed := make(map[int][]issues.IssueRef)
	graph := r.dependencies()
	for _, t := range transfers {
		proposed[t.Waiting] = append(proposed[t.Waiting], issues.IssueRef{Number: t.Successor, Repository: graph.Repository})
	}
	for _, t := range transfers {
		cycle, err := graph.ClosesCycle(ctx, dependency.Link{Waiting: t.Waiting, Blocker: t.Successor}, proposed)
		if err := t.checkCycle(cycle, err); err != nil {
			return err
		}
	}
	return nil
}

func (t triageTransfer) validate() error {
	if t.Waiting <= 0 || t.Successor <= 0 || t.Old < 0 ||
		t.Successor == t.Waiting || t.Old != 0 && (t.Old == t.Successor || t.Old == t.Waiting) {
		return triageRefusal("The recorded dependency transfer has invalid endpoints.")
	}
	return nil
}

func (t triageTransfer) checkCycle(cycle bool, err error) error {
	if cycle {
		return triageRefusal(fmt.Sprintf("Linking #%d to #%d would create a dependency cycle.", t.Waiting, t.Successor))
	}
	if errors.Is(err, dependency.ErrExternalBlocker) {
		return triageRefusal(fmt.Sprintf("Cannot verify the dependencies of #%d outside this repository.", t.Successor))
	}
	return err
}

func closedTriagePrerequisite(number int) triageRefusal {
	return triageRefusal(fmt.Sprintf("Prerequisite #%d is no longer open.", number))
}

func (r reconciler) readTransferEndpoints(ctx context.Context, t triageTransfer, requireOpen bool) (github.Issue, error) {
	successor, err := r.readTriageEndpoint(ctx, t.Successor)
	if err != nil {
		return github.Issue{}, err
	}
	if successor.State != "OPEN" &&
		(successor.State != "CLOSED" || t.RequireCompleted && successor.StateReason != "COMPLETED") {
		return github.Issue{}, triageRefusal(fmt.Sprintf("Successor #%d closed without satisfying its delivery wait.", t.Successor))
	}
	if t.Old != 0 {
		if _, err := r.readTriageEndpoint(ctx, t.Old); err != nil {
			return github.Issue{}, err
		}
	}
	waiting, err := r.readTriageWaitingIssue(ctx, t.Waiting)
	if err == nil && requireOpen && !t.SuccessorVerified && successor.State != "OPEN" && !r.hasBlocker(waiting, t.Successor) {
		return github.Issue{}, closedTriagePrerequisite(t.Successor)
	}
	return waiting, err
}

func (r reconciler) readTriageWaitingIssue(ctx context.Context, number int) (github.Issue, error) {
	waiting, err := r.readTriageEndpoint(ctx, number)
	if err == nil && waiting.State != "OPEN" {
		return github.Issue{}, triageRefusal(fmt.Sprintf("Waiting issue #%d is no longer open.", number))
	}
	return waiting, err
}

// transferTriageWait advances a recorded transfer. The successor wait and
// settlement of the old stored wait share a checkpoint before any unlink.
func (r reconciler) transferTriageWait(ctx context.Context, t *triageTransfer, requireOpen bool, check checkTriageTarget, save triageSave) error {
	// For a filed prerequisite, verification is durable even if closure
	// removes the wait before Scope observes it.
	if requireOpen && t.done() {
		return nil
	}
	key := fmt.Sprintf("wait-%d-%d-%d", t.Waiting, t.Old, t.Successor)
	read := func() (github.Issue, error) {
		return r.readTransferEndpoints(ctx, *t, requireOpen)
	}
	cycle, err := r.dependencies().ClosesCycle(ctx, dependency.Link{Waiting: t.Waiting, Blocker: t.Successor}, nil)
	if err := t.checkCycle(cycle, err); err != nil {
		return err
	}
	waiting, err := read()
	if err != nil {
		return err
	}
	if !r.hasBlocker(waiting, t.Successor) {
		if t.blocker() == t.Successor {
			return fmt.Errorf("waiting to observe verified successor #%d on #%d", t.Successor, t.Waiting)
		}
		if _, _, err := check(ctx); err != nil {
			return err
		}
		if !t.AddIntent {
			t.AddIntent = true
			if err := save(ctx, key+"-intent"); err != nil {
				return err
			}
		}
		var beforeAdd func(context.Context) (bool, error)
		if requireOpen {
			beforeAdd = func(ctx context.Context) (bool, error) {
				// Check again after recording intent and checking cycles.
				// A live edge also recovers a response lost before verification.
				waiting, err := r.readTransferEndpoints(ctx, *t, requireOpen)
				return err == nil && !r.hasBlocker(waiting, t.Successor), err
			}
		}
		added, why, err := r.ensureBlockedBy(ctx, t.Waiting, t.Successor, beforeAdd)
		if err != nil {
			return err
		}
		if why != "" {
			return triageRefusal(why)
		}
		if !added {
			return unverifiedTriageWrite("successor dependency", nil)
		}
		waiting, err = read()
		if err != nil {
			return err
		}
		if !r.hasBlocker(waiting, t.Successor) {
			return unverifiedTriageWrite("successor dependency", nil)
		}
	}
	if !t.SuccessorVerified {
		t.SuccessorVerified = true
		if err := save(ctx, key+"-successor"); err != nil {
			return err
		}
		r.issues.InvalidateIssue(t.Waiting)
	}
	if t.Old == 0 {
		return nil
	}
	if _, _, err := check(ctx); err != nil {
		return err
	}
	waiting, err = read()
	if err != nil {
		return err
	}
	if !r.hasBlocker(waiting, t.Successor) {
		return fmt.Errorf("waiting to observe successor #%d before unlinking #%d", t.Successor, t.Old)
	}
	if r.hasBlocker(waiting, t.Old) {
		if t.OldUnlinked {
			return triageRefusal(fmt.Sprintf("The retired dependency on #%d is present again.", t.Old))
		}
		// Verify both edges on replay. Absence of the old edge alone
		// cannot prove the transfer landed.
		writeErr := r.repo.RemoveBlockedBy(ctx, t.Waiting, t.Old)
		waiting, err = read()
		if err != nil {
			return err
		}
		if r.hasBlocker(waiting, t.Old) || !r.hasBlocker(waiting, t.Successor) {
			return unverifiedTriageWrite("dependency unlink", writeErr)
		}
	}
	if !t.OldUnlinked {
		t.OldUnlinked = true
		if err := save(ctx, key+"-unlinked"); err != nil {
			return err
		}
		r.issues.InvalidateIssue(t.Waiting)
	}
	return nil
}

func (r reconciler) canReleaseTriageWait(issue github.Issue, blocker int) bool {
	return issue.State == "OPEN" && r.hasBlocker(issue, blocker)
}

func (r reconciler) readTriageRelease(ctx context.Context, release triageRelease) (bool, error) {
	waiting, err := r.readTriageIssue(ctx, release.Waiting)
	if err != nil || !r.canReleaseTriageWait(waiting, release.Blocker) {
		return false, err
	}
	return true, r.checkTriageIssueHolds(ctx, waiting)
}

func (r reconciler) releaseTriageWait(ctx context.Context, release *triageRelease, check checkTriageTarget, save triageSave) error {
	if release.Verified {
		return nil
	}
	linked, err := r.readTriageRelease(ctx, *release)
	if err != nil {
		return err
	}
	key := fmt.Sprintf("release-%d-%d", release.Waiting, release.Blocker)
	if linked {
		if _, _, err := check(ctx); err != nil {
			return err
		}
		if !release.Intent {
			release.Intent = true
			if err := save(ctx, key+"-intent"); err != nil {
				return err
			}
		}
		// A live read before each write finds an unlink whose response or
		// checkpoint was lost.
		writeErr := r.repo.RemoveBlockedBy(ctx, release.Waiting, release.Blocker)
		waiting, err := r.readTriageIssue(ctx, release.Waiting)
		if err != nil {
			return err
		}
		if r.hasBlocker(waiting, release.Blocker) {
			return unverifiedTriageWrite("dependency release", writeErr)
		}
	}
	release.Verified = true
	if err := save(ctx, key+"-verified"); err != nil {
		return err
	}
	r.issues.InvalidateIssue(release.Waiting)
	return nil
}

func (r reconciler) readTriageIssue(ctx context.Context, number int) (github.Issue, error) {
	issue, err := r.issues.RefreshIssue(ctx, number)
	if errors.Is(err, github.ErrNotFound) {
		return github.Issue{}, triageRefusal(fmt.Sprintf("Dependency endpoint #%d is missing.", number))
	}
	return issue, err
}

func (r reconciler) readTriageEndpoint(ctx context.Context, number int) (github.Issue, error) {
	issue, err := r.readTriageIssue(ctx, number)
	if err != nil {
		return github.Issue{}, err
	}
	return issue, r.checkTriageIssueHolds(ctx, issue)
}

func (r reconciler) checkTriageIssueHolds(ctx context.Context, issue github.Issue) error {
	if err := r.checkTriageEndpointHolds(ctx, issue, 0); err != nil {
		return err
	}
	prs, err := r.repo.BranchPullRequests(ctx, Branch(issue.Number))
	if err != nil {
		return err
	}
	if slices.ContainsFunc(prs, func(pr github.PR) bool {
		return isOpenPullRequest(pr) && slices.ContainsFunc(pr.Labels, isActionNeeded)
	}) {
		return errTriagePaused
	}
	return nil
}
