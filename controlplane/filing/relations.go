package filing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane/dependency"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
)

// draftRelations is saved before filing writes. A parent draft's number is
// filled in after the keyed creates and matches have standing issue numbers.
type draftRelations struct {
	Parent          github.IssueRef     `json:"parent,omitzero"`
	ParentDraft     string              `json:"parent_draft,omitempty"`
	After           []string            `json:"after,omitempty"`
	BlockedBy       []int               `json:"blocked_by,omitempty"`
	Blocks          []int               `json:"blocks,omitempty"`
	Resolved        bool                `json:"resolved,omitempty"`
	ParentObserved  bool                `json:"parent_observed,omitempty"`
	ParentRejection *placementRejection `json:"parent_rejection,omitempty"`
}

type placementRejection struct {
	github.RelationRejection
	Members     []issues.IssueRef `json:"members,omitempty"` // Membership observed before a capacity refusal.
	LastRemoval string            `json:"last_removal,omitempty"`
}

func (d Draft) validateRelations(earlier map[string]string) string {
	switch {
	case d.Parent < 0:
		return "The parent must be an issue number."
	case d.Parent != 0 && d.ParentDraft != "":
		return "Choose either a named parent or a parent draft."
	case d.ParentDraft != "" && earlier[d.ParentDraft] != "epic":
		return fmt.Sprintf("Parent draft %s must name an earlier epic.", field.CodeSpan(d.ParentDraft))
	}
	for _, key := range d.After {
		if earlier[key] == "" {
			return fmt.Sprintf("The wait on %s must name an earlier draft.", field.CodeSpan(key))
		}
	}
	for _, n := range slices.Concat(d.BlockedBy, d.Blocks) {
		if n <= 0 {
			return "Every dependency must name a positive issue number."
		}
	}
	return ""
}

func (p *pass) localRef(number int) github.IssueRef {
	return github.IssueRef{Repository: p.filer.store.Identity().Repository, Number: number}
}

func (p *pass) defaultParent(ctx context.Context) (github.IssueRef, error) {
	parent, err := p.filer.gh.IssueParent(ctx, p.batch.Home)
	if err != nil {
		return github.IssueRef{}, fmt.Errorf("read default parent of #%d: %w", p.batch.Home, err)
	}
	return p.epicDefault(ctx, parent)
}

func (p *pass) epicDefault(ctx context.Context, parent github.IssueRef) (github.IssueRef, error) {
	if parent.Number == 0 || !strings.EqualFold(parent.Repository, p.localRef(0).Repository) {
		return github.IssueRef{}, nil
	}
	if _, why, err := p.openEpic(ctx, parent.Number); why != "" || err != nil {
		return github.IssueRef{}, err
	}
	return parent, nil
}

func (p *pass) openEpic(ctx context.Context, number int) (github.Issue, string, error) {
	item, err := p.filer.cache.RefreshIssue(ctx, number)
	if errors.Is(err, github.ErrNotFound) || err == nil && (item.State != "OPEN" || !strings.EqualFold(item.Type, issues.EpicType)) {
		return item, fmt.Sprintf("Parent #%d must be an open epic.", number), nil
	}
	return item, "", err
}

func (p *pass) planRelations(ctx context.Context, draft Draft, parent github.IssueRef, standing map[string]int) (draftRelations, string, error) {
	plan := draftRelations{
		Parent:      parent,
		ParentDraft: draft.ParentDraft,
		After:       draft.After,
		BlockedBy:   draft.BlockedBy,
		Blocks:      draft.Blocks,
	}
	switch {
	case draft.Parent != 0:
		plan.Parent = p.localRef(draft.Parent)
	case draft.ParentDraft != "":
		plan.Parent = github.IssueRef{}
		if n := standing[draft.ParentDraft]; n != 0 {
			plan.Parent = p.localRef(n)
		}
	}
	if plan.Parent.Number != 0 && (draft.Parent != 0 || draft.ParentDraft != "") {
		if _, why, err := p.openEpic(ctx, plan.Parent.Number); why != "" || err != nil {
			return plan, why, err
		}
	}
	for _, n := range slices.Concat(draft.BlockedBy, draft.Blocks) {
		item, err := p.filer.cache.RefreshIssue(ctx, n)
		switch {
		case errors.Is(err, github.ErrNotFound):
			return plan, fmt.Sprintf("Draft %s names missing dependency issue #%d.", field.CodeSpan(draft.Key), n), nil
		case err != nil:
			return plan, "", err
		case item.State == "OPEN":
		case item.State == "CLOSED" && item.StateReason == "COMPLETED" && !slices.Contains(draft.Blocks, n):
			// A completed prerequisite satisfies the requested wait.
		default:
			return plan, fmt.Sprintf("Draft %s names dependency issue #%d, which is not open and cannot satisfy the wait.", field.CodeSpan(draft.Key), n), nil
		}
	}
	return plan, "", nil
}

func (plan draftRelations) candidates(corpus []candidate, epic bool, standing map[string]int) []issues.Issue {
	excluded := map[int]bool{plan.Parent.Number: true}
	for _, key := range plan.After {
		excluded[standing[key]] = true
	}
	for _, n := range slices.Concat(plan.BlockedBy, plan.Blocks) {
		excluded[n] = true
	}
	var result []issues.Issue
	for _, c := range corpus {
		if c.epic == epic && !excluded[c.Number] {
			result = append(result, c.Issue)
		}
	}
	return result
}

type filingLink struct {
	dependency.Link
	Settled  bool `json:"settled,omitempty"`
	Verified bool `json:"verified,omitempty"`
}

// resolveStanding checkpoints the numbers for this batch's placements and
// edges before mutating any relationship. Duplicate numbers can result from
// matches, so resolve self-links and repeated links here.
func (p *pass) resolveStanding(ctx context.Context) error {
	seen := make(map[[2]int]bool, len(p.Links))
	for _, link := range p.Links {
		seen[[2]int{link.Waiting, link.Blocker}] = true
	}
	add := func(waiting, blocker int) {
		if waiting == 0 || blocker == 0 || waiting == blocker || seen[[2]int{waiting, blocker}] {
			return
		}
		seen[[2]int{waiting, blocker}] = true
		p.Links = append(p.Links, filingLink{Link: dependency.Link{Waiting: waiting, Blocker: blocker}})
	}
	var changed bool
	var legacyParent *github.IssueRef
	for _, draft := range p.batch.Drafts {
		rec := p.Drafts[draft.Key]
		if rec.Standing == 0 {
			continue
		}
		if rec.Relations == nil {
			if rec.ParentSettled || rec.Match != 0 {
				continue
			}
			if legacyParent == nil {
				parent, err := p.epicDefault(ctx, p.Parent)
				if err != nil {
					return err
				}
				legacyParent = &parent
			}
			rec.Relations = &draftRelations{Parent: *legacyParent}
		}
		plan := rec.Relations
		if plan.Resolved {
			continue
		}
		if plan.ParentDraft != "" {
			parent := p.Drafts[plan.ParentDraft]
			if parent.Standing != 0 {
				plan.Parent = p.localRef(parent.Standing)
			}
		}
		for _, key := range plan.After {
			add(rec.Standing, p.Drafts[key].Standing)
		}
		for _, n := range plan.BlockedBy {
			add(rec.Standing, n)
		}
		for _, n := range plan.Blocks {
			add(n, rec.Standing)
		}
		plan.Resolved, changed = true, true
	}
	if changed {
		return p.save(ctx, Filing, "")
	}
	return nil
}

func (p *pass) settleLinks(ctx context.Context) (string, error) {
	graph := dependency.Graph{
		Repository: p.localRef(0).Repository,
		Read:       p.filer.cache.RefreshIssue,
		Add:        p.filer.gh.AddBlockedBy,
	}
	prior := make(map[int][]issues.IssueRef)
	for i := range p.Links {
		link := &p.Links[i]
		if !link.Settled {
			open, why, err := p.openEndpoints(ctx, link.Link)
			if why != "" || err != nil {
				return why, err
			}
			if open {
				linked, why, err := graph.Ensure(ctx, &link.Link, prior, func() error {
					return p.save(ctx, Filing, "")
				})
				switch {
				case why != "" || err != nil:
					return why, err
				case !linked:
					return "", fmt.Errorf("dependency of #%d on #%d is not yet visible", link.Waiting, link.Blocker)
				}
				link.Verified = true
				p.filer.cache.InvalidateIssue(link.Waiting)
			}
			link.Settled = true
			if err := p.save(ctx, Filing, ""); err != nil {
				return "", err
			}
		}
		if link.Verified {
			prior[link.Waiting] = append(prior[link.Waiting], p.localRef(link.Blocker))
		}
	}
	return "", nil
}

func (p *pass) openEndpoints(ctx context.Context, link dependency.Link) (bool, string, error) {
	for _, n := range []int{link.Waiting, link.Blocker} {
		item, err := p.filer.cache.RefreshIssue(ctx, n)
		if errors.Is(err, github.ErrNotFound) {
			return false, fmt.Sprintf("Cannot link #%d to #%d. Issue #%d is missing.", link.Waiting, link.Blocker, n), nil
		}
		if err != nil || item.State != "OPEN" {
			return false, "", err
		}
	}
	return true, "", nil
}
