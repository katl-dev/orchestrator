package workitem

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/target"
)

func labelledGateApplies(gate target.Gate, base string) bool {
	_, ok := gate.Check(base)
	return gate.Label != nil && ok
}

func gateLabels(cfg target.Config, base string, changed github.ChangedPaths) []string {
	var labels []string
	for _, name := range slices.Sorted(maps.Keys(cfg.Gates)) {
		gate := cfg.Gates[name]
		if labelledGateApplies(gate, base) &&
			(gate.Paths == nil || diffMatches(gate.Paths, changed)) &&
			diffMatches(gate.Label.Paths, changed) {
			labels = append(labels, gate.Label.Name)
		}
	}
	return labels
}

func diffMatches(globs []string, changed github.ChangedPaths) bool {
	// An omitted path can require a gate. Treat an incomplete diff as a
	// match so CI can run the extra suites and the push can proceed.
	return changed.Truncated || slices.ContainsFunc(changed.Paths, func(name string) bool {
		return target.MatchPath(globs, name)
	})
}

func (r reconciler) labelBeforeMove(ctx context.Context, branch, commit string) error {
	// Use a live lookup so a newly opened pull request gets its labels too.
	prs, err := r.repo.BranchPullRequests(ctx, branch)
	if err != nil {
		return fmt.Errorf("read pull requests for %q: %w", branch, err)
	}
	prs = slices.DeleteFunc(prs, func(pr github.PR) bool { return pr.State != "OPEN" || pr.Merged })
	if len(prs) == 0 {
		return nil
	}
	cfg, _, configured := r.store.Target()
	if !configured {
		return errors.New("target configuration has not loaded")
	}
	for _, pr := range prs {
		hasGate := false
		for _, gate := range cfg.Gates {
			if labelledGateApplies(gate, pr.BaseRef) {
				hasGate = true
				break
			}
		}
		if !hasGate {
			continue
		}
		changed, err := r.repo.ChangedPaths(ctx, pr.BaseRef, commit)
		if err != nil {
			return fmt.Errorf("read changed paths for pull request #%d: %w", pr.Number, err)
		}
		for _, label := range gateLabels(cfg, pr.BaseRef, changed) {
			if err := r.repo.EnsureLabel(ctx, pr.Number, label); err != nil {
				return fmt.Errorf("ensure label %q on pull request #%d: %w", label, pr.Number, err)
			}
		}
	}
	return nil
}
