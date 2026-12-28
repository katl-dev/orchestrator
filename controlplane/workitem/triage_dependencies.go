package workitem

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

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

func (r reconciler) preflightTriageEffects(ctx context.Context, d triageDecision) error {
	for _, part := range d.Progress.Parts {
		if err := part.validateWorkflow(); err != nil {
			return triageRefusal(fmt.Sprintf("Invalid workflow for replacement part %q: %v", part.Key, err))
		}
	}
	proposed := make(map[int][]int)
	for _, t := range d.Progress.Transfers {
		if err := t.validate(); err != nil {
			return err
		}
		proposed[t.Waiting] = append(proposed[t.Waiting], t.Successor)
	}
	for _, t := range d.Progress.Transfers {
		cycle, err := issues.ClosesCycle(t.Waiting, t.Successor, func(n int) ([]int, error) {
			blockers, err := r.dependencyBlockers(ctx, n)
			return append(blockers, proposed[n]...), err
		})
		if err := t.checkCycle(cycle, err); err != nil {
			return err
		}
		if _, err := r.readTransferEndpoints(ctx, t); err != nil {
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
	if errors.Is(err, errExternalBlocker) {
		return triageRefusal(fmt.Sprintf("Cannot verify the dependencies of #%d outside this repository.", t.Successor))
	}
	return err
}

func (r reconciler) readTransferEndpoints(ctx context.Context, t triageTransfer) (github.Issue, error) {
	for _, number := range []int{t.Successor, t.Old} {
		if number == 0 {
			continue
		}
		endpoint, err := r.readTriageEndpoint(ctx, number)
		if err != nil {
			return github.Issue{}, err
		}
		if number == t.Successor && endpoint.State != "OPEN" &&
			(endpoint.State != "CLOSED" || t.RequireCompleted && endpoint.StateReason != "COMPLETED") {
			return github.Issue{}, triageRefusal(fmt.Sprintf("Successor #%d closed without satisfying its delivery wait.", number))
		}
	}
	waiting, err := r.readTriageEndpoint(ctx, t.Waiting)
	if err == nil && waiting.State != "OPEN" {
		return github.Issue{}, triageRefusal(fmt.Sprintf("Waiting issue #%d is no longer open.", t.Waiting))
	}
	return waiting, err
}

// transferTriageWait advances a recorded transfer. The successor wait and
// settlement of the old stored wait share a checkpoint before any unlink.
func (r reconciler) transferTriageWait(ctx context.Context, t *triageTransfer, check checkTriageTarget, save triageSave) error {
	key := fmt.Sprintf("wait-%d-%d-%d", t.Waiting, t.Old, t.Successor)
	read := func() (github.Issue, error) {
		return r.readTransferEndpoints(ctx, *t)
	}
	linked := func(item github.Issue, blocker int) bool {
		repository := r.store.Identity().Repository
		return slices.ContainsFunc(item.BlockedBy, func(ref github.IssueRef) bool {
			return ref.Number == blocker && strings.EqualFold(ref.Repository, repository)
		})
	}
	cycle, err := r.dependencyClosesCycle(ctx, t.Waiting, t.Successor)
	if err := t.checkCycle(cycle, err); err != nil {
		return err
	}
	waiting, err := read()
	if err != nil {
		return err
	}
	if !linked(waiting, t.Successor) {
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
		name := fmt.Sprintf("successor #%d for #%d", t.Successor, t.Waiting)
		added, why, err := r.ensureBlockedBy(ctx, t.Waiting, t.Successor, name)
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
		if !linked(waiting, t.Successor) {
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
	if !linked(waiting, t.Successor) {
		return fmt.Errorf("waiting to observe successor #%d before unlinking #%d", t.Successor, t.Old)
	}
	if linked(waiting, t.Old) {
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
		if linked(waiting, t.Old) || !linked(waiting, t.Successor) {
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

func (r reconciler) readTriageEndpoint(ctx context.Context, number int) (github.Issue, error) {
	issue, err := r.issues.RefreshIssue(ctx, number)
	if errors.Is(err, github.ErrNotFound) {
		return github.Issue{}, triageRefusal(fmt.Sprintf("Dependency endpoint #%d is missing.", number))
	}
	if err != nil {
		return github.Issue{}, err
	}
	if err := r.checkTriageEndpointHolds(ctx, issue, 0); err != nil {
		return github.Issue{}, err
	}
	prs, err := r.repo.BranchPullRequests(ctx, Branch(number))
	if err != nil {
		return github.Issue{}, err
	}
	if slices.ContainsFunc(prs, func(pr github.PR) bool {
		return isOpenPullRequest(pr) && slices.ContainsFunc(pr.Labels, isActionNeeded)
	}) {
		return github.Issue{}, errTriagePaused
	}
	return issue, nil
}
