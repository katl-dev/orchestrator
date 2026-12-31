package filing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	keyed "github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// ErrReplacementHeld pauses a filing until one of its issues is released.
var ErrReplacementHeld = errors.New("waiting for release of a replacement filing issue")

// Replacement is the filing input from the owning decision. The caller
// validates the scope account and owns PR disposition and dependant transfers.
type Replacement struct {
	Grant     time.Time
	Graph     issue.ReplacementGraph
	Action    issues.FilingAction
	Allowance issues.DivisionAllowance
	Source    github.Issue
	PR        *github.PR
	Parts     []issue.Draft
	// WorkflowLabels names the repository's workflow marks, if configured.
	WorkflowLabels []string
}

// ReserveReplacement fixes the filing payload and placement from the saved
// decision. The source reconciler serializes reserve, file and finish calls.
func (f *Filer) ReserveReplacement(ctx context.Context, decision Replacement) error {
	source := decision.Source
	if decision.Grant.IsZero() || source.Number <= 0 || source.State != "open" || source.PullRequest != nil {
		return Refusal("Replacement filing requires a recorded triage grant and an open source issue.")
	}
	doc, err := f.store.Load(source.Number)
	if err != nil {
		return err
	}
	if previous := doc.ReplacementBatch; previous != nil {
		if previous.Grant.Equal(decision.Grant) {
			return nil
		}
		return Refusal("This issue already has a recorded replacement batch.")
	}
	count := len(decision.Parts)
	switch decision.Action {
	case issues.FileSplitPart:
		if count != 2 {
			return Refusal("A split requires two replacement tasks.")
		}
	case issues.FileReviewedReplacementPart:
		if count < 2 || count > issues.MaxReplacementParts {
			return Refusal(fmt.Sprintf("A reviewed replacement requires between two and %d tasks.", issues.MaxReplacementParts))
		}
	default:
		return Refusal("A replacement filing requires a decision to split or replace.")
	}
	if err := f.CheckDraftCount(count); err != nil {
		return err
	}
	mark, err := issue.OriginOf(source, f.trusts)
	if err != nil {
		return Refusal("The source's filing origin cannot be read.")
	}
	var inherited issues.FilingOrigin
	if mark != nil {
		inherited = mark.ChainOrigin()
	}
	origin, err := issues.DeriveFilingOrigin(decision.Action, inherited, decision.Allowance)
	if err != nil {
		return Refusal(err.Error())
	}

	source.Parent = f.gh.ParentOf(source)
	b := &issue.ReplacementBatch{
		Grant:     decision.Grant,
		Graph:     decision.Graph,
		Scope:     issue.ClosureScope(source),
		Origin:    origin,
		Milestone: source.MilestoneNumber(),
		Note:      fmt.Sprintf("_Kindling filed this task as part of the replacement for #%d._", source.Number),
	}
	if pr := decision.PR; pr != nil {
		b.Note += fmt.Sprintf("\n\nReference pull request #%d at `%s`.", pr.Number, issue.Neutralise(pr.Head.SHA))
	}
	var endpoints []store.Endpoint
	if source.Parent != 0 {
		parent, problem, err := f.OpenIssue(ctx, source.Parent)
		if err != nil {
			return err
		}
		if problem == "" && issue.IsEpic(parent) {
			b.Parent = parent.Number
			endpoints = append(endpoints, store.Endpoint{Number: b.Parent, Epic: true})
		}
	}

	var areas []string
	for _, l := range source.Labels {
		if strings.HasPrefix(l.Name, "area/") {
			areas = append(areas, l.Name)
		}
	}
	risk := f.config().Risk.Label
	if risk == "" || !hasSourceLabel(source, decision.PR, risk) {
		risk = ""
	}
	priority := backlog.ExplicitPriority(source).Option()
	workflow := false
	for _, proposed := range decision.Parts {
		if proposed.Kind != issue.DraftTask || proposed.NoPlan || proposed.Parent != 0 || proposed.ParentDraft != 0 ||
			len(proposed.After)+len(proposed.Blocks)+len(proposed.BlockedBy) != 0 || !issue.HasDoneWhen(proposed.Body) ||
			!slices.Contains([]string{issue.DefectNone, issue.DefectMerged, issue.DefectFailsCheck}, proposed.Defect) {
			return Refusal(fmt.Sprintf("Replacement part %q must be a planned task with acceptance criteria, a defect judgment and no placement or links of its own.", proposed.Key))
		}
		proposed.Areas = areas
		labels, _ := f.draftLabels(proposed)
		if proposed.Defect != issue.DefectNone {
			labels = slices.DeleteFunc(labels, func(label string) bool { return label == issue.LabelTask })
		}
		if risk != "" {
			labels = append(labels, risk)
		}
		if proposed.Workflow != nil {
			if err := proposed.Workflow.Validate(proposed.Kind); err != nil {
				return Refusal(fmt.Sprintf("Replacement part %q: %v", proposed.Key, err))
			}
			workflow = true
			if len(decision.WorkflowLabels) > 0 {
				labels = append(labels, decision.WorkflowLabels[0])
			}
		}
		slices.Sort(labels)
		part := issue.ReplacementPart{Draft: proposed, Labels: slices.Compact(labels), Priority: priority}
		if proposed.Defect == issue.DefectFailsCheck {
			part.Priority = draftPriority(proposed)
		}
		b.Parts = append(b.Parts, part)
	}
	if !workflow && slices.ContainsFunc(decision.WorkflowLabels, func(label string) bool {
		return hasSourceLabel(source, decision.PR, label)
	}) {
		return Refusal("A replacement for a workflow-marked source requires a part with an operator workflow.")
	}
	drafts := b.Drafts()
	if _, err := f.CheckDrafts(ctx, source.Number, drafts); err != nil {
		return err
	}
	for _, d := range drafts {
		_, body, err := DraftText(source.Number, b.Note, d)
		if err != nil {
			return err
		}
		if len(body) > issue.MaxCommentBody {
			return Refusal(fmt.Sprintf("Replacement part %q exceeds GitHub's body limit.", d.Key))
		}
		endpoints = append(endpoints, store.Endpoint{Key: d.FilingKey()})
	}
	b.Key = batchKey(drafts)
	return f.store.RegisterReplacement(source.Number, b, endpoints)
}

func hasSourceLabel(source github.Issue, pr *github.PR, label string) bool {
	return source.HasLabel(label) || pr != nil && pr.HasLabel(label)
}

// FileReplacement resumes the saved parts in order and keeps the registration
// after verification. The decision can use the filing hooks for its target
// checks and transfers before it confirms completion.
func (f *Filer) FileReplacement(ctx context.Context, source int, grant time.Time, hook Hooks) ([]Standing, error) {
	b, err := f.replacement(source, grant)
	if err != nil || b.Done {
		return nil, err
	}
	current, err := f.checkReplacementSource(ctx, source, b)
	if err != nil {
		return nil, err
	}
	if current.State == "closed" {
		return f.verifiedReplacement(ctx, source, b)
	}
	if len(b.Verified) != 0 {
		// A refused recheck cannot authorize completion using an older
		// verification of the batch.
		if err := f.store.Edit(source, func(d *issue.Document) { d.ReplacementBatch.Verified = nil }); err != nil {
			return nil, err
		}
	}
	before := hook.Before
	hook.Before = func() error {
		if b.Parent != 0 {
			parent, err := f.gh.Issue(ctx, b.Parent)
			if err != nil {
				return err
			}
			if f.replacementHeld(parent, nil) {
				return ErrReplacementHeld
			}
		}
		if before != nil {
			return before()
		}
		return nil
	}
	hook.replacement = b
	return f.File(ctx, source, source, b.Note, b.Drafts(), hook)
}

// FinishReplacement releases the reservations only after the owning decision
// has confirmed source closure. A repeated finish finds the saved completion.
func (f *Filer) FinishReplacement(ctx context.Context, source int, grant time.Time) error {
	b, err := f.replacement(source, grant)
	if err != nil || b.Done {
		return err
	}
	current, err := f.checkReplacementSource(ctx, source, b)
	if err != nil {
		return err
	}
	if current.State != "closed" {
		return Refusal("The replacement source has not closed as not planned.")
	}
	if _, err := f.verifiedReplacement(ctx, source, b); err != nil {
		return err
	}
	epics, err := f.store.FinishFiling(store.Batch{Source: source, Home: source, Key: b.Key}, b.Verified...)
	if err != nil {
		return err
	}
	for _, n := range append(epics, b.Verified...) {
		f.wake(n)
	}
	return nil
}

func (f *Filer) replacement(source int, grant time.Time) (*issue.ReplacementBatch, error) {
	doc, err := f.store.Load(source)
	if err != nil {
		return nil, err
	}
	b := doc.ReplacementBatch
	if b == nil || !b.Grant.Equal(grant) {
		return nil, Refusal(fmt.Sprintf("Issue #%d has no replacement batch for this triage grant.", source))
	}
	if b.Pending() && (doc.Ledger.Raised() || doc.Ledger.Escalated()) {
		return nil, ErrReplacementHeld
	}
	return b, nil
}

func (f *Filer) checkReplacementSource(ctx context.Context, source int, b *issue.ReplacementBatch) (github.Issue, error) {
	i, err := f.gh.Issue(ctx, source)
	if err != nil {
		return i, err
	}
	i.Parent = f.gh.ParentOf(i)
	if i.PullRequest != nil || !f.trusts(i.User.Login) {
		return i, Refusal("The replacement source is no longer an admitted issue.")
	}
	if issue.ClosureScope(i) != b.Scope {
		return i, Refusal("The source scope or placement changed after the replacement decision.")
	}
	prs, err := f.openPRs(ctx)
	if err != nil {
		return i, err
	}
	if f.replacementHeld(i, prs[source]) {
		return i, ErrReplacementHeld
	}
	if i.State != "open" && (i.State != "closed" || i.StateReason != "not_planned" || len(b.Verified) == 0) {
		return i, Refusal("The replacement source closed before its filing was verified, or with an unexpected close reason.")
	}
	return i, nil
}

func (f *Filer) replacementHeld(i github.Issue, pr *github.PR) bool {
	return issue.Held(i, pr) || slices.ContainsFunc(f.config().Issues.Exclude, i.HasLabel)
}

func (f *Filer) verifiedReplacement(ctx context.Context, source int, b *issue.ReplacementBatch) ([]Standing, error) {
	if len(b.Verified) != len(b.Parts) {
		return nil, Refusal("The replacement batch has not been verified.")
	}
	stood := make([]Standing, len(b.Verified))
	for k, n := range b.Verified {
		stood[k].Issue.Number = n
	}
	if err := f.verifyReplacementParts(ctx, source, b, stood, false); err != nil {
		return nil, err
	}
	return stood, f.verifyReplacementChain(ctx, stood)
}

func (f *Filer) verifyReplacementParts(ctx context.Context, source int, b *issue.ReplacementBatch, stood []Standing, repairPriority bool) error {
	var members []github.Issue
	if b.Parent != 0 {
		parent, problem, err := f.OpenIssue(ctx, b.Parent)
		if err != nil {
			return err
		}
		if problem != "" || !issue.IsEpic(parent) {
			return Refusal(fmt.Sprintf("Replacement destination #%d is no longer an open epic.", b.Parent))
		}
		if f.replacementHeld(parent, nil) {
			return ErrReplacementHeld
		}
		members, err = f.gh.SubIssues(ctx, b.Parent)
		if err != nil {
			return err
		}
	}
	for k, d := range b.Drafts() {
		n := stood[k].Issue.Number
		current, problem, err := f.OpenIssue(ctx, n)
		if err != nil {
			return err
		}
		if problem != "" {
			return Refusal(problem)
		}
		if f.replacementHeld(current, nil) {
			return ErrReplacementHeld
		}
		if err := f.checkReplacementBody(source, b.Note, d, current); err != nil {
			return err
		}
		parent := f.gh.ParentOf(current)
		if parent != b.Parent || parent == 0 && current.ParentURL != "" {
			return Refusal(fmt.Sprintf("Replacement part #%d has an unexpected parent (expected #%d).", n, b.Parent))
		}
		if b.Parent != 0 && !slices.ContainsFunc(members, func(child github.Issue) bool { return child.ID == current.ID }) {
			return fmt.Errorf("epic #%d does not yet list replacement part #%d", b.Parent, n)
		}
		part := &b.Parts[k]
		labels := f.config().Issues
		if issue.IsEpic(current) || current.HasLabel(labels.DesignLabel) || current.HasLabel(labels.SpikeLabel) ||
			current.MilestoneNumber() != b.Milestone || current.HasLabel(issue.LabelNoPlan) ||
			slices.ContainsFunc(part.Labels, func(label string) bool { return !current.HasLabel(label) }) {
			return Refusal(fmt.Sprintf("Replacement part #%d has conflicting milestone or labels.", n))
		}
		if err := f.verifyReplacementPriority(ctx, source, k, current, part, repairPriority); err != nil {
			return err
		}
		stood[k].Issue = current
	}
	return nil
}

func (f *Filer) checkReplacementBody(source int, note string, d issue.Draft, found github.Issue) error {
	title, body, err := DraftText(source, note, d)
	if err != nil {
		return err
	}
	if !f.trusts(found.User.Login) || found.Title != title ||
		strings.TrimRight(found.Body, "\r\n") != strings.TrimRight(body, "\r\n") {
		return Refusal(fmt.Sprintf("Replacement part #%d has a conflicting title, body or origin.", found.Number))
	}
	return nil
}

func (f *Filer) verifyReplacementPriority(ctx context.Context, source, index int, current github.Issue, part *issue.ReplacementPart, repair bool) error {
	option := current.FieldOption(issue.PriorityField)
	if !strings.EqualFold(option, part.Priority) {
		if !repair || part.PrioritySeen || option != "" {
			return Refusal(fmt.Sprintf("Replacement part #%d has a conflicting priority.", current.Number))
		}
		id, err := f.gh.SingleSelectFieldID(ctx, issue.PriorityField, part.Priority)
		if err != nil {
			return err
		}
		if err := f.gh.AddIssueFieldOption(ctx, current.Number, id, part.Priority); err != nil {
			if github.IsRefused(err) {
				return Refusal(fmt.Sprintf("GitHub refused priority on replacement part #%d: %v", current.Number, err))
			}
			return err
		}
		read, err := f.gh.Issue(ctx, current.Number)
		if err != nil {
			return err
		}
		if !strings.EqualFold(read.FieldOptionByID(id), part.Priority) {
			return Refusal(fmt.Sprintf("GitHub did not confirm priority on replacement part #%d.", current.Number))
		}
	}
	if repair && !part.PrioritySeen {
		if err := f.store.Edit(source, func(d *issue.Document) { d.ReplacementBatch.Parts[index].PrioritySeen = true }); err != nil {
			return err
		}
		part.PrioritySeen = true
	}
	return nil
}

func (f *Filer) preflightReplacementChain(ctx context.Context, stood []Standing) error {
	pending := map[int64][]github.Issue{}
	for k := 1; k < len(stood); k++ {
		waiting, predecessor := stood[k].Issue, stood[k-1].Issue
		link := Link{waiting, predecessor}
		if _, err := f.checkLink(ctx, link, pending); err != nil {
			return err
		}
		pending[waiting.ID] = []github.Issue{predecessor}
	}
	return nil
}

func (f *Filer) verifyReplacementChain(ctx context.Context, stood []Standing) error {
	for k := 1; k < len(stood); k++ {
		waiting, predecessor := stood[k].Issue, stood[k-1].Issue
		ok, err := f.Linked(ctx, Link{waiting, predecessor})
		if err != nil {
			return err
		}
		if !ok {
			return Refusal(fmt.Sprintf("Replacement part #%d does not wait on predecessor #%d.", waiting.Number, predecessor.Number))
		}
		cycle, err := f.reaches(ctx, predecessor, waiting, nil)
		if err != nil {
			return err
		}
		if cycle {
			return Refusal(fmt.Sprintf("Replacement parts #%d and #%d are in a dependency cycle.", predecessor.Number, waiting.Number))
		}
	}
	return nil
}

// createReplacementIssue uses the shared uncertain-create state machine for
// tasks and grouping epics. File and applyEpicSplit look for trusted origins
// first, including after the bounded lookups leave a create unconfirmed.
func (f *Filer) createReplacementIssue(ctx context.Context, batch store.Batch, key, title string, create func(context.Context) (github.Issue, error)) (github.Issue, error) {
	doc, err := f.store.Load(batch.Home)
	if err != nil {
		return github.Issue{}, err
	}
	intent := doc.ReplacementBatch.Creates[key]
	original := intent
	var created github.Issue
	progress, err := intent.Step(ctx, time.Now().UTC(), issue.KindOrigin, key, keyed.Scope{
		// The caller just listed open and closed issues and found no origin.
		Lookup: func(context.Context) ([]keyed.Keyed, error) { return nil, nil },
		Create: func(ctx context.Context) (int64, error) {
			var err error
			created, err = create(ctx)
			// Map definite rejections to the shared create classifier.
			if github.IsRefused(err) || github.IsNotFound(err) {
				err = errors.Join(err, &keyed.StatusError{Status: 422})
			} else if github.IsRateLimited(err) {
				err = errors.Join(err, &keyed.StatusError{Status: 429})
			}
			return int64(created.Number), err
		},
		Save: func(context.Context) error {
			changed, err := f.store.Update(batch.Home, func(d *issue.Document) bool {
				b := d.ReplacementBatch
				if !b.Pending() || b.Key != batch.Key || b.Creates[key] != original {
					return false
				}
				if b.Creates == nil {
					b.Creates = map[string]keyed.KeyedCreate{}
				}
				b.Creates[key] = intent
				return true
			})
			if err == nil && !changed {
				return fmt.Errorf("replacement create %q changed during filing", key)
			}
			original = intent
			return err
		},
	})
	switch {
	case github.IsRefused(err) || github.IsNotFound(err):
		return github.Issue{}, Refusal(fmt.Sprintf("GitHub refused replacement draft %q (%s): %v", key, title, err))
	case err != nil:
		return github.Issue{}, err
	case progress.Unconfirmed:
		return github.Issue{}, Refusal(fmt.Sprintf("Replacement draft %q (%s) has an unconfirmed create. Lookups checked the open and closed issues for its origin.", key, title))
	case !progress.Done:
		return github.Issue{}, fmt.Errorf("awaiting GitHub observation of replacement draft %q (%s)", key, title)
	case created.Number > 0:
		return created, nil
	default:
		return f.gh.Issue(ctx, int(intent.ObjectID))
	}
}
