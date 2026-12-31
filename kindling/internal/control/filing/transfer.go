package filing

import (
	"context"
	"fmt"
	"slices"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// CheckReplacementTransfers preflights the edges to not-yet-filed parts.
// Every dependant will reach every direct or inherited blocker of the first
// part through the chain. That is the only new path between existing issues.
func (f *Filer) CheckReplacementTransfers(ctx context.Context, source github.Issue, blockers, dependants []github.Issue) error {
	if len(blockers) > issues.RelationLimit || len(dependants) > issues.RelationLimit {
		return Refusal("The replacement dependency transfer exceeds the GitHub relation limit.")
	}
	for _, blocker := range blockers {
		reverse, err := f.gh.Blocking(ctx, blocker.Number)
		if err != nil {
			return err
		}
		if len(reverse) >= issues.RelationLimit {
			return Refusal(fmt.Sprintf("#%d has no room for another dependant.", blocker.Number))
		}
	}
	ancestors, err := f.Lineage(ctx, source.Parent, nil)
	if err != nil {
		return err
	}
	upstream := slices.Clone(blockers)
	for _, a := range ancestors {
		upstream = append(upstream, a.Blockers...)
		for _, b := range a.Blockers {
			// An epic that inherits a wait on a dependant can block a
			// replacement part even though the source has no direct link.
			if b.ID == source.ID {
				return Refusal("A replacement part would inherit a wait on the issue it replaces.")
			}
		}
	}
	for _, w := range dependants {
		old, err := f.gh.BlockedBy(ctx, w.Number)
		if err != nil {
			return err
		}
		if len(old) >= issues.RelationLimit {
			return Refusal(fmt.Sprintf("#%d has no room to verify a new wait before removing its old wait.", w.Number))
		}
		for _, b := range upstream {
			cycle, err := f.reaches(ctx, b, w, nil)
			if err != nil {
				return err
			}
			if cycle {
				return Refusal(fmt.Sprintf("The replacement would make #%d and #%d wait for each other.", w.Number, b.Number))
			}
		}
	}
	return nil
}

// CheckTransferLinks checks every proposed edge before new waits are installed.
// Already observed edges are also checked for conflicting graph edits.
func (f *Filer) CheckTransferLinks(ctx context.Context, links []Link) error {
	if _, err := f.planLinks(ctx, links, nil); err != nil {
		return err
	}
	planned := make(map[int64][]github.Issue)
	for _, l := range links {
		planned[l.Waiting.ID] = append(planned[l.Waiting.ID], l.Blocker)
	}
	for _, l := range links {
		cycle, err := f.reaches(ctx, l.Blocker, l.Waiting, planned)
		if err != nil {
			return err
		}
		if cycle {
			return Refusal(fmt.Sprintf("The transfer would make #%d and #%d wait for each other.", l.Waiting.Number, l.Blocker.Number))
		}
	}
	return nil
}

// DeliveryBlocker follows a completed replacement to its last part. It
// returns a zero issue when the recorded wait is satisfied.
func (f *Filer) DeliveryBlocker(ctx context.Context, wait ledger.DeliveryWait) (github.Issue, error) {
	seen := map[int]bool{}
	for n := wait.Blocker; ; {
		if seen[n] || n <= 0 {
			return github.Issue{}, Refusal("The recorded delivery wait has a cyclic or missing successor.")
		}
		seen[n] = true
		i, err := f.recorded(ctx, n)
		if err != nil {
			return i, err
		}
		doc, err := f.store.Load(n)
		if err != nil {
			return i, err
		}
		if i.State == "open" || i.State == "closed" && doc.ReplacementBatch.Pending() {
			return i, nil
		}
		if i.State == "closed" && i.StateReason == "not_planned" && doc.ReplacementBatch != nil && doc.ReplacementBatch.Done {
			b := doc.ReplacementBatch
			if len(b.Verified) != 0 {
				n = b.Verified[len(b.Verified)-1]
				continue
			}
		}
		if i.State == "closed" && (!wait.CompletedOnly || i.StateReason == "completed") {
			return github.Issue{}, nil
		}
		return i, Refusal(fmt.Sprintf("The recorded delivery wait on #%d has no completed delivery or verified successor.", n))
	}
}
