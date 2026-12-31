package workitem

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

type prerequisiteRound struct {
	Stop      string           `json:"stop"`
	Release   time.Time        `json:"release,omitzero"`
	Transfers []triageTransfer `json:"transfers,omitempty"`
	Linked    bool             `json:"linked,omitempty"`
	Refusal   string           `json:"refusal,omitempty"`
}

func (p *prerequisiteRound) matches(stop string) bool {
	return p != nil && p.Stop == stop
}

func (p *prerequisiteRound) due(stop string, release time.Time) bool {
	return !p.matches(stop) || release.After(p.Release)
}

func (f Facts) namedPrerequisites(stop workStop) []int {
	if stop.need.Kind != "prerequisite" || stop.attempt.JourneyRequestGeneration != 0 {
		return nil
	}
	for _, d := range f.triageDecisions {
		if d.Input == nil || d.Input.Stop != stop.attempt.ID || d.JourneyRequestGeneration != 0 ||
			!d.Progress.Completed && !d.Progress.Superseded {
			continue
		}
		choice, err := d.choice()
		if err != nil || choice.Action != "maintainer" || d.Progress.Superseded {
			return nil
		}
	}
	number, _ := strconv.Atoi(stop.need.Issue.String())
	return issues.NamedPrerequisites(stop.need.Missing, number, f.issueNumber)
}

func (f Facts) prerequisiteHoldReleased(stop string) bool {
	if slices.Contains(f.releasedStops, stop) {
		return true
	}
	return slices.ContainsFunc(f.triageDecisions, func(d triageDecision) bool {
		return d.Input != nil && d.Input.Stop == stop && d.JourneyRequestGeneration == 0 &&
			d.Progress.Completed && slices.Contains(f.releasedStops, d.holdCause())
	})
}

func (r reconciler) stepPrerequisites(ctx context.Context, key controlplane.Key, row *controlplane.Resource, item itemRecord, release time.Time, stop workStop) (time.Duration, error) {
	save := func(ctx context.Context, _ string) error {
		return r.saveItemProgress(ctx, key, row, item)
	}
	round := item.Prerequisites
	planning := round.due(stop.attempt.ID, release)
	names := stop.linkPrerequisites
	if planning {
		round = &prerequisiteRound{Stop: stop.attempt.ID, Release: release}
		item.Prerequisites = round
	} else {
		names = prerequisiteNumbers(round.Transfers)
	}
	open, _, err := r.planTriageWaits(ctx, item.Issue, triageChoice{BlockedBy: names})
	if errors.Is(err, errNoOpenTriageBlockers) {
		if planning && release.After(stop.attempt.Ended) {
			round.Linked = true
			return time.Millisecond, save(ctx, "")
		}
		if !planning {
			// An already validated set can close during application.
			err = nil
		}
	}
	if err == nil {
		err = r.checkPrerequisiteWaits(ctx, item.Issue, open)
	}
	if err == nil {
		if planning {
			// Bind the entire validated set before any link. Transfer read-back
			// then detects a write whose response or checkpoint was lost.
			round.Transfers = open
			return time.Millisecond, save(ctx, "")
		}
		err = r.applyPrerequisiteWaits(ctx, item.Issue, round, prerequisiteNumbers(open), save)
	}
	var refusal triageRefusal
	switch {
	case errors.Is(err, errTriagePaused):
		return interval, nil
	case errors.As(err, &refusal):
		round.Refusal = refusal.Error()
		return time.Millisecond, save(ctx, "")
	case err != nil:
		return 0, err
	case round.Linked:
		return time.Millisecond, save(ctx, "")
	default:
		return interval, nil
	}
}

func prerequisiteNumbers(transfers []triageTransfer) []int {
	numbers := make([]int, 0, len(transfers))
	for _, transfer := range transfers {
		numbers = append(numbers, transfer.Successor)
	}
	return numbers
}

func (r reconciler) checkPrerequisiteWaits(ctx context.Context, source int, transfers []triageTransfer) error {
	waiting, err := r.readTriageWaitingIssue(ctx, source)
	if err != nil {
		return err
	}
	if err := r.checkTriageCycles(ctx, transfers); err != nil {
		return err
	}
	if why := r.dependencies().CheckCapacity(waiting, prerequisiteNumbers(transfers)); why != "" {
		return triageRefusal(why)
	}
	return nil
}

func (r reconciler) applyPrerequisiteWaits(ctx context.Context, source int, round *prerequisiteRound, open []int, save triageSave) error {
	check := func(ctx context.Context) (github.PR, string, error) {
		_, err := r.readTriageWaitingIssue(ctx, source)
		return github.PR{}, "", err
	}
	for i := range round.Transfers {
		transfer := &round.Transfers[i]
		if !slices.Contains(open, transfer.Successor) {
			continue
		}
		if err := r.transferTriageWait(ctx, transfer, false, check, save); err != nil {
			return err
		}
	}
	var err error
	round.Linked, err = r.triageWaitObserved(ctx, source, round.Transfers)
	return err
}

// A partially applied round can be refused before Scope has published its
// links. Wait on the verified links that remain live before taking the fallback.
func (r reconciler) refusedPrerequisiteWaiting(ctx context.Context, source int, round *prerequisiteRound) (bool, error) {
	if round == nil || round.Refusal == "" || !slices.ContainsFunc(round.Transfers, func(t triageTransfer) bool { return t.SuccessorVerified }) {
		return false, nil
	}
	waiting, err := r.issues.RefreshIssue(ctx, source)
	if errors.Is(err, github.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, transfer := range round.Transfers {
		if !transfer.SuccessorVerified || !r.hasBlocker(waiting, transfer.Successor) {
			continue
		}
		blocker, err := r.issues.RefreshIssue(ctx, transfer.Successor)
		if errors.Is(err, github.ErrNotFound) {
			continue
		}
		if err != nil || blocker.State == "OPEN" {
			return err == nil, err
		}
	}
	return false, nil
}
