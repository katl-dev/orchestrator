package filing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

var ErrSplitPending = errors.New("waiting for epic split placement")

func completedEpicSplit(d *issue.Document, batch store.Batch, epic int, key string) bool {
	for i := range d.CompletedEpicSplits {
		p := &d.CompletedEpicSplits[i]
		if p.BelongsTo(batch.Source, batch.Key) && !p.Refused && p.Epic == epic && p.Key == key {
			return true
		}
	}
	return false
}

// SplitParents retains the original ancestry while a new group is unattached
// or its attachment has not been verified by the filing.
func SplitParents(st interface {
	EpicSplits() (map[int]*issue.EpicSplit, error)
},
) (map[int]int, error) {
	splits, err := st.EpicSplits()
	if err != nil {
		return nil, err
	}
	parents := map[int]int{}
	for _, p := range splits {
		for _, n := range p.Numbers {
			parents[n] = p.Epic
		}
	}
	return parents, nil
}

func (f *Filer) splitDepth(ctx context.Context, i github.Issue, path []int) (int, error) {
	if !strings.EqualFold(f.gh.RepositoryOf(i), f.repo()) || slices.Contains(path, i.Number) || len(path) > issues.NestingLimit {
		return -1, nil
	}
	children, err := f.gh.SubIssues(ctx, i.Number)
	if err != nil {
		return 0, err
	}
	depth := 0
	for _, child := range children {
		d, err := f.splitDepth(ctx, child, append(slices.Clone(path), i.Number))
		if err != nil || d < 0 {
			return -1, err
		}
		depth = max(depth, d+1)
	}
	return depth, nil
}

func (f *Filer) splitSnapshot(ctx context.Context, home, epic, pending int, members []github.Issue) (issues.SplitSnapshot, string, error) {
	snap := issues.SplitSnapshot{
		Home:            home,
		PendingChild:    issues.IssueRef{Repository: f.repo(), Number: pending},
		RequiredSection: issue.DoneWhenName,
		BatchCap:        f.config().Limits.FiledDrafts,
		ChildLimit:      f.childLimit(),
	}
	var b strings.Builder
	for n := epic; n != 0; {
		i, err := f.gh.Issue(ctx, n)
		if err != nil {
			return snap, "", err
		}
		ref := issue.Ref(f.gh, i)
		if slices.Contains(snap.EpicPath, ref) || len(snap.EpicPath) > issues.NestingLimit {
			return snap, "", Refusal("The epic's ancestry is cyclic or too deep.")
		}
		if n == epic {
			if !issue.IsEpic(i) || i.State != "open" {
				return snap, "", Refusal("The full parent is not an open epic.")
			}
			title, _ := f.render(i.User.Login, i.Title)
			body, _ := f.render(i.User.Login, i.Body)
			fmt.Fprintf(&b, "Epic #%d: %s\n%s\n", n, title, body)
		}
		snap.EpicPath = append(snap.EpicPath, ref)
		n = f.gh.ParentOf(i)
		if n == 0 && i.ParentURL != "" {
			return snap, "", Refusal("Cannot establish the epic's complete local ancestry.")
		}
	}
	slices.Reverse(snap.EpicPath)
	fmt.Fprintf(&b, "\nHome issue: #%d. Pending child: #%d. Required outcome section: %s. Draft cap: %d.\nDirect children (including closed):\n", home, pending, issue.DoneWhenName, snap.BatchCap)
	prs, err := f.openPRs(ctx)
	if err != nil {
		return snap, "", err
	}
	doc, err := f.store.Load(home)
	if err != nil {
		return snap, "", err
	}
	keep := map[int]bool{home: true}
	if b := doc.ReplacementBatch; b.Pending() {
		for _, d := range b.Drafts() {
			keep[doc.Filed[home][d.FilingKey()]] = true
		}
	}
	for _, listed := range members {
		m := issues.SplitMember{Issue: issue.Ref(f.gh, listed), Closed: listed.State == "closed"}
		i := listed
		if strings.EqualFold(m.Issue.Repository, f.repo()) {
			var err error
			i, err = f.gh.Issue(ctx, listed.Number)
			if err != nil {
				return snap, "", err
			}
			m.Parent = issues.IssueRef{Repository: f.repo(), Number: f.gh.ParentOf(i)}
			m.Closed = i.State == "closed"
			m.Movable = !keep[i.Number] && i.PullRequest == nil && m.Parent.Number == epic && f.selects(i) && !issue.Held(i, prs[i.Number])
			if m.Movable {
				m.SubtreeDepth, err = f.splitDepth(ctx, i, nil)
				if err != nil {
					return snap, "", err
				}
				m.Movable = m.SubtreeDepth >= 0 && m.SubtreeDepth <= issues.NestingLimit-len(snap.EpicPath)-1
			}
		}
		title, _ := f.render(i.User.Login, i.Title)
		fmt.Fprintf(&b, "- %s#%d (%s, movable=%t, subtree depth=%d): %s\n", m.Issue.Repository, i.Number, i.State, m.Movable, m.SubtreeDepth, title)
		snap.Members = append(snap.Members, m)
	}
	return snap, b.String(), nil
}

func (f *Filer) requestEpicSplit(ctx context.Context, batch store.Batch, drafts []issue.Draft, stood []Standing, resolved []*github.Issue, k, epic int, members []github.Issue) error {
	if batch.Home == 0 {
		// Repository review drafts have no named parent or home. They cannot
		// normally encounter a full epic.
		return Refusal("A repository filing has no home issue for an epic split.")
	}
	snap, brief, err := f.splitSnapshot(ctx, batch.Home, epic, stood[k].Issue.Number, members)
	if err != nil {
		return err
	}
	p := &issue.EpicSplit{Source: batch.Source, Batch: batch.Key, Key: drafts[k].FilingKey(), Epic: epic, Snapshot: snap, Numbers: map[string]int{}}
	var pending strings.Builder
	places := 0
	for j, st := range stood {
		placement := issue.EpicPlacement{Key: drafts[j].FilingKey(), Child: st.Issue.Number, Matched: st.Matched}
		if resolved[j] != nil && !st.Matched {
			placement.Parent = resolved[j].Number
		}
		if placement.Parent == epic {
			i, err := f.gh.Issue(ctx, placement.Child)
			if err != nil {
				return err
			}
			if f.gh.ParentOf(i) == 0 && i.ParentURL == "" {
				places++
				fmt.Fprintf(&pending, "- #%d %s\n", placement.Child, drafts[j].Title)
			}
		}
		p.Placements = append(p.Placements, placement)
	}
	p.Brief = fmt.Sprintf("Group the full epic for the pending filing. /work is the default branch, read-only. Places needed by this batch: %d.\nPending work:\n%s\nCurrent draft: %s\n%s\n\n%s", places, pending.String(), drafts[k].Title, drafts[k].Body, brief)
	if err := f.store.Edit(batch.Home, func(d *issue.Document) { d.EpicSplit = p }); err != nil {
		return err
	}
	f.wake(batch.Home)
	return ErrSplitPending
}

// finishAbandonedSplit verifies the saved hierarchy without placing the old
// batch's pending child. The caller holds placementMu.
func (f *Filer) finishAbandonedSplit(ctx context.Context, home int, p *issue.EpicSplit) error {
	batch := store.Batch{Source: p.Source, Home: home, Key: p.Batch}
	applyErr := f.applyEpicSplit(ctx, batch, p)
	// Applying the split reactivates the old batch to bind its groups.
	// Restore its refusal on every exit so resync can retire its drafts
	// under the usual hold rules. A repeat can register the groups again.
	if err := f.store.RefuseFiling(batch); err != nil {
		return err
	}
	if applyErr != nil {
		var rejected Refusal
		if errors.As(applyErr, &rejected) {
			return Refusal(fmt.Sprintf("The partly applied epic split of #%d at epic #%d could not be finished: %s", home, p.Epic, rejected))
		}
		return applyErr
	}
	// Verified groups need reconciliation even with only closed children.
	// Joining again is a no-op. Until archival, the split excludes closure.
	if err := f.store.JoinEpics(p.Attached); err != nil {
		return err
	}
	// A repeat finds no active split for this batch after archival.
	_, err := f.store.Update(home, func(d *issue.Document) bool {
		if !d.EpicSplit.BelongsTo(batch.Source, batch.Key) {
			return false
		}
		d.ArchiveEpicSplit(false)
		return true
	})
	return err
}

func (f *Filer) applyEpicSplit(ctx context.Context, batch store.Batch, p *issue.EpicSplit) error {
	if !p.Applying {
		members, err := f.gh.SubIssues(ctx, p.Epic)
		if err != nil {
			return err
		}
		pending := issues.IssueRef{Number: p.Snapshot.PendingChild.Number, Repository: f.repo()}
		settled, fits := issues.RelationCapacity(issue.Refs(f.gh, members), pending, f.childLimit())
		if settled || fits {
			return nil
		}
		if p.Failure != "" {
			return Refusal(p.Failure)
		}
		if len(p.Groups) == 0 {
			return ErrSplitPending
		}
		snap, _, err := f.splitSnapshot(ctx, batch.Home, p.Epic, p.Snapshot.PendingChild.Number, members)
		if err != nil {
			return err
		}
		plan, err := issues.ValidateEpicSplit(snap, p.Groups)
		if err != nil {
			return Refusal(err.Error())
		}
		p.Plan, p.Applying = plan, true
		if err := f.store.Edit(batch.Home, func(d *issue.Document) { d.EpicSplit = p }); err != nil {
			return err
		}
	}
	all, err := f.gh.Items(ctx, time.Time{})
	if err != nil {
		return err
	}
	known := map[int]github.Issue{}
	for _, i := range all {
		if i.PullRequest == nil {
			known[i.Number] = i
		}
	}
	filed := f.FiledFor(batch.Source, known)
	prs, err := f.openPRs(ctx)
	if err != nil {
		return err
	}
	doc, err := f.store.Load(batch.Home)
	if err != nil {
		return err
	}
	replacement := doc.ReplacementBatch
	for _, group := range p.Groups {
		key := p.GroupKey(group.Key)
		if err := f.store.RegisterFiling(batch, []store.Endpoint{{Key: key, Epic: true}}); err != nil {
			return err
		}
		i := filed[key]
		if n := p.Numbers[group.Key]; n != 0 {
			i, err = f.gh.Issue(ctx, n)
		} else if i.Number == 0 {
			note := fmt.Sprintf("_Opened by kindling to group work under #%d._", p.Epic)
			draft := issue.Draft{Key: group.Key, OriginKey: key, Title: group.Title, Body: group.Body, Kind: issue.DraftEpic, Distinct: true}
			create := func(ctx context.Context) (github.Issue, error) { return f.Create(ctx, batch.Source, note, draft) }
			if replacement.Pending() && replacement.Key == batch.Key {
				i, err = f.createReplacementIssue(ctx, batch, key, draft.Title, create)
			} else {
				i, err = create(ctx)
			}
		}
		if err != nil {
			if github.IsRefused(err) || github.IsNotFound(err) {
				return Refusal(err.Error())
			}
			return err
		}
		if err := f.store.RegisterFiling(batch, []store.Endpoint{{Key: key, Number: i.Number, Epic: true}}); err != nil {
			return err
		}
		p.Numbers[group.Key] = i.Number
		if err := f.store.Edit(batch.Home, func(d *issue.Document) { d.EpicSplit = p }); err != nil {
			return err
		}
		// Members must move before their new group takes a place at the epic.
		current, err := f.gh.Issue(ctx, i.Number)
		if github.IsNotFound(err) {
			return Refusal(fmt.Sprintf("Split group #%d no longer exists.", i.Number))
		}
		if err != nil {
			return err
		}
		if !issue.IsEpic(current) || current.State != "open" {
			return Refusal(fmt.Sprintf("Split group #%d is not an open epic.", current.Number))
		}
		if parent := f.gh.ParentOf(current); (parent != 0 && parent != p.Epic) || (parent == 0 && current.ParentURL != "") {
			return Refusal(fmt.Sprintf("Split group #%d has an unexpected parent.", i.Number))
		}
		for _, move := range p.Plan.Moves {
			if move.GroupKey != group.Key {
				continue
			}
			if err := f.placeSplitChild(ctx, move.Child.Number, move.OldParent.Number, i.Number, prs[move.Child.Number]); err != nil {
				return err
			}
			if !slices.Contains(p.Moved, move.Child.Number) {
				p.Moved = append(p.Moved, move.Child.Number)
				if err := f.store.Edit(batch.Home, func(d *issue.Document) { d.EpicSplit = p }); err != nil {
					return err
				}
			}
		}
		if err := f.placeSplitChild(ctx, i.Number, 0, p.Epic, nil); err != nil {
			return err
		}
		// Both ends of the membership must agree before this group is settled.
		children, err := f.gh.SubIssues(ctx, i.Number)
		if err != nil {
			return err
		}
		for _, n := range group.Members {
			if !slices.ContainsFunc(children, func(child github.Issue) bool {
				return child.Number == n && f.gh.RepositoryOf(child) == strings.ToLower(f.repo())
			}) {
				return fmt.Errorf("split group #%d does not yet list #%d", i.Number, n)
			}
		}
		members, err := f.gh.SubIssues(ctx, p.Epic)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(members, func(child github.Issue) bool { return child.ID == i.ID }) {
			return fmt.Errorf("epic #%d does not yet list group #%d", p.Epic, i.Number)
		}
		for _, child := range members {
			if strings.EqualFold(f.gh.RepositoryOf(child), f.repo()) && slices.Contains(group.Members, child.Number) {
				return fmt.Errorf("epic #%d still lists moved member #%d", p.Epic, child.Number)
			}
		}
		if !slices.Contains(p.Attached, i.Number) {
			p.Attached = append(p.Attached, i.Number)
			if err := f.store.Edit(batch.Home, func(d *issue.Document) { d.EpicSplit = p }); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f *Filer) placeSplitChild(ctx context.Context, n, old, parent int, pr *github.PR) error {
	i, err := f.gh.Issue(ctx, n)
	if github.IsNotFound(err) {
		return Refusal(fmt.Sprintf("Split child #%d no longer exists.", n))
	}
	if err != nil {
		return err
	}
	got := f.gh.ParentOf(i)
	if got == parent {
		return nil
	}
	if got != old || (got == 0 && i.ParentURL != "") {
		return Refusal(fmt.Sprintf("Split child #%d has an unexpected parent; expected #%d, found #%d.", n, old, got))
	}
	if old != 0 && (!f.selects(i) || issue.Held(i, pr) || i.PullRequest != nil) {
		return Refusal(fmt.Sprintf("Split child #%d is no longer eligible to move.", n))
	}
	if old == 0 {
		err = f.gh.AddSubIssue(ctx, parent, i.ID)
	} else {
		err = f.gh.ReplaceSubIssue(ctx, parent, i, old)
	}
	// Read back even after a refused or lost response. A repeat observes the
	// new parent and never issues another replacement for that child.
	i, readErr := f.gh.Issue(ctx, n)
	if readErr != nil {
		return readErr
	}
	got = f.gh.ParentOf(i)
	if got == parent {
		return nil
	}
	if got != old || (got == 0 && i.ParentURL != "") || github.IsRefused(err) || github.IsNotFound(err) {
		return Refusal(fmt.Sprintf("Could not move #%d from #%d to #%d (observed #%d): %v", n, old, parent, got, err))
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("#%d is not yet recorded under #%d", n, parent)
}
