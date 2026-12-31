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
	// OriginKind names the marker on an issue body that the control loop filed.
	OriginKind = "origin"
	draftKind  = "draft"
)

// LoopOrigin returns the origin key from an issue filed by the control loop.
// Only an App-authored body's footer marker is authoritative. Intake, workflow
// recovery, and the Investigator grant all rely on this check.
func LoopOrigin(issue github.Issue, app int64) (key string, ok bool) {
	if !appAuthoredIssue(issue, app) {
		return "", false
	}
	return issues.MarkerKey(issue.Body, issues.ToolPrefix, OriginKind)
}

// IssueOrigin identifies a filed issue's original draft and inherited bounds.
type IssueOrigin struct {
	Key string `json:"key"`
	issues.FilingOrigin
}

// ReadLoopOrigin reads the bounds under the same trust check as LoopOrigin.
func ReadLoopOrigin(issue github.Issue, app int64) (IssueOrigin, bool) {
	if !appAuthoredIssue(issue, app) {
		return IssueOrigin{}, false
	}
	return originMarker(issue.Body)
}

func appAuthoredIssue(issue github.Issue, app int64) bool {
	return app > 0 && issue.Author.ID == app
}

func originMarker(body string) (IssueOrigin, bool) {
	key, origin, ok := issues.ReadFilingMarker(body, issues.ToolPrefix, OriginKind)
	return IssueOrigin{Key: key, FilingOrigin: origin}, ok
}

func (o IssueOrigin) Marker() string {
	return issues.FilingMarker(issues.ToolPrefix, OriginKind, o.Key, o.FilingOrigin)
}

func (rec *draftRecord) inheritedOrigin() *issues.FilingOrigin {
	if rec.Origin != nil {
		return rec.Origin
	}
	if rec.Write != nil {
		if origin, ok := originMarker(rec.Write.Body); ok {
			return &origin.FilingOrigin
		}
	}
	return nil
}

func (p *pass) writeDraft(ctx context.Context, draft Draft, rec *draftRecord) (github.Progress, error) {
	newIssue := rec.Match == 0
	if rec.Refusal != "" {
		return github.Progress{}, nil
	}
	if rec.overLimit() || newIssue && rec.Standing != 0 {
		return github.Progress{Done: true}, nil
	}
	key := p.markerKey(draft.Key)
	kind := OriginKind
	scope := github.Scope{
		Lookup: func(ctx context.Context) ([]github.Keyed, error) {
			return p.filer.originIssues(ctx, key, rec)
		},
		Prepare: func(context.Context) error {
			if rec.Write != nil {
				return nil
			}
			// Older records may lack a write plan. An uncertain create gets
			// its lookup first, so its App marker can recover the old bounds.
			// A new POST saves this plan together with the create intent.
			return p.planWrite(draft, rec)
		},
		Create: func(ctx context.Context) (int64, error) {
			// The App-only marker lookup finds a successful POST on retry.
			var fields []github.IssueFieldValue
			if rec.Priority != "" {
				fields = append(fields, rec.priorityValue())
			}
			var milestone int
			if rec.Found != nil {
				milestone = rec.Found.Milestone
			}
			return p.filer.gh.CreateIssue(ctx, rec.Write.Title, rec.Write.Body, milestone, rec.Labels, fields)
		},
		Save: func(ctx context.Context) error {
			rec.checkpointStanding()
			return p.save(ctx, p.activeState(), "")
		},
	}
	if !newIssue {
		kind = draftKind
		scope.Lookup = func(ctx context.Context) ([]github.Keyed, error) {
			return github.MarkedComments(ctx, p.filer.comments, rec.Match, issues.ToolPrefix, draftKind)
		}
		scope.Create = func(ctx context.Context) (int64, error) {
			// A repeat finds the App's draft comment by its marker.
			return p.filer.gh.CreateComment(ctx, rec.Match, rec.Write.Body)
		}
		scope.Repeat = true
		scope.Delete = p.filer.gh.DeleteComment
	}
	if p.batch.spreadReview != "" {
		create := scope.Create
		scope.Create = func(ctx context.Context) (int64, error) {
			id, err := create(ctx)
			// The keyed save checkpoints this refusal with the write intent.
			if github.WriteRefused(err) && github.ClassifyCreate(err) == github.Refused {
				rec.Refusal = err.Error()
			}
			return id, err
		}
	}
	progress, err := rec.Create.Step(ctx, p.now, kind, key, scope)
	if newIssue && progress.Done {
		// Only comments can retire strays. The issue checkpoint is final.
		progress.After = 0
	}
	return progress, err
}

func (rec *draftRecord) checkpointStanding() {
	if rec.Create.ObjectID != 0 {
		rec.Standing = rec.Match
		if rec.Match == 0 {
			rec.Standing = int(rec.Create.ObjectID)
		}
	}
}

func (f *Filer) originIssues(ctx context.Context, key string, rec *draftRecord) ([]github.Keyed, error) {
	found, err := f.gh.AppIssuesSince(ctx, rec.Create.LookupSince())
	if err != nil {
		return nil, fmt.Errorf("look up filed issue %s: %w", key, err)
	}
	slices.SortFunc(found, func(a, b github.Issue) int { return cmp.Compare(a.Number, b.Number) })
	var objects []github.Keyed
	for _, issue := range found {
		if observed, ok := issues.MarkerKey(issue.Body, issues.ToolPrefix, OriginKind); ok && observed == key {
			// KeyedCreate adopts the earliest matching issue. A legacy intent
			// without saved bounds can recover them from that same issue.
			// Invalid bounds do not erase evidence of the keyed create.
			if len(objects) == 0 && rec.Origin == nil {
				rec.Origin = rec.inheritedOrigin()
				if origin, ok := originMarker(issue.Body); rec.Origin == nil && ok {
					rec.Origin = &origin.FilingOrigin
				}
			}
			objects = append(objects, github.Keyed{ID: int64(issue.Number), Kind: OriginKind, Key: key})
		}
	}
	return objects, nil
}

func (p *pass) planWrite(draft Draft, rec *draftRecord) error {
	title := draft.Title.Markdown()
	body := draft.Body.Markdown()
	if rec.Workflow != nil {
		body = rec.Workflow.Markdown() + body
	}
	key := p.markerKey(draft.Key)
	if rec.Match == 0 {
		if rec.Origin == nil {
			origin, err := issues.DeriveFilingOrigin(p.batch.Action, p.batch.SourceOrigin, p.batch.DivisionAllowance)
			if err != nil {
				return err
			}
			rec.Origin = &origin
		}
		origin := IssueOrigin{Key: key, FilingOrigin: *rec.Origin}
		body = p.issueBody(body, rec) + "\n\n" + origin.Marker()
	} else {
		body = fmt.Sprintf("Draft from #%d\n\n**%s**\n\n%s\n\n%s",
			p.batch.Source, title, body, issues.Marker(issues.ToolPrefix, draftKind, key))
	}
	if len(body) > github.TextLimit {
		return fmt.Errorf("assembled body exceeds %d bytes", github.TextLimit)
	}
	rec.Write = &draftWrite{Title: title, Body: body}
	return nil
}

func (p *pass) issueBody(submitted string, rec *draftRecord) string {
	var body strings.Builder
	body.WriteString(submitted)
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
		if rec.Standing == 0 || rec.Match != 0 || rec.ParentSettled {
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
