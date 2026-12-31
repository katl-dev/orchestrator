package workitem

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
)

func (r reconciler) statusBlockers(ctx context.Context, item itemRecord, graph controlplane.DependencyFact) ([]issues.Blocker, error) {
	links, err := r.statusLinks(ctx, item, graph)
	if err != nil {
		return nil, err
	}
	for _, ancestor := range graph.InheritsFrom {
		parent, err := r.statusItem(ctx, ancestor)
		if err != nil {
			return nil, err
		}
		inherited, err := r.statusLinks(ctx, parent, r.store.Dependencies(ancestor))
		if err != nil {
			return nil, err
		}
		for n, reason := range inherited {
			if links[n] == "" {
				links[n] = reason
			}
		}
	}

	blockers := make([]issues.Blocker, 0, len(links))
	for n, reason := range links {
		fact := r.store.Dependencies(n)
		var notWorked issues.NotWorked
		if !fact.Open {
			// A verified link may be newer than the open issue listing.
			snapshot, err := r.issues.RefreshIssue(ctx, n)
			if errors.Is(err, github.ErrNotFound) || err == nil && snapshot.State != "OPEN" {
				continue
			}
			if err != nil {
				return nil, err
			}
			fact.Title = snapshot.Title
		} else {
			notWorked = blockerWork(fact)
		}
		blockers = append(blockers, issues.Blocker{
			Number:    n,
			Title:     field.Neutralise(strings.Join(strings.Fields(fact.Title), " ")),
			Linked:    field.Neutralise(reason),
			NotWorked: notWorked,
		})
	}
	return blockers, nil
}

func blockerWork(fact controlplane.DependencyFact) issues.NotWorked {
	switch {
	case fact.Skipped:
		return issues.NotWorkedSkipped
	case fact.Held:
		return issues.NotWorkedActionNeeded
	case !fact.Admitted:
		return issues.NotWorkedNotAdmitted
	case !fact.Selected && (fact.Kind == "design" || fact.Kind == "spike"):
		return issues.NotWorkedIdle
	default:
		return ""
	}
}

func (r reconciler) statusLinks(ctx context.Context, item itemRecord, graph controlplane.DependencyFact) (map[int]string, error) {
	links := make(map[int]string)
	for _, blocker := range graph.OpenBlockers {
		links[blocker] = ""
	}
	// A verified controller link stays visible while GitHub's graph catches up.
	// A release recorded by triage retires the stored reason and wait.
	if round := item.Prerequisites; round != nil {
		attempt, err := r.store.Attempt(ctx, round.Stop)
		if err != nil {
			return nil, err
		}
		need, _ := validateStop(attempt)
		reason := strings.TrimSpace(strings.Join([]string{need.Missing, need.Blocks, need.Why}, "\n\n"))
		statusTransfers(links, item.Issue, round.Transfers, reason)
	}
	for _, decision := range item.TriageDecisions {
		if !decision.startedEffects() {
			continue
		}
		choice, err := decision.choice()
		if err != nil {
			return nil, err
		}
		statusTransfers(links, item.Issue, decision.Progress.Transfers, choice.Reason)
		for _, release := range decision.Progress.Releases {
			if release.Waiting == item.Issue && release.Verified {
				delete(links, release.Blocker)
			}
		}
	}
	merge, _, err := LoadMerge(ctx, r.store, controlplane.IssueKey(item.Issue))
	if err != nil {
		return nil, err
	}
	for _, removal := range merge.Removals {
		if removal.CauseLinked {
			links[removal.Cause] = fmt.Sprintf("The merge queue removed this issue's pull request after a repeated %s failure.", removal.Verdict)
		}
	}
	return links, nil
}

func statusTransfers(links map[int]string, issue int, transfers []triageTransfer, reason string) {
	for _, transfer := range transfers {
		if transfer.Waiting != issue || transfer.blocker() != transfer.Successor {
			continue
		}
		if transfer.OldUnlinked {
			delete(links, transfer.Old)
		}
		links[transfer.Successor] = reason
	}
}
