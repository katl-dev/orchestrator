package filing

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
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

func (p *pass) settleTypes(ctx context.Context) (string, error) {
	for _, draft := range p.batch.Drafts {
		rec := p.Drafts[draft.Key]
		if rec.Standing == 0 || !rec.Epic || rec.TypeSettled {
			continue
		}
		issue, err := p.filer.cache.RefreshIssue(ctx, rec.Standing)
		if errors.Is(err, github.ErrNotFound) {
			return fmt.Sprintf("Issue #%d no longer stands for epic draft %s because it is missing.", rec.Standing, field.CodeSpan(draft.Key)), nil
		}
		if err != nil {
			return "", err
		}
		if !strings.EqualFold(issue.Type, issues.EpicType) {
			if rec.Match != 0 || issue.Type != "" {
				return fmt.Sprintf("Issue #%d stands for epic draft %s but no longer has the Epic type.", rec.Standing, field.CodeSpan(draft.Key)), nil
			}
			// A repeat observes the type before setting it again.
			writeErr := p.filer.gh.SetEpicType(ctx, rec.Standing)
			if writeErr != nil && !github.WriteRefused(writeErr) {
				return "", writeErr
			}
			issue, err = p.filer.cache.RefreshIssue(ctx, rec.Standing)
			if err != nil {
				return "", err
			}
			if !strings.EqualFold(issue.Type, issues.EpicType) {
				return fmt.Sprintf("GitHub did not confirm the Epic type for #%d. Verify that the App has push access and the Epic type is available.", rec.Standing), nil
			}
			p.filer.cache.InvalidateIssue(rec.Standing)
		}
		rec.TypeSettled = true
		if err := p.save(ctx, Filing, ""); err != nil {
			return "", err
		}
	}
	return "", nil
}

func (p *pass) settleParents(ctx context.Context) (bool, string, error) {
	prior := make(map[int][]issues.IssueRef)
	for _, draft := range p.batch.Drafts {
		rec := p.Drafts[draft.Key]
		if rec.Standing == 0 || rec.Match != 0 {
			continue
		}
		plan := rec.Relations
		if !rec.ParentSettled {
			full, why, err := p.placeDraft(ctx, rec.Standing, plan, prior[plan.Parent.Number])
			if errors.Is(err, github.ErrNotFound) {
				return false, fmt.Sprintf("Cannot place #%d under #%d because the child issue is missing.", rec.Standing, plan.Parent.Number), nil
			}
			if why != "" || err != nil {
				return false, why, err
			}
			if full {
				pending := PendingPlacement{DraftKey: draft.Key, Parent: plan.Parent.Number, Child: rec.Standing}
				if p.Pending == nil || *p.Pending != pending || p.row.Phase != string(Filing) {
					p.Pending = &pending
					if err := p.save(ctx, Filing, "epic placement pending"); err != nil {
						return false, "", err
					}
				}
				return true, "", nil
			}
			if p.Pending != nil && p.Pending.DraftKey == draft.Key {
				p.Pending = nil
			}
			rec.ParentSettled = true
			if err := p.save(ctx, Filing, ""); err != nil {
				return false, "", err
			}
		}
		if plan != nil && plan.ParentObserved {
			prior[plan.Parent.Number] = append(prior[plan.Parent.Number], p.localRef(rec.Standing))
		}
	}
	return false, "", nil
}

func (p *pass) placeDraft(ctx context.Context, child int, plan *draftRelations, prior []issues.IssueRef) (bool, string, error) {
	if plan.Parent.Number == 0 || plan.Parent.Number == child {
		return false, "", nil
	}
	observe := func() (bool, error) {
		parent, err := p.filer.gh.IssueParent(ctx, child)
		plan.ParentObserved = err == nil && parent.Number == plan.Parent.Number && strings.EqualFold(parent.Repository, plan.Parent.Repository)
		return parent.Number != 0, err
	}
	if attached, err := observe(); attached || err != nil {
		return false, "", err
	}
	capacity := func() (parentSpace, string, error) {
		space, why, err := p.parentCapacity(ctx, plan.Parent, child, prior)
		if rejection := plan.ParentRejection; space.full && rejection != nil &&
			(!rejection.Full || len(rejection.Members) < issues.RelationLimit || rejection.LastRemoval != space.lastRemoval) {
			// The full list takes precedence over other rejection reasons and
			// gives the next pass a baseline for detecting a freed place.
			rejection.Full = true
			rejection.Members = space.children
			rejection.LastRemoval = space.lastRemoval
			err = p.save(ctx, Filing, "")
		}
		return space, why, err
	}
	space, why, err := capacity()
	if space.full || why != "" || err != nil {
		return space.full, why, err
	}
	if plan.ParentRejection != nil && plan.ParentRejection.Full {
		changed, err := p.parentMembershipChanged(ctx, plan.Parent, space, *plan.ParentRejection)
		if err != nil {
			return false, "", err
		}
		if !changed {
			return true, "", nil
		}
		plan.ParentRejection = nil
	}
	if plan.ParentRejection == nil {
		// A repeat reads the child's parent before writing, and this add
		// cannot replace a parent that appeared after the read.
		if err := p.filer.gh.AddSubIssue(ctx, plan.Parent, child); err != nil {
			rejection := github.RejectedRelation(err)
			if rejection == nil {
				return false, "", err
			}
			plan.ParentRejection = &placementRejection{RelationRejection: *rejection}
			if rejection.Full {
				plan.ParentRejection.Members = space.children
				plan.ParentRejection.LastRemoval = space.lastRemoval
			}
			if err := p.save(ctx, Filing, ""); err != nil {
				return false, "", err
			}
		}
		if attached, err := observe(); attached || err != nil {
			return false, "", err
		}
	}
	if plan.ParentRejection != nil {
		space, why, err := capacity()
		if space.full || why != "" || err != nil {
			return space.full, why, err
		}
		if plan.ParentRejection.Full {
			return true, "", nil
		}
		return false, fmt.Sprintf("GitHub refused to place #%d under #%d (%s).", child, plan.Parent.Number, plan.ParentRejection.Detail()), nil
	}
	return false, "", fmt.Errorf("parent of #%d is not visible after linking", child)
}

type parentSpace struct {
	children    []issues.IssueRef
	lastRemoval string
	full        bool
}

func (p *pass) parentMembershipChanged(ctx context.Context, parent github.IssueRef, space parentSpace, rejection placementRejection) (bool, error) {
	// A split can remove children that were absent from the pre-write list.
	if space.lastRemoval != "" && space.lastRemoval != rejection.LastRemoval {
		return true, nil
	}
	for _, ref := range rejection.Members {
		present, _ := issues.RelationCapacity(space.children, ref, issues.RelationLimit)
		if present || !strings.EqualFold(ref.Repository, parent.Repository) {
			continue
		}
		// Verify a missing member on the child to distinguish a move from a stale list.
		current, err := p.filer.gh.IssueParent(ctx, ref.Number)
		if errors.Is(err, github.ErrNotFound) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if current.Number != parent.Number || !strings.EqualFold(current.Repository, parent.Repository) {
			return true, nil
		}
	}
	return false, nil
}

func (p *pass) parentCapacity(ctx context.Context, parent github.IssueRef, child int, prior []issues.IssueRef) (parentSpace, string, error) {
	if !strings.EqualFold(parent.Repository, p.localRef(0).Repository) {
		return parentSpace{}, fmt.Sprintf("Cannot place #%d under an epic outside this repository.", child), nil
	}
	epic, why, err := p.openEpic(ctx, parent.Number)
	if why != "" || err != nil {
		return parentSpace{}, why, err
	}
	var attached []issues.IssueRef
	for _, ref := range prior {
		if present, _ := issues.RelationCapacity(epic.SubIssues, ref, issues.RelationLimit); present {
			continue
		}
		// A missing member can be a stale list entry or space freed by the
		// split. Count the earlier placement only if it is still here.
		current, err := p.filer.gh.IssueParent(ctx, ref.Number)
		if errors.Is(err, github.ErrNotFound) {
			continue
		}
		if err != nil {
			return parentSpace{}, "", err
		}
		if current.Number == parent.Number && strings.EqualFold(current.Repository, parent.Repository) {
			attached = append(attached, ref)
		}
	}
	children := issues.WithObservedRelations(epic.SubIssues, attached)
	present, fits := issues.RelationCapacity(children, p.localRef(child), issues.RelationLimit)
	if present {
		return parentSpace{}, "", fmt.Errorf("#%d is listed under #%d but its parent is not yet visible", child, parent.Number)
	}
	return parentSpace{children: children, lastRemoval: epic.LastSubIssueRemoval, full: !fits}, "", nil
}
