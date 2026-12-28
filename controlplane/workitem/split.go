package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/target"
)

const splitMarker = "split"

type splitProgress struct {
	Part      int                `json:"part,omitempty"`
	Filing    bool               `json:"filing,omitempty"`
	Completed bool               `json:"completed,omitempty"`
	Refusal   string             `json:"refusal,omitempty"`
	Cleaned   bool               `json:"cleaned,omitempty"`
	Released  bool               `json:"released,omitempty"`
	Comment   github.KeyedCreate `json:"comment"`
}

type splitChoice struct {
	Reason            string
	Guidance          string
	PRDisposition     string `json:"pr_disposition"`
	ReleaseDependants []int  `json:"release_dependants"`
	Draft             struct {
		Title, Body, Defect string
		BlockedBy           []int `json:"blocked_by"`
	} `json:"draft"`
}

func (item itemRecord) latestSplit() *triageDecision {
	if len(item.TriageDecisions) == 0 {
		return nil
	}
	d := &item.TriageDecisions[len(item.TriageDecisions)-1]
	if d.Split == nil {
		return nil
	}
	return d
}

func (d triageDecision) marker(issue int) string {
	return issues.Marker(issues.ToolPrefix, splitMarker, fmt.Sprintf("%d/%d", issue, d.Generation))
}

func (r reconciler) observeSplit(ctx context.Context, item itemRecord, source github.Issue, f *Facts) error {
	d := item.latestSplit()
	if d == nil {
		return nil
	}
	p := d.Split
	if !p.Completed && p.Refusal == "" {
		f.ReplanPending = true
		return nil
	}
	if p.Refusal != "" && !p.Released {
		f.Hold = true
		return nil
	}
	// A completed decision resolves the stop that preceded it.
	f.splitThrough = d.Generation
	if !p.Completed {
		return nil
	}
	var choice splitChoice
	if err := json.Unmarshal(d.Result, &choice); err != nil {
		return err
	}
	if choice.PRDisposition == "close" && f.PR != nil && f.PR.Number == d.PR && f.PR.Closed {
		f.PR = nil
	}
	f.Replan = Replan{Active: true}
	for _, plan := range f.Plans {
		if plan.Generation > d.Generation {
			f.Replan.PlanRecorded = true
			f.Replan.PlanGeneration = max(f.Replan.PlanGeneration, plan.Generation)
		}
	}
	for _, a := range f.Attempts {
		if f.Replan.PlanRecorded && a.Generation > f.Replan.PlanGeneration && (a.Role == implementer || a.Role == debugger) && appliedAuthor(a) && a.Outcome == measures.OutcomeDone {
			f.Replan.Delivered = true
		}
	}
	// Read the recorded part even if GitHub no longer reports the dependency.
	numbers := []int{p.Part}
	for _, ref := range source.BlockedBy {
		if !strings.EqualFold(ref.Repository, r.store.Identity().Repository) {
			f.SplitBlocked = true
			continue
		}
		if !slices.Contains(numbers, ref.Number) {
			numbers = append(numbers, ref.Number)
		}
	}
	for _, n := range numbers {
		part, err := r.issues.RefreshIssue(ctx, n)
		if err != nil {
			return err
		}
		f.SplitBlocked = f.SplitBlocked || part.State != "CLOSED"
	}
	return nil
}

type splitRefusal string

func (s splitRefusal) Error() string { return string(s) }

func (r reconciler) applySplit(ctx context.Context, key controlplane.Key, item itemRecord, cfg target.Config) (time.Duration, error) {
	row, err := r.store.Get(ctx, key)
	if err != nil {
		return 0, err
	}
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return 0, err
	}
	d := item.latestSplit()
	if d == nil || d.Split.Completed || d.Split.Refusal != "" {
		return 0, nil
	}
	after, err := r.writeSplit(ctx, key, &row, &item, d, cfg)
	var refused splitRefusal
	if errors.As(err, &refused) {
		d.Split.Refusal = refused.Error()
		return 0, r.saveItemProgress(ctx, key, &row, item)
	}
	return after, err
}

func (r reconciler) writeSplit(ctx context.Context, key controlplane.Key, row *controlplane.Resource, item *itemRecord, d *triageDecision, cfg target.Config) (time.Duration, error) {
	var choice splitChoice
	if err := json.Unmarshal(d.Result, &choice); err != nil {
		return 0, splitRefusal("The split result is unreadable.")
	}
	scope := replacementScope(d.Replacement)
	title, titleErr := field.NewLine(choice.Draft.Title, field.LineCap)
	body, bodyErr := field.NewProse(choice.Draft.Body, field.ProseCap)
	section := cfg.Intake.RequiredSection
	if strings.TrimSpace(choice.Reason) == "" || strings.TrimSpace(choice.Guidance) == "" ||
		strings.TrimSpace(scope) == "" || !issues.HasSection(scope, section) {
		return 0, splitRefusal("A split requires a reason, guidance and a complete replacement issue body with acceptance criteria.")
	}
	if titleErr != nil || bodyErr != nil || strings.TrimSpace(choice.Draft.Title) == "" ||
		strings.TrimSpace(choice.Draft.Body) == "" || !issues.HasSection(body.Markdown(), section) {
		return 0, splitRefusal("The first part requires a title and a complete body with acceptance criteria.")
	}
	if err := r.checkSplitPR(ctx, *item, *d, choice); err != nil {
		return 0, err
	}
	source, err := r.issues.RefreshIssue(ctx, item.Issue)
	if err != nil {
		return 0, err
	}
	marker := d.marker(item.Issue)
	marked := appendSplitMarker(source.Body, marker)
	replacement := splitReplacement(source.Body, scope, marker)
	if len(marked) > github.TextLimit || len(replacement) > github.TextLimit {
		return 0, splitRefusal("The split body exceeds GitHub's text limit.")
	}
	if err := r.setSplitBody(ctx, source, marked); err != nil {
		return 0, err
	}
	if d.Split.Part == 0 {
		if !d.Split.Filing {
			d.Split.Filing = true
			return 0, r.saveItemProgress(ctx, key, row, *item)
		}
		if r.filer == nil {
			return 0, errors.New("split filing unavailable")
		}
		draft := filing.Draft{Key: fmt.Sprintf("split-%d", d.Generation), Title: title, Body: body, Kind: "task", Defect: choice.Draft.Defect != "none"}
		if choice.Draft.Defect == "fails_check" {
			draft.Priority = cfg.Priority.Option(1)
		}
		for label := range source.Labels {
			if strings.HasPrefix(label, "area/") {
				draft.Areas = append(draft.Areas, label)
			}
		}
		slices.Sort(draft.Areas)
		result, after, err := r.filer.File(ctx, filing.Batch{Source: item.Issue, Home: item.Issue, Distinct: true, Drafts: []filing.Draft{draft}})
		if err != nil {
			return 0, err
		}
		switch result.State {
		case filing.Refused:
			return 0, splitRefusal("Intake refused the split's first part.")
		case filing.Filed:
			if len(result.Issues) != 1 || result.Issues[0] <= 0 {
				return 0, errors.New("split filing has no standing issue")
			}
			d.Split.Part = result.Issues[0]
			d.Split.Filing = false
			// Keep the identity even if the part has already closed.
			return 0, r.saveItemProgress(ctx, key, row, *item)
		default:
			return after, nil
		}
	}
	part := d.Split.Part
	for _, blocker := range choice.Draft.BlockedBy {
		if err := r.splitLink(ctx, part, blocker); err != nil {
			return 0, err
		}
	}
	if err := r.splitLink(ctx, item.Issue, part); err != nil {
		return 0, err
	}
	parent, err := r.repo.IssueParent(ctx, item.Issue)
	if err != nil {
		return 0, err
	}
	for _, n := range choice.ReleaseDependants {
		dependent, err := r.issues.RefreshIssue(ctx, n)
		if err != nil {
			return 0, err
		}
		if dependent.State != "OPEN" || !r.hasBlocker(dependent, item.Issue) ||
			(parent.Number != 0 && slices.ContainsFunc(strings.Split(dependent.Body, "\n"), func(line string) bool {
				return strings.TrimSpace(line) == fmt.Sprintf("**Accepts:** #%d", parent.Number)
			})) {
			continue
		}
		if err := r.splitLink(ctx, n, part); err != nil {
			return 0, err
		}
		// The link to the part was confirmed before removing the source link.
		writeErr := r.repo.RemoveBlockedBy(ctx, n, item.Issue)
		live, err := r.issues.RefreshIssue(ctx, n)
		if err != nil {
			return 0, err
		}
		if r.hasBlocker(live, item.Issue) {
			return 0, errors.Join(writeErr, fmt.Errorf("dependency on #%d still present for #%d", item.Issue, n))
		}
	}
	source, err = r.issues.RefreshIssue(ctx, item.Issue)
	if err != nil {
		return 0, err
	}
	replacement = splitReplacement(source.Body, scope, marker)
	if len(replacement) > github.TextLimit {
		return 0, splitRefusal("The split body exceeds GitHub's text limit.")
	}
	if err := r.setSplitBody(ctx, source, replacement); err != nil {
		return 0, err
	}
	if choice.PRDisposition == "close" {
		next, done, err := r.disposeSplitPR(ctx, key, row, item, d, choice)
		if err != nil || !done {
			return next, err
		}
	} else if err := r.checkSplitPR(ctx, *item, *d, choice); err != nil {
		return 0, err
	}
	d.Split.Completed = true
	data, err := json.Marshal(item)
	if err != nil {
		return 0, err
	}
	// Completion is fenced by the triage generation, and names its part.
	_, err = r.store.Write(ctx, key, controlplane.Change{ExpectedRevision: row.Revision, Phase: row.Phase, Data: data, Step: fmt.Sprintf("split-complete:%d", d.Generation), Cause: "split completed", RecordEvent: true})
	return 0, err
}

func replacementScope(body string) string {
	lines := strings.Split(body, "\n")
	lines = slices.DeleteFunc(lines, func(line string) bool { return strings.HasPrefix(strings.TrimSpace(line), "**Accepts:**") })
	return strings.TrimSpace(field.Neutralise(strings.Join(lines, "\n")))
}

func appendSplitMarker(body, marker string) string {
	if strings.Contains(body, marker) {
		return body
	}
	// Keep the origin at the footer, where filing's keyed lookup expects it.
	if _, ok := issues.MarkerKey(body, issues.ToolPrefix, "origin"); ok {
		body = strings.TrimRight(body, "\r\n \t")
		pos := strings.LastIndexByte(body, '\n') + 1
		return strings.TrimRight(body[:pos], "\r\n \t") + "\n\n" + marker + "\n\n" + body[pos:]
	}
	return strings.TrimRight(body, "\r\n \t") + "\n\n" + marker
}

func splitReplacement(original, scope, marker string) string {
	for _, line := range strings.Split(original, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "**Accepts:**") {
			scope += "\n\n" + line
		}
	}
	scope += "\n\n" + marker
	if _, ok := issues.MarkerKey(original, issues.ToolPrefix, "origin"); ok {
		original = strings.TrimRight(original, "\r\n \t")
		scope += "\n\n" + original[strings.LastIndexByte(original, '\n')+1:]
	}
	return scope
}

func (r reconciler) setSplitBody(ctx context.Context, issue github.Issue, body string) error {
	if issue.Body == body {
		return nil
	}
	writeErr := r.repo.SetIssueBody(ctx, issue.Number, body)
	live, err := r.issues.RefreshIssue(ctx, issue.Number)
	if err != nil {
		return err
	}
	if live.Body != body {
		return errors.Join(writeErr, fmt.Errorf("issue #%d body edit not confirmed", issue.Number))
	}
	return nil
}

func (r reconciler) hasBlocker(issue github.Issue, blocker int) bool {
	return slices.ContainsFunc(issue.BlockedBy, func(ref github.IssueRef) bool {
		return ref.Number == blocker && strings.EqualFold(ref.Repository, r.store.Identity().Repository)
	})
}

func (r reconciler) splitLink(ctx context.Context, waiting, blocker int) error {
	linked, hold, err := r.ensureBlockedBy(ctx, waiting, blocker, fmt.Sprintf("split part or prerequisite #%d", blocker))
	if hold != "" {
		return splitRefusal(hold)
	}
	if err == nil && !linked {
		err = fmt.Errorf("GitHub has not confirmed that #%d blocks #%d", blocker, waiting)
	}
	return err
}

// checkSplitPR checks both the recorded PR and the live branch before any
// split effects. A closed, unmerged PR is a valid replay only for close.
func (r reconciler) checkSplitPR(ctx context.Context, item itemRecord, d triageDecision, choice splitChoice) error {
	prs, err := r.branchPullRequests(ctx, item)
	if err != nil {
		return err
	}
	for _, pr := range prs {
		if isOpenPullRequest(pr) && (pr.Number != d.PR || pr.HeadOID != d.Head) {
			return splitRefusal("The pull request or its head changed after triage.")
		}
	}
	if d.PR == 0 {
		if choice.PRDisposition != "" {
			return splitRefusal("A split without an open pull request requires an empty disposition.")
		}
		return nil
	}
	if d.Head == "" || (choice.PRDisposition != "keep" && choice.PRDisposition != "close") {
		return splitRefusal("An open pull request requires a keep or close disposition and a recorded head.")
	}
	pr, err := r.issues.RefreshPR(ctx, d.PR)
	if errors.Is(err, github.ErrNotFound) {
		return splitRefusal("The recorded pull request is missing.")
	}
	if err != nil {
		return err
	}
	app, err := r.repo.AppAccountID(ctx)
	if err != nil {
		return err
	}
	if pr.Merged || pr.HeadOID != d.Head || pr.Author.ID != app ||
		(!isOpenPullRequest(pr) && (choice.PRDisposition != "close" || pr.State != "CLOSED" || d.Split.Comment.ObjectID == 0)) {
		return splitRefusal("The pull request or its head changed after triage.")
	}
	if choice.PRDisposition == "close" {
		head, err := r.repo.BranchHead(ctx, Branch(item.Issue))
		if err != nil {
			return err
		}
		if head != "" && head != d.Head {
			return splitRefusal("The branch points to a different head than the one shown to triage.")
		}
		stacked, err := r.repo.OpenPullRequestsBasedOn(ctx, Branch(item.Issue))
		if err != nil {
			return err
		}
		if len(stacked) != 0 {
			return splitRefusal("An open pull request still uses the issue's branch as its base.")
		}
	}
	return nil
}

func (r reconciler) disposeSplitPR(ctx context.Context, key controlplane.Key, row *controlplane.Resource, item *itemRecord, d *triageDecision, choice splitChoice) (time.Duration, bool, error) {
	if err := r.checkSplitPR(ctx, *item, *d, choice); err != nil {
		return 0, false, err
	}
	const kind = "split-close"
	markerKey := fmt.Sprintf("%d/%d", item.Issue, d.Generation)
	post := &d.Split.Comment
	progress, err := post.Step(ctx, r.now(), kind, markerKey, github.Scope{
		Lookup: func(ctx context.Context) ([]github.Keyed, error) {
			app, err := r.repo.AppAccountID(ctx)
			if err != nil {
				return nil, err
			}
			comments, err := r.repo.PRComments(ctx, d.PR)
			if err != nil {
				return nil, err
			}
			return github.KeyedComments(github.AppComments(comments, app), issues.ToolPrefix, kind), nil
		},
		Create: func(ctx context.Context) (int64, error) {
			// An uncertain create is recovered through the App's marker.
			return r.repo.CreateComment(ctx, d.PR, "**Closed for replanning.**\n\n"+field.Neutralise(choice.Reason)+"\n\n"+issues.Marker(issues.ToolPrefix, kind, markerKey))
		},
		Save: func(ctx context.Context) error { return r.saveItemProgress(ctx, key, row, *item) },
	})
	if progress.Unconfirmed {
		return 0, false, splitRefusal("The pull request closure explanation could not be confirmed.")
	}
	if err != nil || !progress.Done {
		return progress.After, false, err
	}
	pr, err := r.issues.RefreshPR(ctx, d.PR)
	if err != nil {
		return 0, false, err
	}
	if pr.Merged || pr.HeadOID != d.Head {
		return 0, false, splitRefusal("The pull request or its head changed before closure.")
	}
	if isOpenPullRequest(pr) {
		writeErr := r.repo.ClosePullRequest(ctx, d.PR)
		pr, err = r.issues.RefreshPR(ctx, d.PR)
		if err != nil {
			return 0, false, err
		}
		if pr.Merged || pr.HeadOID != d.Head {
			return 0, false, splitRefusal("The pull request merged or changed during closure.")
		}
		if pr.State != "CLOSED" {
			return 0, false, errors.Join(writeErr, errors.New("pull request closure not confirmed"))
		}
	}
	if err := r.checkSplitPR(ctx, *item, *d, choice); err != nil {
		return 0, false, err
	}
	branch := Branch(item.Issue)
	head, err := r.repo.BranchHead(ctx, branch)
	if err != nil {
		return 0, false, err
	}
	if head != "" {
		if head != d.Head {
			return 0, false, splitRefusal("The branch changed before deletion.")
		}
		writeErr := r.repo.DeleteBranch(ctx, branch, d.Head)
		head, err = r.repo.BranchHead(ctx, branch)
		if err != nil {
			return 0, false, err
		}
		if head != "" && head != d.Head {
			return 0, false, splitRefusal("The branch changed before deletion.")
		}
		if head != "" {
			return 0, false, errors.Join(writeErr, errors.New("branch deletion not confirmed"))
		}
	}
	return 0, true, nil
}

// finishSplit clears the marker only after the completion or refusal is durable.
// A refusal is maintained until the operator releases its keyed hold.
func (r reconciler) finishSplit(ctx context.Context, key controlplane.Key, item itemRecord, d triageDecision) (time.Duration, bool, error) {
	if d.Split.Cleaned && (d.Split.Refusal == "" || d.Split.Released) {
		return 0, false, nil
	}
	row, err := r.store.Get(ctx, key)
	if err != nil {
		return 0, true, err
	}
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return 0, true, err
	}
	current := item.latestSplit()
	p := current.Split
	if !p.Cleaned {
		source, err := r.issues.RefreshIssue(ctx, item.Issue)
		if err != nil {
			return 0, true, err
		}
		body := strings.ReplaceAll(source.Body, "\n\n"+current.marker(item.Issue), "")
		if err := r.setSplitBody(ctx, source, body); err != nil {
			return 0, true, err
		}
		p.Cleaned = true
		if err := r.saveItemProgress(ctx, key, &row, item); err != nil {
			return 0, true, err
		}
		return 0, true, nil
	}
	if p.Refusal != "" && !p.Released {
		state, after, err := r.decisions.Hold(ctx, decisions.HoldRequest{
			Number: item.Issue, Category: decisions.HoldStop, Cause: fmt.Sprintf("split-%d", current.Generation),
			Heading: "The split decision was refused", What: p.Refusal,
			Why: "The recorded split cannot be carried out.", Steps: "Resolve the obstacle and release the hold to continue.",
		})
		if err == nil && state == decisions.Released {
			p.Released = true
			return after, true, r.saveItemProgress(ctx, key, &row, item)
		}
		// Let normal phase computation publish WaitMaintainer while the
		// hold is active. No attempt can be dispatched from that phase.
		return after, false, err
	}
	return 0, false, nil
}

// A filing hold can take precedence over ApplyReplan. Drive that hold while
// other split effects remain paused.
func (r reconciler) maintainSplitFiling(ctx context.Context, item itemRecord) (time.Duration, error) {
	d := item.latestSplit()
	if d == nil || !d.Split.Filing || d.Split.Refusal != "" || r.filer == nil {
		return 0, nil
	}
	_, after, err := r.filer.File(ctx, filing.Batch{
		Source: item.Issue, Home: item.Issue, Distinct: true, HoldOnly: true,
		Drafts: []filing.Draft{{Key: fmt.Sprintf("split-%d", d.Generation)}},
	})
	return after, err
}
