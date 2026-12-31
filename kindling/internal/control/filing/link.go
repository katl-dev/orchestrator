package filing

import (
	"context"
	"fmt"
	"slices"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Link records that Waiting is blocked by Blocker.
type Link struct{ Waiting, Blocker github.Issue }

// linkDrafts records what each draft waits on and what waits on it, and reads
// every link back. A link with a closed issue at either end blocks nothing and
// is dropped, and so is one from an issue to itself, which a match can produce.
func (f *Filer) linkDrafts(ctx context.Context, drafts []issue.Draft, stood []Standing, external map[int]github.Issue) error {
	var links []Link
	for k, d := range drafts {
		this := stood[k].Issue
		for _, a := range d.After {
			links = append(links, Link{this, stood[a-1].Issue})
		}
		for _, n := range d.BlockedBy {
			links = append(links, Link{this, external[n]})
		}
		for _, n := range d.Blocks {
			links = append(links, Link{external[n], this})
		}
	}
	return f.ApplyLinks(ctx, links)
}

func (f *Filer) ApplyLinks(ctx context.Context, links []Link) error {
	links = slices.DeleteFunc(links, func(l Link) bool {
		return l.Waiting.ID == l.Blocker.ID || l.Waiting.State != "open" || l.Blocker.State != "open"
	})
	seen := map[[2]int64]bool{}
	links = slices.DeleteFunc(links, func(l Link) bool {
		key := [2]int64{l.Waiting.ID, l.Blocker.ID}
		repeat := seen[key]
		seen[key] = true
		return repeat
	})

	prior := map[int64][]github.Issue{}
	for _, l := range links {
		if err := f.AddLinks(ctx, []Link{l}, prior); err != nil {
			return err
		}
		// GitHub may not show an earlier write to the next reachability walk.
		prior[l.Waiting.ID] = append(prior[l.Waiting.ID], l.Blocker)
	}
	// An accepted write is not proof of a link.
	for _, l := range links {
		linked, err := f.Linked(ctx, l)
		if err != nil {
			return err
		}
		if !linked {
			return fmt.Errorf("#%d is not yet recorded as blocked by #%d", l.Waiting.Number, l.Blocker.Number)
		}
	}
	return nil
}

// Linked reports whether GitHub records l. Issue IDs are compared, since a
// blocker may be another repository's issue with the same number.
func (f *Filer) Linked(ctx context.Context, l Link) (bool, error) {
	blockers, err := f.gh.BlockedBy(ctx, l.Waiting.Number)
	return slices.ContainsFunc(blockers, func(b github.Issue) bool { return b.ID == l.Blocker.ID }), err
}

// AddLinks checks the whole set before writing any link. Its checks include
// earlier proposed links, even while GitHub's reads lag a write.
func (f *Filer) AddLinks(ctx context.Context, links []Link, prior map[int64][]github.Issue) error {
	pending, err := f.planLinks(ctx, links, prior)
	if err != nil {
		return err
	}
	for _, l := range pending {
		// checkLink observes any write from an earlier pass.
		err := f.gh.AddBlockedBy(ctx, l.Waiting.Number, l.Blocker.ID)
		f.writes.Add(1) // The link may have landed even if the response was lost.
		if err != nil {
			if !github.IsRefused(err) {
				return err
			}
			// A racing write may have installed the link or used the last place.
			blockers, readErr := f.gh.BlockedBy(ctx, l.Waiting.Number)
			if readErr != nil {
				return readErr
			}
			settled, capacityErr := f.linkCapacity(l, blockers, nil)
			if settled {
				continue
			}
			if capacityErr != nil {
				return capacityErr
			}
			return Refusal(fmt.Sprintf("#%d cannot be recorded as blocked by #%d: GitHub refused the link (%d blockers, limit %d): %v",
				l.Waiting.Number, l.Blocker.Number, len(blockers), issues.RelationLimit, err))
		}
	}
	return nil
}

func (f *Filer) planLinks(ctx context.Context, links []Link, prior map[int64][]github.Issue) ([]Link, error) {
	var pending []Link
	planned := make(map[int64][]github.Issue, len(prior))
	for id, blockers := range prior {
		planned[id] = slices.Clone(blockers)
	}
	for _, l := range links {
		add, err := f.checkLink(ctx, l, planned)
		if err != nil {
			return nil, err
		}
		if add {
			pending = append(pending, l)
			planned[l.Waiting.ID] = append(planned[l.Waiting.ID], l.Blocker)
		}
	}
	return pending, nil
}

func (f *Filer) checkLink(ctx context.Context, l Link, prior map[int64][]github.Issue) (bool, error) {
	blockers, err := f.gh.BlockedBy(ctx, l.Waiting.Number)
	if err != nil {
		return false, err
	}
	if settled, err := f.linkCapacity(l, blockers, prior[l.Waiting.ID]); settled || err != nil {
		return false, err
	}
	what := fmt.Sprintf("#%d cannot be recorded as blocked by #%d", l.Waiting.Number, l.Blocker.Number)
	cycle, err := f.reaches(ctx, l.Blocker, l.Waiting, prior)
	if err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	if cycle {
		return false, Refusal(fmt.Sprintf("%s: it would close a cycle, since #%d already waits on #%d, directly or through an epic", what, l.Blocker.Number, l.Waiting.Number))
	}
	return true, nil
}

// linkCapacity counts the full relation, including closed blockers and earlier
// additions that may be absent from the live read. A visible addition counts
// only once.
func (f *Filer) linkCapacity(l Link, blockers, prior []github.Issue) (bool, error) {
	var relations []issues.IssueRef
	for _, b := range slices.Concat(blockers, prior) {
		r := issue.Ref(f.gh, b)
		if !slices.Contains(relations, r) {
			relations = append(relations, r)
		}
	}
	settled, fits := issues.RelationCapacity(relations, issue.Ref(f.gh, l.Blocker), issues.RelationLimit)
	if !fits {
		return false, Refusal(fmt.Sprintf("#%d cannot be recorded as blocked by #%d: %d blockers, limit %d",
			l.Waiting.Number, l.Blocker.Number, len(relations), issues.RelationLimit))
	}
	return settled, nil
}

// RemoveLink removes l unless GitHub no longer records it, which detects a
// repeat.
func (f *Filer) RemoveLink(ctx context.Context, l Link) error {
	if linked, err := f.Linked(ctx, l); err != nil || !linked {
		return err
	}
	if err := f.gh.RemoveBlockedBy(ctx, l.Waiting.Number, l.Blocker.ID); err != nil {
		return err
	}
	// A cycle check that still saw the link would refuse a valid one.
	linked, err := f.Linked(ctx, l)
	if err == nil && linked {
		err = fmt.Errorf("#%d is still recorded as blocked by #%d", l.Waiting.Number, l.Blocker.Number)
	}
	return err
}

// reaches walks the open waits of from, including inherited blockers, epic
// sub-issues, earlier batch links and recorded waits that GitHub's dependency
// read may omit while it catches up.
func (f *Filer) reaches(ctx context.Context, from, target github.Issue, prior map[int64][]github.Issue) (bool, error) {
	byID := map[int64]github.Issue{from.ID: from}
	memo := map[int]issue.Ancestor{}
	return issues.Reaches(from.ID, target.ID, func(id int64) ([]int64, error) {
		i := byID[id]
		node, ok := memo[i.Number]
		var err error
		if !ok {
			node.Issue, node.Blockers, err = f.gh.IssueGraph(ctx, i.Number)
			if err != nil && !github.IsNotFound(err) {
				return nil, err
			}
		}
		if err != nil || node.Issue.ID != id {
			return nil, Refusal(fmt.Sprintf("cannot check the open blockers of #%d (issue ID %d) in this repository", i.Number, id))
		}
		memo[i.Number] = node
		ancestors, err := f.Lineage(ctx, node.Issue.Parent, memo)
		if err != nil {
			return nil, err
		}
		blockers := slices.Concat(node.Blockers, prior[id])
		for _, a := range ancestors {
			blockers = append(blockers, a.Blockers...)
		}
		if node.Issue.State == "open" && issue.IsParent(node.Issue) {
			children, err := f.gh.SubIssues(ctx, i.Number)
			if err != nil {
				return nil, err
			}
			blockers = append(blockers, slices.DeleteFunc(children, func(child github.Issue) bool { return child.State != "open" })...)
		}
		// GitHub's read can omit a wait kindling recorded, so the recorded
		// waits still held count too. A recorded blocker that is not open is
		// dropped, as GitHub's read would have dropped it.
		doc, err := f.store.Load(i.Number)
		if err != nil {
			return nil, err
		}
		for _, n := range doc.Ledger.HeldBlockers() {
			if slices.ContainsFunc(blockers, func(b github.Issue) bool { return b.Number == n }) {
				continue
			}
			b, err := f.recorded(ctx, n)
			if err != nil {
				return nil, fmt.Errorf("read recorded blocker #%d of #%d: %w", n, i.Number, err)
			}
			if b.State == "open" {
				blockers = append(blockers, b)
			}
		}
		for _, w := range doc.Ledger.DeliveryWaits {
			b, err := f.DeliveryBlocker(ctx, w)
			if err != nil {
				return nil, err
			}
			if b.State == "open" {
				blockers = append(blockers, b)
			}
		}
		var ids []int64
		seen := map[int64]bool{}
		for _, b := range blockers {
			if !seen[b.ID] {
				seen[b.ID] = true
				ids = append(ids, b.ID)
				byID[b.ID] = b
			}
		}
		return ids, nil
	})
}
