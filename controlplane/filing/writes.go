package filing

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

const (
	originKind = "origin"
	draftKind  = "draft"
)

func (p *pass) writeDraft(ctx context.Context, draft Draft, rec *draftRecord) (github.Progress, error) {
	newIssue := rec.Match == 0
	if newIssue && rec.Standing != 0 {
		return github.Progress{Done: true}, nil
	}
	key := p.markerKey(draft.Key)
	kind := originKind
	scope := github.Scope{
		Lookup: func(ctx context.Context) ([]github.Keyed, error) {
			found, err := p.filer.gh.AppIssuesSince(ctx, rec.Create.IssueLookupSince())
			if err != nil {
				return nil, fmt.Errorf("look up filed issue %s: %w", key, err)
			}
			slices.SortFunc(found, func(a, b github.Issue) int { return cmp.Compare(a.Number, b.Number) })
			var objects []github.Keyed
			for _, issue := range found {
				if marker, ok := issues.MarkerKey(issue.Body, issues.ToolPrefix, originKind); ok && marker == key {
					objects = append(objects, github.Keyed{ID: int64(issue.Number), Kind: originKind, Key: key})
				}
			}
			return objects, nil
		},
		Create: func(ctx context.Context) (int64, error) {
			// The App-only marker lookup finds a successful POST on retry.
			body := p.issueBody(draft, rec) + "\n\n" + issues.Marker(issues.ToolPrefix, originKind, key)
			return p.filer.gh.CreateIssue(ctx, draft.Title.Markdown(), body, rec.Labels)
		},
		Save: func(ctx context.Context) error {
			if rec.Create.ObjectID != 0 {
				rec.Standing = rec.Match
				if newIssue {
					rec.Standing = int(rec.Create.ObjectID)
				}
			}
			return p.save(ctx, p.activeState(), "")
		},
	}
	if !newIssue {
		kind = draftKind
		scope.Lookup = func(ctx context.Context) ([]github.Keyed, error) {
			return p.lookupComments(ctx, rec.Match, key)
		}
		scope.Create = func(ctx context.Context) (int64, error) {
			// A repeat finds the App's draft comment by its marker.
			body := fmt.Sprintf("Draft from #%d\n\n**%s**\n\n%s\n\n%s",
				p.batch.Source, draft.Title.Markdown(), draft.Body.Markdown(), issues.Marker(issues.ToolPrefix, draftKind, key))
			return p.filer.gh.CreateComment(ctx, rec.Match, body)
		}
		scope.Repeat = true
		scope.Delete = p.filer.gh.DeleteComment
	}
	progress, err := rec.Create.Step(ctx, p.now, kind, key, scope)
	if newIssue && progress.Done {
		// Only comments can retire strays. The issue checkpoint is final.
		progress.After = 0
	}
	return progress, err
}

// Deliberate duplication: github.MarkedComments, decisions.post and
// scope.postStrayNotice also look up keyed comment footers. Share the lookup
// when #745 moves the callers and preserves their respective scopes.
func (p *pass) lookupComments(ctx context.Context, number int, key string) ([]github.Keyed, error) {
	app, err := p.filer.gh.AppAccountID(ctx)
	if err != nil {
		return nil, err
	}
	comments, err := p.filer.gh.IssueComments(ctx, number)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(comments, func(a, b github.Comment) int { return cmp.Compare(a.ID, b.ID) })
	var objects []github.Keyed
	for _, comment := range comments {
		if comment.Author.ID != app {
			continue
		}
		if marker, ok := issues.MarkerKey(comment.Body, issues.ToolPrefix, draftKind); ok && marker == key {
			objects = append(objects, github.Keyed{ID: comment.ID, Kind: draftKind, Key: key})
		}
	}
	return objects, nil
}

func (p *pass) issueBody(draft Draft, rec *draftRecord) string {
	var body strings.Builder
	body.WriteString(draft.Body.Markdown())
	for _, reason := range rec.Reasons {
		switch reason.Choice {
		case issues.ChoiceDistinct:
			fmt.Fprintf(&body, "\n\nDistinct from #%d. %s", reason.Number, reason.Reason)
		case issues.ChoiceUnrelated:
			fmt.Fprintf(&body, "\n\nUnrelated to #%d. %s", reason.Number, reason.Reason)
		}
	}
	if rec.Resembles != 0 {
		fmt.Fprintf(&body, "\n\nResembles closed issue #%d.", rec.Resembles)
	}
	fmt.Fprintf(&body, "\n\nFiled from #%d.", p.batch.Source)
	return body.String()
}

func (p *pass) settleParents(ctx context.Context) error {
	for _, draft := range p.batch.Drafts {
		rec := p.Drafts[draft.Key]
		if rec.Match != 0 || rec.ParentSettled {
			continue
		}
		if p.Parent.Number != 0 {
			if err := p.settleParent(ctx, rec.Standing); err != nil {
				return err
			}
		}
		rec.ParentSettled = true
		if err := p.save(ctx, Filing, ""); err != nil {
			return err
		}
	}
	return nil
}

func (p *pass) settleParent(ctx context.Context, child int) error {
	parent, err := p.filer.gh.IssueParent(ctx, child)
	if err != nil || parent.Number != 0 {
		return err
	}
	// The initial read finds a link whose checkpoint was lost. GitHub
	// refuses to replace a parent that appeared between the read and write.
	if err := p.filer.gh.AddSubIssue(ctx, p.Parent, child); err != nil {
		return fmt.Errorf("add #%d under %s#%d: %w", child, p.Parent.Repository, p.Parent.Number, err)
	}
	parent, err = p.filer.gh.IssueParent(ctx, child)
	if err != nil {
		return err
	}
	if parent.Number == 0 {
		return fmt.Errorf("parent of #%d is not visible after linking", child)
	}
	return nil
}
