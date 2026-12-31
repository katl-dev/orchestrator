package filing

import (
	"context"
	"fmt"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// putUnderParents makes each issue filed for a draft a sub-issue of the parent
// the draft resolved to, and reads each one it added back. An issue that
// already has a parent keeps it, since someone placed it there, and a matched
// issue is not changed.
func (f *Filer) putUnderParents(ctx context.Context, batch store.Batch, drafts []issue.Draft, stood []Standing, resolved []*github.Issue, replacement bool) error {
	f.placementMu.Lock()
	defer f.placementMu.Unlock()
	splits, err := f.store.EpicSplits()
	if err != nil {
		return err
	}
	active := splits[batch.Home]
	if active != nil && !active.BelongsTo(batch.Source, batch.Key) {
		return ErrSplitPending
	}

	// Complete all placements at one epic before reserving another.
	var order []int
	parents := map[int][]int{}
	var parentOrder []int
	for k, parent := range resolved {
		if parent == nil || stood[k].Matched || parent.Number == stood[k].Issue.Number {
			continue
		}
		if _, exists := parents[parent.Number]; !exists {
			parentOrder = append(parentOrder, parent.Number)
		}
		parents[parent.Number] = append(parents[parent.Number], k)
	}
	if active != nil {
		// Settle the exact interrupted placement first, even if another child
		// of this batch was moved or detached while the decision ran.
		var remaining []int
		for _, k := range parents[active.Epic] {
			if drafts[k].FilingKey() == active.Key {
				order = append(order, k)
			} else {
				remaining = append(remaining, k)
			}
		}
		if len(order) == 0 {
			return Refusal("The interrupted epic split's pending placement changed.")
		}
		order = append(order, remaining...)
	}
	for _, parent := range parentOrder {
		if active == nil || parent != active.Epic {
			order = append(order, parents[parent]...)
		}
	}
	for _, k := range order {
		st, parent := stood[k], resolved[k]
		pending := active != nil && active.Key == drafts[k].FilingKey()
		child, err := f.gh.Issue(ctx, st.Issue.Number)
		if err != nil {
			return err
		}
		unattached := f.gh.ParentOf(child) == 0 && child.ParentURL == ""
		if replacement {
			if f.replacementHeld(child, nil) {
				return ErrReplacementHeld
			}
			if child.State != "open" || child.PullRequest != nil || !unattached && f.gh.ParentOf(child) != parent.Number {
				return Refusal(fmt.Sprintf("Replacement part #%d is closed or has an unexpected placement.", child.Number))
			}
		}
		if unattached || pending && active.Applying {
			for home, split := range splits {
				if split.Epic != parent.Number || home == batch.Home {
					continue
				}
				if !split.Refused {
					if f.splitWaiters == nil {
						f.splitWaiters = map[int]map[int]bool{}
					}
					if f.splitWaiters[parent.Number] == nil {
						f.splitWaiters[parent.Number] = map[int]bool{}
					}
					f.splitWaiters[parent.Number][batch.Home] = true
					return ErrSplitPending
				}
				if split.Applying {
					if err := f.finishAbandonedSplit(ctx, home, split); err != nil {
						return err
					}
					delete(splits, home)
					f.wakeSplitWaiters(parent.Number)
				}
			}
		}
		if pending && (active.Applying || unattached) {
			if err := f.applyEpicSplit(ctx, batch, active); err != nil {
				return err
			}
			child, err = f.gh.Issue(ctx, child.Number)
			if err != nil {
				return err
			}
			unattached = f.gh.ParentOf(child) == 0 && child.ParentURL == ""
		}
		if unattached {
			members, err := f.tryParentPlacement(ctx, child, parent.Number)
			if err != nil {
				return err
			}
			if members != nil {
				const stillFull = Refusal("The epic is still full after its recorded split.")
				if pending {
					return stillFull
				}
				if batch.Home != 0 {
					doc, err := f.store.Load(batch.Home)
					if err != nil {
						return err
					}
					// The completed split used this pending child's one split.
					if completedEpicSplit(&doc, batch, parent.Number, drafts[k].FilingKey()) {
						return stillFull
					}
				}
				return f.requestEpicSplit(ctx, batch, drafts, stood, resolved, k, parent.Number, members)
			}
		}
		if pending {
			// A repeat finds the completed placement and no active reservation.
			if err := f.store.Edit(batch.Home, func(d *issue.Document) { d.ArchiveEpicSplit(false) }); err != nil {
				return err
			}
			f.wakeSplitWaiters(active.Epic)
			delete(splits, batch.Home)
			active = nil
		}
	}
	return nil
}

// wakeSplitWaiters runs with placementMu held. A filing that still finds a
// reservation registers again.
func (f *Filer) wakeSplitWaiters(epic int) {
	for home := range f.splitWaiters[epic] {
		f.wake(home)
	}
	delete(f.splitWaiters, epic)
}

// tryParentPlacement returns the complete membership when a new child will
// not fit, including when a competing write takes the last place. An attached
// child takes no place. The caller has just read its parent.
func (f *Filer) tryParentPlacement(ctx context.Context, child github.Issue, parent int) ([]github.Issue, error) {
	if members, err := f.parentCapacity(ctx, child, parent); err != nil || members != nil {
		return members, err
	}
	// The fresh parent observation detects a repeat.
	writeErr := f.gh.AddSubIssue(ctx, parent, child.ID)
	if writeErr != nil && !github.IsRefused(writeErr) {
		return nil, writeErr
	}
	child, err := f.gh.Issue(ctx, child.Number)
	if err != nil {
		return nil, err
	}
	if f.gh.ParentOf(child) == parent {
		return nil, nil
	}
	if writeErr == nil {
		return nil, fmt.Errorf("#%d is not yet recorded as a sub-issue of #%d", child.Number, parent)
	}
	if f.gh.ParentOf(child) != 0 || child.ParentURL != "" {
		return nil, nil
	}
	members, err := f.parentCapacity(ctx, child, parent)
	if err != nil || members != nil {
		return members, err
	}
	return nil, Refusal(fmt.Sprintf("GitHub refused placing #%d under #%d: %v", child.Number, parent, writeErr))
}

// parentCapacity counts every direct relation, with a stale parent read
// distinguished from a child that requires a new place.
func (f *Filer) parentCapacity(ctx context.Context, child github.Issue, parent int) ([]github.Issue, error) {
	members, err := f.gh.SubIssues(ctx, parent)
	if err != nil {
		return nil, err
	}
	settled, fits := issues.RelationCapacity(issue.Refs(f.gh, members), issue.Ref(f.gh, child), f.childLimit())
	if settled {
		return nil, fmt.Errorf("#%d is listed under #%d but its parent is not yet visible", child.Number, parent)
	}
	if !fits {
		return members, nil
	}
	return nil, nil
}

func (f *Filer) settlePreviousEpicSplit(ctx context.Context, batch store.Batch) error {
	f.placementMu.Lock()
	defer f.placementMu.Unlock()
	doc, err := f.store.Load(batch.Home)
	if err != nil {
		return err
	}
	p := doc.EpicSplit
	switch {
	case p == nil || p.BelongsTo(batch.Source, batch.Key):
		return nil
	case !p.Refused:
		return Refusal("An interrupted epic split belongs to another filing.")
	case p.Applying:
		if err := f.finishAbandonedSplit(ctx, batch.Home, p); err != nil {
			return err
		}
	default:
		// A repeat finds the unapplied reservation already cleared.
		if err := f.store.Edit(batch.Home, func(d *issue.Document) { d.ArchiveEpicSplit(true) }); err != nil {
			return err
		}
	}
	f.wakeSplitWaiters(p.Epic)
	return nil
}
