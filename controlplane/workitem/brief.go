package workitem

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/measures"
)

type materialSource interface {
	IssueMaterial(context.Context, int, string) (admission.Material, error)
	PRMaterial(context.Context, int, string, string) (admission.Material, error)
	HeadAdmitted(context.Context, controlplane.Key, string, string) (bool, error)
}

func (r reconciler) brief(ctx context.Context, item itemRecord, f Facts, grant controlplane.Grant, generation int64, readyLabel, requiredSection string) (string, bool, error) {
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
		appendTriageBrief(&brief, f, grant, requiredSection)
		return brief.String(), true, nil
	}
	if role == planner || role == implementer || role == debugger {
		filed, err := r.filedWorkflows(ctx, item.Issue)
		if err != nil {
			return "", false, err
		}
		appendWorkflowContext(&brief, item, f.marked(), filed.Proposals)
		if err := appendJourneyContext(&brief, item); err != nil {
			return "", false, err
		}
	}
	if grant.WorkflowRequestGeneration != 0 && role == planner {
		fmt.Fprintf(&brief, "\nSupply only the missing operator workflow for pull request #%d at head %s. Return status workflow, without a plan or journey spec.\n", grant.BriefPR, grant.BriefPRHead)
		appendPlan(&brief, latestPlan(item.Plans))
	}
	if grant.JourneyRequestGeneration != 0 && role == planner {
		fmt.Fprintf(&brief, "\nSupply only the missing journey spec for pull request #%d at head %s. Return status journey, without a plan.\n", grant.BriefPR, grant.BriefPRHead)
		appendPlan(&brief, latestPlan(item.Plans))
	}
	if role == planner && f.activeStop().phase == ToPlan {
		appendHandovers(&brief, f)
		appendLatestReview(&brief, f)
	}
	if role == implementer || role == debugger {
		appendPlan(&brief, latestPlan(item.Plans))
	}
	if role == investigator {
		fmt.Fprintf(&brief, "\n## Follow-up requirements\n\nRequired section: %s\n\n", requiredSection)
		if grant.SpikeFiledByLoop {
			brief.WriteString("The control loop filed this spike. Follow-ups may be tasks or designs only.\n")
		} else {
			brief.WriteString("The control loop did not file this spike. Follow-ups may be tasks, designs or spikes.\n")
		}
		appendSpikeDependants(&brief, grant.SpikeDependants)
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

func appendWorkflowContext(brief *strings.Builder, item itemRecord, marked bool, proposals []filing.WorkflowDraft) {
	fmt.Fprintf(brief, "\nObserved user-facing mark: %t.\n", marked)
	if current := item.currentWorkflow(); current != nil {
		fmt.Fprintf(brief, "\n## Workflow in force\n\nRevision %s\n\n%s", current.ID, current.Route.Markdown())
	} else {
		brief.WriteString("No operator workflow is in force.\n")
	}
	if len(proposals) != 0 {
		brief.WriteString("\n## Matched workflow proposals\n\nCheck each suggestion against the admitted issue and code. Adopt it only if it applies.\n")
		for _, proposal := range proposals {
			fmt.Fprintf(brief, "\nProposal from filing on #%d\n\n%s", proposal.Source, proposal.Workflow.Markdown())
		}
	}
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
	spec, err := json.MarshalIndent(item.Journey.Spec, "", "  ")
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

func appendTriageBrief(brief *strings.Builder, f Facts, grant controlplane.Grant, requiredSection string) {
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
	appendLatestReview(brief, f)
	if grant.BriefPR != 0 {
		fmt.Fprintf(brief, "\n## Open pull request #%d\n\nHead `%s`\n", grant.BriefPR, grant.BriefPRHead)
	}

	fmt.Fprintf(brief, "\n## Intake and replan options\n\nRequired section: %s\n\n", requiredSection)
	brief.WriteString("Replan decisions on offer: `redo`, `split`")
	if canChangePlan(plan) {
		brief.WriteString(", `change`")
	}
	brief.WriteString("\n\n## Attempt history\n\n")
	for _, a := range f.Attempts {
		fmt.Fprintf(brief, "- Generation %d, role %s, state %s, outcome %s, need %s\n",
			a.Generation, a.Role, a.State, a.Outcome, a.Need)
	}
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
		if !f.requestAttempt(a) || a.Generation <= releasedThrough || a.Need != "handover" || !authorStop(a) ||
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

func appendLatestReview(brief *strings.Builder, f Facts) {
	latest := f.latestReview()
	if latest.Generation == 0 {
		return
	}
	fmt.Fprintf(brief, "\n## Latest review\n\nVerdict `%s` on head `%s`\n", latest.Verdict, latest.Head)
	for _, a := range f.Attempts {
		if a.Generation == latest.Generation && len(a.Result) != 0 {
			fmt.Fprintf(brief, "\n%s\n", field.CodeBlock(string(a.Result)))
			break
		}
	}
}

// appendSpikeDependants lists the open dependants a follow-up's blocks may
// name, exactly as the grant fixed them.
func appendSpikeDependants(brief *strings.Builder, dependants []controlplane.SpikeDependant) {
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
		fmt.Fprintf(brief, "- #%d %s\n", dependant.Number, title)
	}
}
