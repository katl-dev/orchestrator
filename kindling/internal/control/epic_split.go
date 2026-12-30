package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/roles"
)

var errEpicSplitPending = errors.New("waiting for epic split placement")

func splitBelongsTo(p *issue.EpicSplit, batch store.Batch) bool {
	return p != nil && p.Source == batch.Source && p.Batch == batch.Key
}

func completedEpicSplit(d *issue.Document, batch store.Batch, epic int, key string) bool {
	for i := range d.CompletedEpicSplits {
		p := &d.CompletedEpicSplits[i]
		if splitBelongsTo(p, batch) && !p.Refused && p.Epic == epic && p.Key == key {
			return true
		}
	}
	return false
}

// splitParents retains the original ancestry while a new group is unattached
// or its attachment has not been verified by the filing.
func splitParents(st *store.Store) (map[int]int, error) {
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

func (s *Kindling) splitDepth(ctx context.Context, i github.Issue, path []int) (int, error) {
	if !strings.EqualFold(s.gh.RepositoryOf(i), s.gh.Repo) || slices.Contains(path, i.Number) || len(path) > issues.NestingLimit {
		return -1, nil
	}
	children, err := s.gh.SubIssues(ctx, i.Number)
	if err != nil {
		return 0, err
	}
	depth := 0
	for _, child := range children {
		d, err := s.splitDepth(ctx, child, append(slices.Clone(path), i.Number))
		if err != nil || d < 0 {
			return -1, err
		}
		depth = max(depth, d+1)
	}
	return depth, nil
}

// splitOpenPRs indexes open delivery PRs by issue for split eligibility checks.
func (s *Kindling) splitOpenPRs(ctx context.Context) (map[int]*github.PR, error) {
	prs, err := s.gh.OpenPRs(ctx)
	if err != nil {
		return nil, err
	}
	return openPRByIssue(prs, s.gh.Repo), nil
}

func (s *Kindling) splitSnapshot(ctx context.Context, home, epic, pending int, members []github.Issue) (issues.SplitSnapshot, string, error) {
	snap := issues.SplitSnapshot{
		Home: home, PendingChild: issues.IssueRef{Repository: s.gh.Repo, Number: pending},
		RequiredSection: doneWhenName, BatchCap: s.config().Limits.FiledDrafts,
	}
	var b strings.Builder
	for n := epic; n != 0; {
		i, err := s.gh.Issue(ctx, n)
		if err != nil {
			return snap, "", err
		}
		ref := s.issueRef(i)
		if slices.Contains(snap.EpicPath, ref) || len(snap.EpicPath) > issues.NestingLimit {
			return snap, "", refusal("The epic's ancestry is cyclic or too deep.")
		}
		if n == epic {
			if !isEpic(i) || i.State != "open" {
				return snap, "", refusal("The full parent is not an open epic.")
			}
			title, _ := s.Render(i.User.Login, i.Title)
			body, _ := s.Render(i.User.Login, i.Body)
			fmt.Fprintf(&b, "Epic #%d: %s\n%s\n", n, title, body)
		}
		snap.EpicPath = append(snap.EpicPath, ref)
		n = s.gh.ParentOf(i)
		if n == 0 && i.ParentURL != "" {
			return snap, "", refusal("Cannot establish the epic's complete local ancestry.")
		}
	}
	slices.Reverse(snap.EpicPath)
	fmt.Fprintf(&b, "\nHome issue: #%d. Pending child: #%d. Required outcome section: %s. Draft cap: %d.\nDirect children (including closed):\n", home, pending, doneWhenName, snap.BatchCap)
	prs, err := s.splitOpenPRs(ctx)
	if err != nil {
		return snap, "", err
	}
	for _, listed := range members {
		m := issues.SplitMember{Issue: s.issueRef(listed), Closed: listed.State == "closed"}
		i := listed
		if strings.EqualFold(m.Issue.Repository, s.gh.Repo) {
			var err error
			i, err = s.gh.Issue(ctx, listed.Number)
			if err != nil {
				return snap, "", err
			}
			m.Parent = issues.IssueRef{Repository: s.gh.Repo, Number: s.gh.ParentOf(i)}
			m.Closed = i.State == "closed"
			m.Movable = i.Number != home && i.PullRequest == nil && m.Parent.Number == epic && s.Selects(i) && !issue.Held(i, prs[i.Number])
			if m.Movable {
				m.SubtreeDepth, err = s.splitDepth(ctx, i, nil)
				if err != nil {
					return snap, "", err
				}
				m.Movable = m.SubtreeDepth >= 0 && m.SubtreeDepth <= issues.NestingLimit-len(snap.EpicPath)-1
			}
		}
		title, _ := s.Render(i.User.Login, i.Title)
		fmt.Fprintf(&b, "- %s#%d (%s, movable=%t, subtree depth=%d): %s\n", m.Issue.Repository, i.Number, i.State, m.Movable, m.SubtreeDepth, title)
		snap.Members = append(snap.Members, m)
	}
	return snap, b.String(), nil
}

func (s *Kindling) requestEpicSplit(ctx context.Context, batch store.Batch, drafts []issue.Draft, stood []standing, resolved []*github.Issue, k, epic int, members []github.Issue) error {
	if batch.Home == 0 {
		// Repository review drafts have no named parent or home. They cannot
		// normally encounter a full epic.
		return refusal("A repository filing has no home issue for an epic split.")
	}
	snap, brief, err := s.splitSnapshot(ctx, batch.Home, epic, stood[k].Issue.Number, members)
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
			i, err := s.gh.Issue(ctx, placement.Child)
			if err != nil {
				return err
			}
			if s.gh.ParentOf(i) == 0 && i.ParentURL == "" {
				places++
				fmt.Fprintf(&pending, "- #%d %s\n", placement.Child, drafts[j].Title)
			}
		}
		p.Placements = append(p.Placements, placement)
	}
	p.Brief = fmt.Sprintf("Group the full epic for the pending filing. /work is the default branch, read-only. Places needed by this batch: %d.\nPending work:\n%s\nCurrent draft: %s\n%s\n\n%s", places, pending.String(), drafts[k].Title, drafts[k].Body, brief)
	if err := s.store.Edit(batch.Home, func(d *issue.Document) { d.EpicSplit = p }); err != nil {
		return err
	}
	s.sched.Add(batch.Home)
	return errEpicSplitPending
}

// epicSplitJob groups the children of a full epic for the request that filing
// staged. Filing moves them.
type epicSplitJob struct {
	cfg  func() *config.Config
	base func() string
}

func (j *epicSplitJob) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	p := o.EpicSplit
	if p == nil || p.Groups != nil || p.Failure != "" {
		return nil, nil
	}
	template, err := roles.Load("designer-split")
	if err != nil {
		return nil, err
	}
	work, err := c.Open(ctx, j.base())
	if err != nil {
		return nil, err
	}
	cfg := j.cfg()
	role := config.RoleDesigner
	rec := issue.Attempt{Role: role, Profile: jobs.Escalate(o.Ledger, role, cfg.Roles[role].Profiles, 0), Started: time.Now(), EnvID: work.EnvID(), Purpose: issue.PurposeEpicSplit}
	var groups []issues.SplitGroup
	var plan issues.SplitPlan
	read := func(run jobs.Reply) ([]string, error) {
		rec.Outcome, rec.Detail = run.Outcome, run.Detail
		if run.Outcome != "" {
			return nil, nil
		}
		if err := template.Validate(run.Result, roles.Context{DraftCap: p.Snapshot.BatchCap}); err != nil {
			return answers.Problems(err), nil
		}
		var result struct {
			Status string
			Groups []issues.SplitGroup
			Need   *answers.Need
		}
		if err := json.Unmarshal(run.Result, &result); err != nil {
			return []string{err.Error()}, nil
		}
		if result.Status == "stopped" {
			rec.Stop(answers.TranslateNeed(*result.Need))
			return nil, nil
		}
		checked, err := issues.ValidateEpicSplit(p.Snapshot, result.Groups)
		if err != nil {
			return []string{err.Error()}, nil
		}
		groups, plan = result.Groups, checked
		rec.Outcome, rec.Detail = issue.OutcomeDone, fmt.Sprintf("Group %d children into %d epics under #%d.", len(plan.Moves), len(groups), p.Epic)
		return nil, nil
	}
	turn := jobs.Turn{
		Text: p.Brief, Schema: template.Schema(),
		Instructions: &jobs.Instructions{Text: template.CommonBody + "\n\n" + template.Body, Web: template.Web},
		Timeout:      boundedTurn(template.Limits.TurnRuntime, cfg.Limits.AttemptTimeout.Duration),
	}
	err = c.WithSlot(ctx, func(slot jobs.Slot) error {
		return jobs.AskChecked(ctx, slot, work, &rec, turn, read)
	})
	if err != nil {
		if jobs.Stopping(ctx, err) {
			return nil, err
		}
		rec.Outcome, rec.Detail = issue.OutcomeFailed, err.Error()
	}
	rec.Detail = issue.OneLine(rec.Detail, 800)
	return groupedEpic{request: *p, rec: rec, groups: groups, plan: plan}, nil
}

// groupedEpic stores a grouping, or why there is none, on the request it
// answers if that is still the active one.
type groupedEpic struct {
	request issue.EpicSplit
	rec     issue.Attempt
	groups  []issues.SplitGroup
	plan    issues.SplitPlan
}

func (r groupedEpic) Apply(n int, d *issue.Document) error {
	d.CompleteAttempt(n, r.rec)
	// The home may have closed and resync archived the request while the
	// Designer ran.
	active := d.EpicSplit
	if !splitBelongsTo(active, store.Batch{Source: r.request.Source, Key: r.request.Batch}) || active.Key != r.request.Key {
		return nil
	}
	if r.rec.Outcome == issue.OutcomeDone && len(r.groups) > 0 {
		active.Groups, active.Plan = r.groups, r.plan
	} else {
		active.Failure = "Epic grouping refused: " + r.rec.Detail
	}
	return nil
}

// finishAbandonedSplit verifies the saved hierarchy without placing the old
// batch's pending child. The caller holds placementMu.
func (s *Kindling) finishAbandonedSplit(ctx context.Context, home int, p *issue.EpicSplit) error {
	batch := store.Batch{Source: p.Source, Home: home, Key: p.Batch}
	applyErr := s.applyEpicSplit(ctx, batch, p)
	// Applying the split reactivates the old batch to bind its groups.
	// Restore its refusal on every exit so resync can retire its drafts
	// under the usual hold rules. A repeat can register the groups again.
	if err := s.store.RefuseFiling(batch); err != nil {
		return err
	}
	if applyErr != nil {
		var rejected refusal
		if errors.As(applyErr, &rejected) {
			return refusal(fmt.Sprintf("The partly applied epic split of #%d at epic #%d could not be finished: %s", home, p.Epic, rejected))
		}
		return applyErr
	}
	// Verified groups need reconciliation even with only closed children.
	// Joining again is a no-op. Until archival, the split excludes closure.
	if err := s.store.JoinEpics(p.Attached); err != nil {
		return err
	}
	// A repeat finds no active split for this batch after archival.
	_, err := s.store.Update(home, func(d *issue.Document) bool {
		if !splitBelongsTo(d.EpicSplit, batch) {
			return false
		}
		d.ArchiveEpicSplit(false)
		return true
	})
	return err
}

func (s *Kindling) applyEpicSplit(ctx context.Context, batch store.Batch, p *issue.EpicSplit) error {
	if !p.Applying {
		members, err := s.gh.SubIssues(ctx, p.Epic)
		if err != nil {
			return err
		}
		pending := issues.IssueRef{Number: p.Snapshot.PendingChild.Number, Repository: s.gh.Repo}
		settled, fits := issues.RelationCapacity(s.issueRefs(members), pending)
		if settled || fits {
			return nil
		}
		if p.Failure != "" {
			return refusal(p.Failure)
		}
		if len(p.Groups) == 0 {
			return errEpicSplitPending
		}
		snap, _, err := s.splitSnapshot(ctx, batch.Home, p.Epic, p.Snapshot.PendingChild.Number, members)
		if err != nil {
			return err
		}
		plan, err := issues.ValidateEpicSplit(snap, p.Groups)
		if err != nil {
			return refusal(err.Error())
		}
		p.Plan, p.Applying = plan, true
		if err := s.store.Edit(batch.Home, func(d *issue.Document) { d.EpicSplit = p }); err != nil {
			return err
		}
	}
	all, err := s.gh.Items(ctx, time.Time{})
	if err != nil {
		return err
	}
	known := map[int]github.Issue{}
	for _, i := range all {
		if i.PullRequest == nil {
			known[i.Number] = i
		}
	}
	filed := s.filedFor(batch.Source, known)
	prs, err := s.splitOpenPRs(ctx)
	if err != nil {
		return err
	}
	for _, group := range p.Groups {
		key := p.GroupKey(group.Key)
		if err := s.store.RegisterFiling(batch, []store.Endpoint{{Key: key, Epic: true}}); err != nil {
			return err
		}
		i := filed[key]
		if n := p.Numbers[group.Key]; n != 0 {
			i, err = s.gh.Issue(ctx, n)
		} else if i.Number == 0 {
			i, err = s.createDraft(ctx, batch.Source, fmt.Sprintf("_Opened by kindling to group work under #%d._", p.Epic), issue.Draft{Key: group.Key, OriginKey: key, Title: group.Title, Body: group.Body, Kind: issue.DraftEpic, Distinct: true})
		}
		if err != nil {
			if github.IsRefused(err) || github.IsNotFound(err) {
				return refusal(err.Error())
			}
			return err
		}
		if err := s.store.RegisterFiling(batch, []store.Endpoint{{Key: key, Number: i.Number, Epic: true}}); err != nil {
			return err
		}
		p.Numbers[group.Key] = i.Number
		if err := s.store.Edit(batch.Home, func(d *issue.Document) { d.EpicSplit = p }); err != nil {
			return err
		}
		// Members must move before their new group takes a place at the epic.
		current, err := s.gh.Issue(ctx, i.Number)
		if github.IsNotFound(err) {
			return refusal(fmt.Sprintf("Split group #%d no longer exists.", i.Number))
		}
		if err != nil {
			return err
		}
		if !isEpic(current) || current.State != "open" {
			return refusal(fmt.Sprintf("Split group #%d is not an open epic.", current.Number))
		}
		if parent := s.gh.ParentOf(current); (parent != 0 && parent != p.Epic) || (parent == 0 && current.ParentURL != "") {
			return refusal(fmt.Sprintf("Split group #%d has an unexpected parent.", i.Number))
		}
		for _, move := range p.Plan.Moves {
			if move.GroupKey != group.Key {
				continue
			}
			if err := s.placeSplitChild(ctx, move.Child.Number, move.OldParent.Number, i.Number, prs[move.Child.Number]); err != nil {
				return err
			}
			if !slices.Contains(p.Moved, move.Child.Number) {
				p.Moved = append(p.Moved, move.Child.Number)
				if err := s.store.Edit(batch.Home, func(d *issue.Document) { d.EpicSplit = p }); err != nil {
					return err
				}
			}
		}
		if err := s.placeSplitChild(ctx, i.Number, 0, p.Epic, nil); err != nil {
			return err
		}
		// Both ends of the membership must agree before this group is settled.
		children, err := s.gh.SubIssues(ctx, i.Number)
		if err != nil {
			return err
		}
		for _, n := range group.Members {
			if !slices.ContainsFunc(children, func(child github.Issue) bool {
				return child.Number == n && s.gh.RepositoryOf(child) == strings.ToLower(s.gh.Repo)
			}) {
				return fmt.Errorf("split group #%d does not yet list #%d", i.Number, n)
			}
		}
		members, err := s.gh.SubIssues(ctx, p.Epic)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(members, func(child github.Issue) bool { return child.ID == i.ID }) {
			return fmt.Errorf("epic #%d does not yet list group #%d", p.Epic, i.Number)
		}
		for _, child := range members {
			if strings.EqualFold(s.gh.RepositoryOf(child), s.gh.Repo) && slices.Contains(group.Members, child.Number) {
				return fmt.Errorf("epic #%d still lists moved member #%d", p.Epic, child.Number)
			}
		}
		if !slices.Contains(p.Attached, i.Number) {
			p.Attached = append(p.Attached, i.Number)
			if err := s.store.Edit(batch.Home, func(d *issue.Document) { d.EpicSplit = p }); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Kindling) placeSplitChild(ctx context.Context, n, old, parent int, pr *github.PR) error {
	i, err := s.gh.Issue(ctx, n)
	if github.IsNotFound(err) {
		return refusal(fmt.Sprintf("Split child #%d no longer exists.", n))
	}
	if err != nil {
		return err
	}
	got := s.gh.ParentOf(i)
	if got == parent {
		return nil
	}
	if got != old || (got == 0 && i.ParentURL != "") {
		return refusal(fmt.Sprintf("Split child #%d has an unexpected parent; expected #%d, found #%d.", n, old, got))
	}
	if old != 0 && (!s.Selects(i) || issue.Held(i, pr) || i.PullRequest != nil) {
		return refusal(fmt.Sprintf("Split child #%d is no longer eligible to move.", n))
	}
	if old == 0 {
		err = s.gh.AddSubIssue(ctx, parent, i.ID)
	} else {
		err = s.gh.ReplaceSubIssue(ctx, parent, i, old)
	}
	// Read back even after a refused or lost response. A repeat observes the
	// new parent and never issues another replacement for that child.
	i, readErr := s.gh.Issue(ctx, n)
	if readErr != nil {
		return readErr
	}
	got = s.gh.ParentOf(i)
	if got == parent {
		return nil
	}
	if got != old || (got == 0 && i.ParentURL != "") || github.IsRefused(err) || github.IsNotFound(err) {
		return refusal(fmt.Sprintf("Could not move #%d from #%d to #%d (observed #%d): %v", n, old, parent, got, err))
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("#%d is not yet recorded under #%d", n, parent)
}
