package release

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/dependency"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

type planFiler interface {
	FileReleasePlan(ctx context.Context, source int, attempt string, drafts []PlanDraft) (standing []int, finished bool, after time.Duration, err error)
	OriginSource(issue github.Issue, app int64) int
}

// PlanDraft is a validated issue draft from a Release planner result.
type PlanDraft struct {
	Key      string                  `json:"key"`
	Kind     string                  `json:"kind"`
	Title    string                  `json:"title"`
	Body     string                  `json:"body"`
	Mode     string                  `json:"mode"`
	Workflow *roles.OperatorWorkflow `json:"workflow"`
	Blocks   []int                   `json:"blocks"`
}

type plannerResult struct {
	order   []int
	summary field.Prose
	drafts  []PlanDraft
}

func (rec storedRelease) plannerItem() string {
	return fmt.Sprintf("release-%s-%d", rec.Key, rec.Round)
}

func (r reconciler) stepPlanner(ctx context.Context, cfg target.Config, rec *storedRelease, issue github.Issue) (time.Duration, error) {
	var material *admission.Material
	open := rec.Plan == nil || rec.Round > rec.Planned
	if rec.Round == 0 || !open {
		if rec.Plan != nil && max(rec.Round, 1)-1 >= cfg.Release.Replans {
			return 0, nil
		}
		read, err := r.admitter.IssueMaterial(ctx, issue.Number, cfg.Work.ReadyLabel)
		if err != nil {
			return 0, err
		}
		material = &read
		through := rec.CommentsThrough
		for _, comment := range read.Comments {
			through = max(through, comment.ID)
		}
		if rec.Plan != nil && through == rec.CommentsThrough {
			return 0, nil
		}
		if rec.Plan == nil {
			rec.Round = 1
		} else {
			rec.Round = max(rec.Round, 1) + 1
		}
		rec.CommentsThrough = through
		// Record the round and fixed comment boundary before offering its lease.
		if err := rec.save(ctx, r.store, phaseFor(rec.Record, false), "release planning round opened"); err != nil {
			return 0, err
		}
	}

	item := rec.plannerItem()
	attempts, err := r.store.WorkItemAttempts(ctx, item)
	if err != nil {
		return 0, err
	}
	generation := int64(1)
	if len(attempts) != 0 {
		attempt := attempts[len(attempts)-1]
		if attempt.State == measures.StateOpen {
			clear(r.timelines)
			return 0, nil
		}
		proposal, err := r.settlePlanner(ctx, attempt)
		if err != nil {
			return 0, err
		}
		if attempt.EnvironmentError == "" {
			clear(r.timelines)
			return r.finishPlanner(ctx, cfg, rec, issue, attempt.ID, proposal)
		}
		generation = attempt.Generation + 1
	}

	profile, available := r.pacing.Choose(roles.ReleasePlannerRole, 0, nil, "")
	_, head, configured := r.store.Target()
	if !available || !configured {
		return 0, nil
	}
	if material == nil {
		read, err := r.admitter.IssueMaterial(ctx, issue.Number, cfg.Work.ReadyLabel)
		if err != nil {
			return 0, err
		}
		material = &read
	}
	c, err := r.deriveCandidates(ctx, cfg, rec, issue, false, nil)
	if err != nil {
		return 0, err
	}
	brief, err := r.plannerBrief(ctx, cfg, issue.Number, rec.CommentsThrough, c, *material)
	if err != nil {
		return 0, err
	}
	if err := admission.RecordWithheld(ctx, r.store, rec.key(), item, *material); err != nil {
		return 0, err
	}
	// A repeat replaces demand. A racing grant fences the same generation.
	return 0, r.leases.Want(controlplane.Job{
		Grant: controlplane.Grant{
			WorkItem: item, Role: roles.ReleasePlannerRole, Profile: profile.String(),
			StartHead: head, Charged: []int{issue.Number}, Rates: r.pacing.Rates(profile),
		},
		Owner: controlplane.Release, Generation: generation, Slots: map[string]int{"agent": 1}, Brief: brief,
		ResultContext: &controlplane.ResultContext{
			ReleaseCandidates: c.rank, ReleaseCapacity: cfg.Release.Size, RequiredSection: cfg.Intake.RequiredSection,
		},
	})
}

func (r reconciler) settlePlanner(ctx context.Context, attempt controlplane.AttemptRecord) (*plannerResult, error) {
	var proposal *plannerResult
	var invalid error
	if attempt.Outcome == measures.OutcomeDone && attempt.EnvironmentError == "" &&
		(attempt.State == measures.StateEnded || attempt.State == measures.StateSettled && attempt.Settlement == measures.SettlementApplied) {
		proposal, invalid = decodePlannerResult(attempt.Result)
	}
	if attempt.State != measures.StateEnded {
		return proposal, nil
	}
	// Settlement is replayable, and the stored result survives it and every
	// subsequent filing, link and milestone write.
	if invalid != nil {
		_, err := r.store.SettleFailed(ctx, attempt.ID)
		return nil, err
	}
	_, err := r.store.SettleApplied(ctx, attempt.ID)
	return proposal, err
}

func decodePlannerResult(raw json.RawMessage) (*plannerResult, error) {
	var result struct {
		Status string `json:"status"`
		Issues []struct {
			Number int `json:"number"`
		} `json:"issues"`
		Drafts  []PlanDraft `json:"drafts"`
		Summary string      `json:"summary"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	if result.Status != "plan" {
		return nil, nil
	}
	proposal := &plannerResult{drafts: result.Drafts}
	for _, issue := range result.Issues {
		proposal.order = append(proposal.order, issue.Number)
	}
	template, err := roles.Load(roles.ReleasePlannerRole)
	if err != nil {
		return nil, err
	}
	// The runner checked membership, capacity and section against the grant.
	// Recheck the stored shape and field limits independently of today's graph.
	if err := template.ValidateStoredUnder(raw, roles.Context{
		ReleaseCandidates: proposal.order, ReleaseCapacity: len(proposal.order),
	}); err != nil {
		return nil, err
	}
	proposal.summary, err = field.NewProse(result.Summary, field.ProseCap)
	if err != nil {
		return nil, err
	}
	return proposal, nil
}

func (r reconciler) plannerBrief(ctx context.Context, cfg target.Config, issueNumber int, through int64, c candidates, material admission.Material) (string, error) {
	listed := make(map[int]github.Issue, len(c.rank))
	for _, n := range c.rank {
		listed[n] = c.snapshots[n]
	}
	titles, err := r.admitter.ListedMaterial(ctx, listed, cfg.Work.ReadyLabel, nil)
	if err != nil {
		return "", err
	}
	var brief strings.Builder
	fmt.Fprintf(&brief, "Release issue: #%d\nCapacity: %d\nRequired acceptance section: %s\n\n## Candidates\n",
		issueNumber, cfg.Release.Size, field.CodeSpan(cmp.Or(cfg.Intake.RequiredSection, "none configured")))
	for _, rank := range c.ranked {
		n := rank.Number
		issue := listed[n]
		facts := cfg.Labels.Read(slices.Sorted(maps.Keys(issue.Labels)), issue.Type)
		priority := issue.FieldValues[cfg.Priority.Field]
		if priority == "" {
			priority = "none"
		}
		origin := "maintainer"
		if issue.Author.ID == c.app {
			origin = "App"
			if source := r.filer.OriginSource(issue, c.app); source != 0 {
				origin = fmt.Sprintf("App from #%d", source)
			}
		} else {
			trusted, err := r.admitter.TrustedAccount(ctx, issue.Author.ID)
			if err != nil {
				return "", err
			}
			if !trusted {
				origin = "outside account"
			}
		}
		fmt.Fprintf(&brief, "\n- #%d %s. Kind: %s. Priority: %s. Filed by: %s. Selected issues waiting: %d.",
			n, field.CodeSpan(titles[n].Title.String()), field.CodeSpan(facts.Kind), field.CodeSpan(priority), origin, rank.Unblocks)
		brief.WriteString(" Open blockers:")
		blocked := false
		for _, blocker := range c.view.Order.BlockedBy[n] {
			if _, open := c.snapshots[blocker]; open {
				fmt.Fprintf(&brief, " #%d", blocker)
				blocked = true
			}
		}
		if c.view.Foreign[n] {
			brief.WriteString(" dependencies outside this repository")
			blocked = true
		}
		if !blocked {
			brief.WriteString(" none")
		}
	}
	brief.WriteString("\n\n## Issues placed by the maintainer\n")
	for _, n := range slices.Sorted(maps.Keys(c.maintainerPlaced)) {
		if c.maintainerPlaced[n] {
			fmt.Fprintf(&brief, "\n- #%d", n)
		}
	}
	brief.WriteString("\n\n## Maintainer comments\n")
	for _, comment := range material.Comments {
		if comment.ID <= through {
			fmt.Fprintf(&brief, "\n%s\n", field.CodeBlock(comment.Body.String()))
		}
	}
	return brief.String(), nil
}

func (r reconciler) finishPlanner(ctx context.Context, cfg target.Config, rec *storedRelease, issue github.Issue, attempt string, proposal *plannerResult) (time.Duration, error) {
	var liveIssues map[int]bool
	if proposal != nil && len(proposal.drafts) > 0 {
		standing, finished, after, err := r.filer.FileReleasePlan(ctx, issue.Number, attempt, proposal.drafts)
		if err != nil || !finished {
			return after, err
		}
		// A filed draft may be absent from the cache, and a link found on
		// retry can leave the waiting issue's cached blockers stale.
		liveIssues = make(map[int]bool)
		for i, blocker := range standing {
			if blocker == 0 {
				continue
			}
			liveIssues[blocker] = true
			for _, waiting := range proposal.drafts[i].Blocks {
				linked, err := r.linkDraft(ctx, rec, attempt, waiting, blocker)
				if err != nil || !linked {
					return 0, err
				}
				liveIssues[waiting] = true
			}
		}
	}
	return 0, r.applyPlan(ctx, cfg, rec, issue, proposal, liveIssues)
}

func (r reconciler) linkDraft(ctx context.Context, rec *storedRelease, attempt string, waiting, blocker int) (bool, error) {
	if waiting == blocker {
		return true, nil
	}
	for _, n := range []int{waiting, blocker} {
		issue, err := r.cache.RefreshIssue(ctx, n)
		if errors.Is(err, github.ErrNotFound) || err == nil && issue.State != "OPEN" {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
	linked, reason, err := dependency.Ensure(ctx, r.store.Identity().Repository, r.client, r.cache, waiting, blocker, fmt.Sprintf("#%d", blocker))
	if err != nil || reason == "" {
		return linked, err
	}
	// A confirmed refusal is recorded once per link across apply retries.
	_, err = r.store.RecordEventOnce(ctx, rec.key(), fmt.Sprintf("planner-link:%s:%d:%d", attempt, waiting, blocker),
		fmt.Sprintf("Could not make #%d wait for #%d. %s", waiting, blocker, reason))
	return err == nil, err
}
