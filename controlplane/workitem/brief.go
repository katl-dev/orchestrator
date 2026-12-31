package workitem

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
)

type materialSource interface {
	IssueMaterial(context.Context, int, string) (admission.Material, error)
	PRMaterial(context.Context, int, string, string) (admission.Material, error)
	HeadAdmitted(context.Context, controlplane.Key, string, string) (bool, error)
}

func (r reconciler) brief(ctx context.Context, item itemRecord, f Facts, grant *controlplane.Grant, generation int64, readyLabel, requiredSection string) (string, bool, error) {
	issue, err := r.material.IssueMaterial(ctx, item.Issue, readyLabel)
	if err != nil || !issue.Admitted {
		return "", false, err
	}
	role := grant.Role
	id := fmt.Sprintf("%s/g%d", role, generation)
	key := controlplane.IssueKey(item.Issue)
	if err := admission.RecordWithheld(ctx, r.store, key, id+"/issue", issue); err != nil {
		return "", false, err
	}

	var brief strings.Builder
	fmt.Fprintf(&brief, "## Issue #%d\n\n", item.Issue)
	appendMaterial(&brief, issue)
	if role == triager {
		limits := f.triageLimits()
		grant.Triage = &controlplane.TriageInput{
			SourceRevision:  triageSourceRevision(issue),
			RewriteRevision: issue.RewriteRevision,
			Plan:            latestPlan(f.Plans).Generation,
			Stop:            f.activeStop().cause(),
			PriorMergedPRs:  f.priorMergedPRs,
			Limits:          &limits,
		}
		if grant.BriefPR != 0 && f.PR != nil {
			grant.Triage.PRBase = f.PR.Base
		}
		grant.Triage.ScopeChoices = f.triageScopeChoices(grant.Triage)
		if err := appendTriageBrief(&brief, f, *grant, requiredSection); err != nil {
			return "", false, err
		}
		return brief.String(), true, nil
	}
	if role == planner || role == implementer || role == debugger {
		if err := appendJourneyContext(&brief, item); err != nil {
			return "", false, err
		}
	}
	if isAuthor(role) && grant.JourneyRequestGeneration == 0 {
		brief.WriteString(f.triageGuidance())
	}
	if grant.JourneyRequestGeneration != 0 && role == planner {
		fmt.Fprintf(&brief, "\nSupply only the missing journey spec for pull request #%d at head %s. Return status journey, without a plan.\n", grant.BriefPR, grant.BriefPRHead)
		appendPlan(&brief, latestPlan(item.Plans))
	}
	if role == planner && f.activeStop().phase == ToPlan {
		appendHandovers(&brief, f)
		if err := appendLatestReview(&brief, f); err != nil {
			return "", false, err
		}
	}
	if role == implementer || role == debugger || isReviewRole(role) {
		appendPlan(&brief, latestPlan(item.Plans))
	}
	if role == riskyReviewer {
		if risks := latestPlan(item.Plans).Risk; len(risks) != 0 {
			brief.WriteString("\n## Plan risk reasons\n\n")
			for _, risk := range risks {
				fmt.Fprintf(&brief, "- %s — %s\n", risk.Category, risk.Reason)
			}
		}
	}
	if role == investigator {
		fmt.Fprintf(&brief, "\n## Follow-up requirements\n\nRequired section: %s\n\n", requiredSection)
		if grant.SpikeFiledByLoop {
			brief.WriteString("The control loop filed this spike. Follow-ups may be tasks or designs only.\n")
		} else {
			brief.WriteString("The control loop did not file this spike. Follow-ups may be tasks, designs or spikes.\n")
		}
		appendSpikeDependants(&brief, grant.SpikeDependants, nil)
	}
	if pr := f.PR; pr != nil {
		var title, body string
		if text := item.PublishedText; text != nil && text.PR == pr.Number {
			title, body = text.Title, text.Body
		}
		material, err := r.material.PRMaterial(ctx, pr.Number, title, body)
		if err != nil {
			return "", false, err
		}
		if err := admission.RecordWithheld(ctx, r.store, key, id+"/pr", material); err != nil {
			return "", false, err
		}
		fmt.Fprintf(&brief, "\n## Pull request #%d\n\n", pr.Number)
		appendMaterial(&brief, material)
	}
	return brief.String(), true, nil
}

func appendJourneyContext(brief *strings.Builder, item itemRecord) error {
	if item.JourneyRequired {
		brief.WriteString("\nThis change is user-facing. A journey is required.\n")
	} else {
		brief.WriteString("\nThis change has no recorded user-facing mark. No journey is required.\n")
	}
	if item.Journey == nil {
		brief.WriteString("No journey spec is in force.\n")
		return nil
	}
	return appendJourneySpec(brief, item.Journey.Spec)
}

func appendJourneySpec(brief *strings.Builder, journey roles.JourneySpec) error {
	spec, err := json.MarshalIndent(journey, "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintf(brief, "\n## Journey spec in force\n\n%s\n", field.CodeBlock(string(spec)))
	return nil
}

func appendMaterial(brief *strings.Builder, material admission.Material) {
	if material.Admitted {
		fmt.Fprintf(brief, "%s\n\n%s\n", material.Title.String(), material.Body.String())
	}
	for _, comment := range material.Comments {
		fmt.Fprintf(brief, "\n%s\n", comment.Body.String())
	}
}

func appendPlan(brief *strings.Builder, plan Plan) {
	if plan.Generation != 0 {
		fmt.Fprintf(brief, "\n## Plan\n\n%s", plan.Text)
		if !strings.HasSuffix(plan.Text, "\n") {
			brief.WriteByte('\n')
		}
	}
}

func appendTriageBrief(brief *strings.Builder, f Facts, grant controlplane.Grant, requiredSection string) error {
	stop := f.activeStop()
	if stop.review.Generation != 0 {
		fmt.Fprintf(brief, "\n## Review stop\n\n%s\n", stop.reviewWhat)
	} else {
		fmt.Fprintf(brief, "\n## Typed need from attempt %d\n", stop.attempt.Generation)
		appendNeed(brief, stop.need)
	}
	appendHandovers(brief, f)
	plan := latestPlan(f.Plans)
	appendPlan(brief, plan)
	if err := appendLatestReview(brief, f); err != nil {
		return err
	}
	if grant.BriefPR != 0 {
		fmt.Fprintf(brief, "\n## Open pull request #%d\n\nHead `%s`\n", grant.BriefPR, grant.BriefPRHead)
	} else {
		brief.WriteString("\nThe work branch has no open pull request.\n")
	}

	fmt.Fprintf(brief, "\n## Intake and replan options\n\nRequired section: %s\n\n", requiredSection)
	if choices := grant.Triage.ScopeChoices; len(choices) != 0 {
		fmt.Fprintf(brief, "Scope decisions on offer: `%s`", strings.Join(choices, "`, `"))
	}
	brief.WriteString("\n\n## Attempt history\n\n")
	for _, a := range f.Attempts {
		fmt.Fprintf(brief, "- Generation %d, role %s, state %s, outcome %s, need %s\n",
			a.Generation, a.Role, a.State, a.Outcome, a.Need)
	}
	return nil
}

func appendNeed(brief *strings.Builder, need typedNeed) {
	section := func(heading, value string) {
		fmt.Fprintf(brief, "\n### %s\n\n%s\n", heading, value)
	}
	section("Kind", need.Kind)
	section("Missing", need.Missing)
	if need.Kind != "handover" {
		section("Blocks", need.Blocks)
		section("Why", need.Why)
	}
	if need.Issue != "" {
		section("Issue", "#"+need.Issue.String())
	}
	switch need.Kind {
	case "handover":
		section("Tried", need.Tried)
		section("State", need.State)
		section("Concluded", need.Concluded)
		section("Suggest", need.Suggest)
	case "maintainer":
		section("Category", need.Category)
		section("Steps", need.Steps)
	}
}

func appendHandovers(brief *strings.Builder, f Facts) {
	releasedThrough := f.releasedThrough()
	for _, a := range f.Attempts {
		if a.JourneyRequestGeneration != f.journeyRequestGeneration || a.Generation <= releasedThrough || a.Need != "handover" || !authorStop(a) ||
			a.State != measures.StateSettled || a.Settlement != measures.SettlementApplied {
			continue
		}
		var result stoppedResult
		if json.Unmarshal(a.Result, &result) == nil && result.Need.Kind == "handover" {
			fmt.Fprintf(brief, "\n## Handover from attempt %d\n", a.Generation)
			appendNeed(brief, result.Need)
		}
	}
}

func appendLatestReview(brief *strings.Builder, f Facts) error {
	latest := f.latestReview()
	if latest.Generation == 0 {
		return nil
	}
	fmt.Fprintf(brief, "\n## Latest review\n\nVerdict `%s` on head `%s`\n", latest.Verdict, latest.Head)
	if latest.Reviewer == "" {
		return nil
	}
	found, checks, err := recordedReviewResults(latest, f.Attempts)
	if err != nil {
		return err
	}
	fmt.Fprintf(brief, "\n### Summary\n\n%s\n", reviewProse(found.Summary).Markdown())
	if found.OpenDecision != "" {
		fmt.Fprintf(brief, "\n### Open decision\n\n%s\n", reviewProse(found.OpenDecision).Markdown())
	}
	if findings := verifiedFindings(latest, found, checks); len(findings) != 0 {
		brief.WriteString("\n### Verified findings\n")
		appendReviewFindings(brief, findings)
	}
	return nil
}

// appendSpikeDependants marks links a reviewer sees that were absent from the
// Investigator's brief when there is an Investigator result for the head.
func appendSpikeDependants(brief *strings.Builder, dependants []controlplane.SpikeDependant, author *controlplane.AttemptRecord) {
	brief.WriteString("\n## Open dependants\n\n")
	if len(dependants) == 0 {
		brief.WriteString("The spike has no open dependants.\n")
		return
	}
	for _, dependant := range dependants {
		title := dependant.Title
		if title == "" {
			title = "(title withheld)"
		}
		fmt.Fprintf(brief, "- #%d %s", dependant.Number, title)
		if author != nil && !slices.ContainsFunc(author.SpikeDependants, func(shown controlplane.SpikeDependant) bool {
			return shown.Number == dependant.Number
		}) {
			brief.WriteString(" (linked after the Investigator's brief)")
		}
		brief.WriteByte('\n')
	}
}
