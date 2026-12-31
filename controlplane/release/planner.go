package release

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

type planDraft struct {
	Key, Title string
}

type planProposal struct {
	attemptID string
	order     []int
	summary   field.Prose
	drafts    []planDraft
}

func (rec storedRelease) plannerItem() string {
	return fmt.Sprintf("release-%s-plan-%d", rec.Key, rec.Round)
}

func (r reconciler) withdrawPlanner(rec storedRelease) {
	item := rec.plannerItem()
	r.leases.WithdrawRelease(item)
	if r.prepared.job.WorkItem == item {
		*r.prepared = preparedJob{}
	}
}

func plannerExpired(attempt controlplane.AttemptRecord) bool {
	// A late report changes expired to settled, with the fence preserved.
	return attempt.State == measures.StateExpired || attempt.Settlement == measures.SettlementFenced
}

// settlePlanner runs before GitHub reads and pause checks so the release's
// accounting can advance independently of applying a plan.
func (r reconciler) settlePlanner(ctx context.Context, rec storedRelease) (controlplane.AttemptRecord, *planProposal, error) {
	attempts, err := r.store.WorkItemAttempts(ctx, rec.plannerItem())
	if err != nil || len(attempts) == 0 {
		return controlplane.AttemptRecord{}, nil, err
	}
	attempt := attempts[len(attempts)-1]
	if attempt.State == measures.StateOpen {
		return attempt, nil, nil
	}
	if r.prepared.matches(attempt.WorkItem, attempt.Generation) {
		r.withdrawPlanner(rec)
	}
	if plannerExpired(attempt) {
		return attempt, nil, nil
	}
	var proposal *planProposal
	valid := true
	if attempt.Outcome == measures.OutcomeDone && attempt.EnvironmentError == "" {
		proposal, valid = decodePlan(attempt)
	}
	if attempt.State == measures.StateEnded {
		// A settled attempt can still supply the plan on a later pass.
		if valid {
			_, err = r.store.SettleApplied(ctx, attempt.ID)
		} else {
			_, err = r.store.SettleFailed(ctx, attempt.ID)
		}
	}
	return attempt, proposal, err
}

func decodePlan(attempt controlplane.AttemptRecord) (*planProposal, bool) {
	var result struct {
		Status  string
		Issues  []struct{ Number int }
		Drafts  []planDraft
		Summary string
	}
	if err := json.Unmarshal(attempt.Result, &result); err != nil {
		return nil, false
	}
	order := make([]int, len(result.Issues))
	for i, issue := range result.Issues {
		order[i] = issue.Number
	}
	// The runner validated against the grant. The current candidates and
	// intake configuration can change while this result is pending.
	template, err := roles.Load(roles.ReleasePlannerRole)
	if err != nil || template.ValidateStoredUnder(attempt.Result, roles.Context{
		ReleaseCandidates: order,
		ReleaseCapacity:   len(order),
	}) != nil {
		return nil, false
	}
	if result.Status != "plan" {
		return nil, true
	}
	summary, err := field.NewProse(result.Summary, field.ProseCap)
	if err != nil {
		return nil, false
	}
	return &planProposal{attemptID: attempt.ID, order: order, summary: summary, drafts: result.Drafts}, true
}

func (r reconciler) stepPlanner(ctx context.Context, cfg target.Config, head string, rec *storedRelease, opened time.Time, attempt controlplane.AttemptRecord, proposal *planProposal) error {
	switch {
	case attempt.State == measures.StateOpen:
		return nil
	case plannerExpired(attempt):
		return r.plan(ctx, cfg, rec, opened, nil)
	case attempt.ID == "" || attempt.EnvironmentError != "":
		return r.wantPlanner(ctx, cfg, head, rec, opened, attempt.Generation+1)
	default:
		return r.plan(ctx, cfg, rec, opened, proposal)
	}
}

func (r reconciler) wantPlanner(ctx context.Context, cfg target.Config, head string, rec *storedRelease, opened time.Time, generation int64) error {
	if r.leases == nil || r.budget == nil {
		return nil
	}
	intent := *rec
	intent.Round = 1
	item := intent.plannerItem()
	if r.prepared.matches(item, generation) {
		return r.repostPrepared()
	}
	profile, ok := r.budget.Choose(roles.ReleasePlannerRole, 0, nil, "")
	if !ok {
		return nil
	}
	candidates, err := r.candidates(ctx, cfg, rec, opened)
	if err != nil {
		return err
	}
	n := int(rec.Issue.ObjectID)
	material, err := r.admitter.IssueMaterial(ctx, n, cfg.Work.ReadyLabel)
	if err != nil {
		return err
	}
	brief, through, err := r.plannerBrief(ctx, cfg, n, candidates, material.Comments)
	if err != nil {
		return err
	}
	if err := admission.RecordWithheld(ctx, r.store, rec.key(), fmt.Sprintf("%s/%d", item, generation), material); err != nil {
		return err
	}
	intent.CommentsThrough = through
	if intent.Round != rec.Round || intent.CommentsThrough != rec.CommentsThrough {
		if err := intent.save(ctx, r.store, Planning, "release planner brief recorded"); err != nil {
			return err
		}
		*rec = intent
	}
	job := controlplane.Job{
		Grant: controlplane.Grant{
			WorkItem:  item,
			Role:      roles.ReleasePlannerRole,
			Charged:   []int{n},
			StartHead: head,
			Profile:   profile.String(),
			Rates:     r.budget.Rates(profile),
		},
		Owner:      controlplane.Release,
		Generation: generation,
		Slots:      map[string]int{"agent": 1},
		Brief:      brief,
		ResultContext: &controlplane.ResultContext{
			ReleaseCandidates: candidates.rank,
			ReleaseCapacity:   cfg.Release.Size,
			RequiredSection:   cfg.Intake.RequiredSection,
		},
	}
	*r.prepared = preparedJob{job: job}
	// A repost replaces demand for this item and generation. Grant admission
	// rejects a generation that already has an attempt.
	return r.leases.Want(job)
}

func (r reconciler) plannerBrief(ctx context.Context, cfg target.Config, releaseIssue int, candidates planCandidates, comments []admission.Comment) (string, int64, error) {
	snapshots := make(map[int]github.Issue, len(candidates.rank))
	for _, n := range candidates.rank {
		issue, err := r.cache.Issue(ctx, n)
		if err != nil {
			return "", 0, fmt.Errorf("read release candidate #%d: %w", n, err)
		}
		snapshots[n] = issue
	}
	material, err := r.admitter.ListedMaterial(ctx, snapshots, cfg.Work.ReadyLabel, nil)
	if err != nil {
		return "", 0, err
	}
	open := make(map[int]bool, len(candidates.view.Issues))
	for _, issue := range candidates.view.Issues {
		open[issue.Number] = true
	}
	var brief strings.Builder
	fmt.Fprintf(&brief, "Plan release issue #%d. Capacity %d. ", releaseIssue, cfg.Release.Size)
	if cfg.Intake.RequiredSection == "" {
		brief.WriteString("No acceptance section is configured.")
	} else {
		fmt.Fprintf(&brief, "Required acceptance section %s.", field.CodeSpan(cfg.Intake.RequiredSection))
	}
	brief.WriteString("\n\n## Candidates in rank order\n")
	for _, n := range candidates.rank {
		issue := snapshots[n]
		fmt.Fprintf(&brief, "- #%d", n)
		if title := material[n].Title.String(); title != "" {
			fmt.Fprintf(&brief, " %s", field.CodeSpan(title))
		}
		facts := cfg.Labels.Read(slices.Collect(maps.Keys(issue.Labels)), issue.Type)
		fmt.Fprintf(&brief, ", kind %s", field.CodeSpan(facts.Kind))
		if priority := issue.FieldValues[cfg.Priority.Field]; cfg.Priority.Rank(priority) > 0 {
			fmt.Fprintf(&brief, ", priority %s", field.CodeSpan(priority))
		} else {
			brief.WriteString(", no priority")
		}
		if err := r.writePlannerAuthor(ctx, &brief, issue, candidates.app); err != nil {
			return "", 0, err
		}
		var blockers []string
		for _, b := range candidates.view.Order.BlockedBy[n] {
			if open[b] {
				blockers = append(blockers, fmt.Sprintf("#%d", b))
			}
		}
		if candidates.view.Foreign[n] {
			blockers = append(blockers, "outside this repository")
		}
		if len(blockers) == 0 {
			blockers = append(blockers, "none")
		}
		fmt.Fprintf(&brief, ", open blockers %s, selected issues waiting %d\n", strings.Join(blockers, ", "), candidates.unblocks[n])
	}
	brief.WriteString("\n## Candidates placed by the maintainer\n")
	for _, n := range candidates.rank {
		if candidates.placed[n] == byMaintainer {
			fmt.Fprintf(&brief, "- #%d\n", n)
		}
	}
	brief.WriteString("\n## Maintainer comments on this release\n")
	var through int64
	for _, comment := range comments {
		fmt.Fprintf(&brief, "\n%s\n", field.CodeBlock(comment.Body.String()))
		through = max(through, comment.ID)
	}
	return brief.String(), through, nil
}

func (r reconciler) writePlannerAuthor(ctx context.Context, brief *strings.Builder, issue github.Issue, app int64) error {
	if issue.Author.ID == app {
		brief.WriteString(", filed by App")
		if r.filer != nil {
			if source := r.filer.OriginSource(issue, app); source > 0 {
				fmt.Fprintf(brief, " from #%d", source)
			}
		}
		return nil
	}
	trusted, err := r.admitter.TrustedAccount(ctx, issue.Author.ID)
	if err != nil {
		return err
	}
	if trusted {
		brief.WriteString(", filed by maintainer")
	} else {
		brief.WriteString(", filed by outside account")
	}
	return nil
}
