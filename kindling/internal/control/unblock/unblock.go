// Package unblock carries out a recorded unblock decision, or links the
// prerequisites a stop names, and records its completion. It leaves making the
// decision, and what follows a refusal, to its caller.
package unblock

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Refusal is why a decision cannot be carried out. The caller records it, then
// clears the split marker.
type Refusal string

func (r Refusal) Error() string { return string(r) }

// GitHub is the issue calls an unblock makes.
type GitHub interface {
	OpenDependants(ctx context.Context, n int) ([]github.Issue, error)
	Issue(ctx context.Context, n int) (github.Issue, error)
	SetIssueBody(ctx context.Context, n int, body, expected string) error
}

// Store is the recorded documents of the dependants an unblock releases.
type Store interface {
	Load(n int) (issue.Document, error)
	Edit(n int, edit func(*issue.Document)) error
}

// Filer files the issues and links a decision asks for.
type Filer interface {
	OpenIssue(ctx context.Context, n int) (github.Issue, string, error)
	AddLinks(ctx context.Context, links []filing.Link, prior map[int64][]github.Issue) error
	RemoveLink(ctx context.Context, l filing.Link) error
	File(ctx context.Context, source, home int, note string, drafts []issue.Draft, hooks ...filing.Hooks) ([]filing.Standing, error)
}

// PullRequests is the pull request a replan keeps or closes.
type PullRequests interface {
	Check(ctx context.Context, n int, observed *github.PR, head string, target *ledger.TriageTarget, closing bool) (*github.PR, error)
	Dispose(ctx context.Context, n int, a *ledger.Attempt, explanation string) error
}

// Publisher publishes the statement of what blocks the issue.
type Publisher interface {
	Record(ctx context.Context, n int, edit func(*issue.Document)) error
}

// Git holds the work kept from an issue's earlier attempts.
type Git interface {
	Drop(ctx context.Context, n int) error
}

// Unblocker carries out unblock decisions. All its fields are required.
type Unblocker struct {
	GitHub       GitHub
	Store        Store
	Filer        Filer
	PullRequests PullRequests
	Publisher    Publisher
	Git          Git
	Log          *slog.Logger
	// CheckDiagnosisSource verifies the reviewed delivery before linking its fix.
	CheckDiagnosisSource func(context.Context, int, ledger.ScopeSource) error
	// Append records a completed ledger entry and publishes it.
	Append func(ctx context.Context, n int, a ledger.Attempt) error
	// Refresh asks for the backlog to be read again, without waiting for it.
	Refresh func(ctx context.Context)
}

// Each write looks for its earlier effect first. The terminal ledger entry
// records completion after the requested changes succeed.
// Apply carries out the decision that o's ledger ends with, or links what its
// stop names. A decision that cannot be carried out returns a Refusal.
func (u *Unblocker) Apply(ctx context.Context, o decide.Facts, limits config.Limits) error {
	o.Ledger = o.DeliveryLedger()
	n, last := o.Issue.Number, o.Ledger.Last()
	stop := o.PrerequisiteToLink(limits)
	if pending := o.Ledger.PendingCeilingSplit(); pending != nil {
		last, stop = pending, nil
	}
	fault := last != nil && last.Role == config.RoleDiagnoser && last.CeilingDiagnosis != nil && len(last.CeilingDiagnosis.Affected) > 0
	if fault && last.CeilingDiagnosis.Scope != nil {
		if err := u.CheckDiagnosisSource(ctx, n, last.CeilingDiagnosis.Scope.Source); err != nil {
			return err
		}
	}
	keepFault := fault && (last.Purpose == ledger.PurposeCeilingDiagnosis || last.CeilingDiagnosis.ScopeVerdict == ledger.ScopeDivide)
	var t ledger.Triage
	if stop != nil {
		t = ledger.Triage{Action: ledger.TriageExisting, BlockedBy: stop.Need.NamedIssues(n), Reason: stop.Need.Summary}
	} else {
		t = *last.Triage
	}
	if t.Replans() {
		if err := u.checkReplanTarget(ctx, o, last); err != nil {
			var rejected filing.Refusal
			if errors.As(err, &rejected) {
				return Refusal(rejected.Error())
			}
			return err
		}
	}

	var blockers []int
	var splitPart int
	var released []github.Issue
	if t.Action == ledger.TriageSplit || t.Action == ledger.TriageExisting {
		var err error
		if released, err = u.releasable(ctx, o.Issue, t.ReleaseDependants); err != nil {
			return err
		}
	}
	switch t.Action {
	case ledger.TriageRetry, ledger.TriageChange, ledger.TriageRedo:
	case ledger.TriageExisting:
		named := t.ExistingBlockers()
		if len(named) == 0 {
			return Refusal("The decision did not name any existing blockers.")
		}
		var links []filing.Link
		for _, number := range named {
			if number == n || number <= 0 {
				return Refusal(fmt.Sprintf("The decision named issue %d as a blocker, which cannot block this one.", number))
			}
			b, problem, err := u.Filer.OpenIssue(ctx, number)
			if err != nil {
				return err
			}
			if stop != nil && b.PullRequest != nil {
				return Refusal(fmt.Sprintf("#%d is a pull request.", number))
			}
			if stop != nil && b.State == "closed" {
				continue
			}
			if fault && b.State == "closed" && b.PullRequest == nil && b.StateReason == "completed" {
				// The fix may have landed while applying this diagnosis.
				// Preserve its number for the rebuild verification.
				blockers = append(blockers, number)
				continue
			}
			if problem != "" {
				return Refusal(problem)
			}
			blockers = append(blockers, number)
			links = append(links, filing.Link{Waiting: o.Issue, Blocker: b})
		}
		if len(links) == 0 && (!fault || len(blockers) == 0) {
			return Refusal(fmt.Sprintf("None of the named prerequisites (%s) is open.", issue.NumberList(named)))
		}
		// Released first, since a stale wait on this issue can be what makes a
		// new blocker close a cycle. What these issues needed has merged, so the
		// release stands even when a blocker below is refused.
		if err := u.releaseDependants(ctx, o.Issue, released); err != nil {
			return err
		}
		if err := u.Filer.AddLinks(ctx, links, nil); err != nil {
			var rejected filing.Refusal
			if errors.As(err, &rejected) {
				return Refusal(rejected.Error())
			}
			return err
		}
	case ledger.TriageTask, ledger.TriageDesign, ledger.TriageSplit:
		if strings.TrimSpace(t.Title) == "" || strings.TrimSpace(t.Body) == "" {
			return Refusal("The decision asked for an issue without a title and a body.")
		}
		// The operation links the issue that stands for the draft, reads the link
		// back, and finds an earlier filing of this triage by its key.
		areas := issue.AreaLabels(o.Issue)
		kind := t.Action
		var markSplit func() error
		if kind == ledger.TriageSplit {
			kind = issue.DraftTask
			marker, err := issue.EncodeMarker(issue.KindSplit, last.Started)
			if err != nil {
				return err
			}
			// Validate the body before registering a filing that has no
			// effects to recover. The marker write itself stays under the
			// registration and a retry finds it on the source.
			if !strings.Contains(o.Issue.Body, marker) {
				marked := o.Issue
				marked.Body += "\n\n" + marker
				if len(marked.Body) > issue.MaxCommentBody || len(issue.ReplacementBody(marked, t.ReplacementBody)) > issue.MaxCommentBody {
					return Refusal("There is no room to record the pending split in the source issue body.")
				}
				markSplit = func() error {
					if err := filing.ReplaceBody(ctx, u.GitHub, o.Issue, marked.Body); err != nil {
						return err
					}
					o.Issue = marked
					return nil
				}
			}
		}
		blocks := []int{n}
		for _, d := range released {
			blocks = append(blocks, d.Number)
		}
		filed, err := u.Filer.File(ctx, n, n, fmt.Sprintf("_Opened by kindling to unblock #%d._", n), []issue.Draft{{
			Key:            issue.Origin{Started: last.Started}.DraftKey(),
			Title:          ledger.OneLine(t.Title, 200),
			Body:           t.Body,
			Kind:           kind,
			Areas:          areas,
			BlockedBy:      t.BlockedBy,
			Blocks:         blocks,
			Defect:         t.Defect,
			Distinct:       t.Action == ledger.TriageSplit,
			KindlingChange: t.KindlingChange,
			Generation:     o.Generation + 1,
		}}, filing.Hooks{Before: markSplit})
		var refused filing.Refusal
		if errors.As(err, &refused) {
			return Refusal(refused.Error())
		} else if err != nil {
			return err
		}
		b := filed[0].Issue
		if t.Action == ledger.TriageSplit {
			splitPart = b.Number
		}
		if b.State != "open" && t.Action != ledger.TriageSplit && (!fault || b.StateReason != "completed") {
			return Refusal(fmt.Sprintf("The decision asked for an issue that repeats #%d, which is closed, so it unblocks nothing.", b.Number))
		}
		if b.State == "open" || fault {
			blockers = []int{b.Number}
		}
		// Filing read back each dependant's link to the part, so none is free to
		// start between the two writes.
		if err := u.releaseDependants(ctx, o.Issue, released); err != nil {
			return err
		}
	default:
		return Refusal("The decision returned the unknown action " + t.Action + ".")
	}

	text := "**Unblocked: retrying.**\n\n" + issue.Neutralise(t.Reason)
	if len(blockers) > 0 {
		text = fmt.Sprintf("**Blocked by %s.** Kindling continues once all blockers close.\n\n%s", issue.NumberList(blockers), issue.Neutralise(t.Reason))
	}
	if t.Replans() {
		body := issue.ReplacementBody(o.Issue, t.ReplacementBody)
		// Check the live body even on a replay that observed the replacement.
		if err := filing.ReplaceBody(ctx, u.GitHub, o.Issue, body); err != nil {
			var rejected filing.Refusal
			if errors.As(err, &rejected) {
				return Refusal(rejected.Error())
			}
			return err
		}
		if t.PRDisposition == ledger.PrClose {
			if err := u.PullRequests.Dispose(ctx, n, last, "**Closed for replanning.**\n\n"+issue.Neutralise(t.Reason)); err != nil {
				var rejected filing.Refusal
				if errors.As(err, &rejected) {
					return Refusal(rejected.Error())
				}
				return err
			}
		}
		if last.Purpose == ledger.PurposeCeilingTriage || t.Action == ledger.TriageRedo || t.Action == ledger.TriageSplit || t.PRDisposition == ledger.PrClose {
			// The next author must not start with work from a failed approach,
			// a scope that was split or a closed pull request. A change that
			// closes no pull request revises a plan that mostly holds, so its
			// work stays. This precedes the completion row, and a repeated
			// drop finds no kept work.
			if err := u.Git.Drop(ctx, n); err != nil {
				return err
			}
		}
		if len(blockers) == 0 {
			text = "**Replanning.**\n\n" + issue.Neutralise(t.Reason)
		}
	}
	if len(released) > 0 {
		var numbers []int
		for _, d := range released {
			numbers = append(numbers, d.Number)
		}
		text += fmt.Sprintf("\n\nNo longer waiting on this issue: %s.", issue.NumberList(numbers))
	}
	if fault {
		if last.CeilingDiagnosis.ScopeVerdict == ledger.ScopeDivide {
			text += "\n\nWhen the running build contains the fix, Kindling will assess a smaller delivery.\n\n" + issue.Neutralise(last.CeilingDiagnosis.ScopeReason)
		}
		text += "\n\nAffected attempts, with their recorded charges:"
		for _, a := range o.Ledger.SinceRelease() {
			if slices.ContainsFunc(last.CeilingDiagnosis.Affected, a.Started.Equal) {
				text += fmt.Sprintf("\n- %s %s: $%.4f", a.Role, a.Started.Format(time.RFC3339Nano), a.Cost)
			}
		}
		text += fmt.Sprintf("\n\nAll recorded spend ($%.2f) remains charged to this issue.", o.Spend.Total)
	}
	if err := u.stateBlocked(ctx, n, text); err != nil {
		return err
	}
	detail := t.Reason
	if len(blockers) > 0 {
		detail = fmt.Sprintf("blocked by %s: %s", issue.NumberList(blockers), t.Reason)
	}
	u.Log.Info("unblocking", "issue", n, "action", t.Action, "reason", detail)
	completed := ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Detail: detail, Started: time.Now()}
	if keepFault {
		completed.CeilingDiagnosis = last.CeilingDiagnosis
	}
	if stop != nil {
		completed.Outcome = ledger.OutcomeLinked
	}
	if t.Replans() {
		completed.Outcome = ledger.OutcomeReplanned
		if last.Purpose == ledger.PurposeCeilingTriage {
			completed.Purpose = ledger.PurposeCeilingTriage
		}
		completed.Replan = &ledger.ReplanCompletion{TriageStarted: last.Started, Blockers: blockers, SplitPart: splitPart}
		if last.SpendAtGrant != nil && *last.SpendAtGrant == issues.BelowLimits && !o.Ledger.NarrowingUsed() {
			evidence, verdict := o.NarrowingEvidence(last)
			if evidence != nil {
				applied, err := u.GitHub.Issue(ctx, n)
				if err != nil {
					return err
				}
				if issue.HoldsReplacement(applied, last) {
					evidence.VerifiedRewrite = true
					completed.Replan.Narrowed = true
					completed.NarrowingEvidence, completed.NarrowingVerdict = evidence, verdict
				}
			}
		}
	} else {
		completed.Blockers = blockers
	}
	if err := u.Append(ctx, n, completed); err != nil {
		return err
	}
	if err := u.ClearSplitMarker(ctx, n); err != nil {
		return err
	}
	// A new blocker is only worked on once a resync selects it.
	u.Refresh(ctx)
	return nil
}

// releasable returns the open dependants of source among the named issues. One
// released by an earlier pass no longer waits on source and is left out.
func (u *Unblocker) releasable(ctx context.Context, source github.Issue, named []int) ([]github.Issue, error) {
	if len(named) == 0 {
		return nil, nil
	}
	dependants, err := u.GitHub.OpenDependants(ctx, source.Number)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(dependants, func(d github.Issue) bool {
		return !slices.Contains(named, d.Number)
	}), nil
}

// releaseDependants stops the dependants waiting on source. A dependant that
// kindling blocked also holds source in its ledger, which counts without a link.
// That record is settled first, so a repeat finds any unfinished dependant by
// its link.
func (u *Unblocker) releaseDependants(ctx context.Context, source github.Issue, dependants []github.Issue) error {
	for _, d := range dependants {
		doc, err := u.Store.Load(d.Number)
		if err != nil {
			return err
		}
		waits := func(a *ledger.Attempt) bool {
			return a != nil && slices.Contains(a.RecordedBlockers(), source.Number) && !slices.Contains(a.ReleasedBlockers, source.Number)
		}
		if waits(doc.Ledger.LastGrant()) {
			if err := u.Store.Edit(d.Number, func(doc *issue.Document) {
				if grant := doc.Ledger.LastGrant(); waits(grant) {
					grant.ReleasedBlockers = append(grant.ReleasedBlockers, source.Number)
				}
			}); err != nil {
				return err
			}
		}
		if err := u.Filer.RemoveLink(ctx, filing.Link{Waiting: d, Blocker: source}); err != nil {
			return err
		}
		u.Log.Info("released dependant", "issue", d.Number, "from", source.Number)
	}
	return nil
}

// checkReplanTarget validates the model fields and the controller's recorded
// evidence before the decision can write issue scope or update a pull request.
func (u *Unblocker) checkReplanTarget(ctx context.Context, o decide.Facts, a *ledger.Attempt) error {
	t, target := a.Triage, a.TriageTarget
	if o.AuthorRole() != config.RoleImplementer || target == nil {
		return filing.Refusal("Only an implementer issue can be replanned from recorded evidence.")
	}
	if a.Purpose == ledger.PurposeCeilingTriage {
		if issue.ClosureScope(o.Issue) == target.SourceScope {
			if problem := answers.ValidateCeilingChoice(o.Snapshot, a); problem != "" {
				return filing.Refusal(problem)
			}
		} else if !issue.HoldsReplacement(o.Issue, a) {
			return filing.Refusal("The source scope changed after ceiling triage.")
		}
	}
	if target.NarrowingOffered && t.Narrowing != nil &&
		issue.ClosureScope(o.Issue) != target.SourceScope && !issue.HoldsReplacement(o.Issue, a) {
		return filing.Refusal("The source scope changed after triage.")
	}
	if strings.TrimSpace(t.Reason) == "" || strings.TrimSpace(t.Guidance) == "" || issue.ReplacementScope(t.ReplacementBody) == "" {
		return filing.Refusal("Replanning requires a reason, guidance and a complete replacement issue body.")
	}
	if t.Action == ledger.TriageChange && (!o.ReadablePlan() || target.PlanStarted.IsZero() || !target.PlanStarted.Equal(o.Plan.Started)) {
		return filing.Refusal("The plan to revise is no longer in force or is unreadable.")
	}
	if len(issue.ReplacementBody(o.Issue, t.ReplacementBody)) > issue.MaxCommentBody {
		return filing.Refusal("The replacement issue body exceeds GitHub's body limit.")
	}
	if t.Action == ledger.TriageSplit && (strings.TrimSpace(t.Title) == "" || strings.TrimSpace(t.Body) == "" ||
		!slices.Contains([]string{issue.DefectNone, issue.DefectMerged, issue.DefectFailsCheck}, t.Defect)) {
		return filing.Refusal("A split requires a first part with a title, body and defect classification.")
	}
	if t.Action == ledger.TriageSplit && !issue.HasDoneWhen(t.Body) {
		return filing.Refusal("The first part of a split must state a Done when on a line that begins `" + issue.DoneWhenHeading + "`.")
	}

	if target.PR == 0 {
		if t.PRDisposition != "" || o.PR != nil {
			return filing.Refusal("Replanning without an open pull request requires an empty disposition and no replacement pull request.")
		}
		return nil
	}
	if (t.PRDisposition != ledger.PrKeep && t.PRDisposition != ledger.PrClose) || target.Head == "" {
		return filing.Refusal("An open pull request requires a keep or close disposition and a recorded head.")
	}
	_, err := u.PullRequests.Check(ctx, o.Issue.Number, o.PR, o.BranchHead, target, t.PRDisposition == ledger.PrClose)
	return err
}

// ClearSplitMarker removes only the scheduling marker, after the ledger
// records completion or refusal. A repeated cleanup finds no marker.
func (u *Unblocker) ClearSplitMarker(ctx context.Context, n int) error {
	i, err := u.GitHub.Issue(ctx, n)
	if err != nil {
		return err
	}
	if i.State != "open" {
		return nil
	}
	clean := i.Body
	for _, marker := range issue.MarkerRE.FindAllStringSubmatch(i.Body, -1) {
		if marker[1] == issue.KindSplit {
			clean = strings.ReplaceAll(clean, "\n\n"+marker[0], "")
			clean = strings.ReplaceAll(clean, marker[0], "")
		}
	}
	if clean == i.Body {
		return nil
	}
	return u.GitHub.SetIssueBody(ctx, n, clean, i.Body)
}

// stateBlocked updates the singleton triage display at its recorded address.
func (u *Unblocker) stateBlocked(ctx context.Context, n int, text string) error {
	marker, err := issue.EncodeMarker(issue.KindBlocked, struct{}{})
	if err != nil {
		return err
	}
	return u.Publisher.Record(ctx, n, func(d *issue.Document) {
		issue.SetDisplay(&d.Blocked, n, marker, text)
	})
}
