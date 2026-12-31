package workitem

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
)

// workflowProposalLimit bounds the matched proposals in one brief. Matches
// accumulate across filings, and a lease must fit in one sync reply.
const workflowProposalLimit = 64 << 10

type materialSource interface {
	IssueMaterial(context.Context, int, string) (admission.Material, error)
	IssueMaterialFromSnapshot(context.Context, github.Issue, string) (admission.Material, error)
	PRMaterial(context.Context, int, string, string) (admission.Material, error)
	HeadAdmitted(context.Context, controlplane.Key, string, string) (bool, error)
}

func (r reconciler) brief(ctx context.Context, item itemRecord, f Facts, grant *controlplane.Grant, result *controlplane.ResultContext, generation int64, readyLabel, requiredSection string) (string, bool, error) {
	var issue admission.Material
	var err error
	if f.confirmedIssue != nil {
		issue, err = r.material.IssueMaterialFromSnapshot(ctx, *f.confirmedIssue, readyLabel)
	} else {
		issue, err = r.material.IssueMaterial(ctx, item.Issue, readyLabel)
	}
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
	body := issue.Body.String()
	if filed := item.filedWorkflow(); result != nil && filed != nil {
		// The section for the route in force shows the current revision. The
		// route displayed at filing would contradict it after a correction.
		body = filing.WithoutWorkflow(body, *filed)
	}
	appendMaterial(&brief, issue, body)
	if role == triager {
		stop := f.activeStop()
		limits := stop.triageBound
		if limits == nil {
			current := f.triageLimits()
			limits = &current
		}
		grant.Triage = &controlplane.TriageInput{
			SourceRevision:  triageSourceRevision(issue),
			RewriteRevision: issue.RewriteRevision,
			Plan:            latestPlan(f.Plans).Generation,
			Stop:            stop.cause(),
			PriorMergedPRs:  f.priorMergedPRs,
			Mode:            stop.triageMode,
			Limits:          limits,
		}
		if grant.BriefPR != 0 && f.PR != nil {
			grant.Triage.PRBase = f.PR.Base
		}
		grant.Triage.ScopeChoices = f.triageScopeChoices(grant.Triage)
		if err := appendTriageBrief(&brief, f, stop, *grant, requiredSection); err != nil {
			return "", false, err
		}
		return brief.String(), true, nil
	}
	if result != nil {
		planning := result.RequestKind == "plan"
		appendWorkflowContext(&brief, item)
		if planning {
			appendPlanWorkflowRequirements(&brief, *result)
		}
		if err := appendJourneyContext(&brief, item, result); err != nil {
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
		appendMaterial(&brief, material, material.Body.String())
	}
	if role == implementer && requiredSection != "" {
		fmt.Fprintf(&brief, "\n## Follow-up requirements\n\nStart the acceptance section of each follow-up body on its own line with %s followed by observable criteria.\n", field.CodeSpan("**"+requiredSection+":**"))
	}
	return brief.String(), true, nil
}

func appendWorkflowContext(brief *strings.Builder, item itemRecord) {
	brief.WriteString("\n## Workflow in force\n\n")
	if current := item.currentWorkflow(); current != nil {
		fmt.Fprintf(brief, "Revision %s\n\n%s", current.ID, current.Route.Markdown())
	} else {
		brief.WriteString("No operator workflow is in force.\n")
	}
}

func (r reconciler) appendWorkflowProposals(ctx context.Context, job *controlplane.Job, item itemRecord) error {
	if r.filer == nil {
		return nil
	}
	workflows, err := r.filer.Workflows(ctx, item.Issue)
	if err != nil {
		return err
	}
	proposals := workflows.Proposals
	if current := item.currentWorkflow(); current != nil {
		proposals = slices.DeleteFunc(proposals, func(proposal filing.WorkflowDraft) bool {
			return current.Route == *proposal.Workflow
		})
	}
	if len(proposals) == 0 {
		return nil
	}

	// Proposals are optional. Size them against the assembled lease, after
	// admitted PR material and any fix context have been added.
	lease := r.leases.Assemble(*job)
	lease.Resume, lease.ResumeBrief = job.Resume, job.ResumeBrief
	fits := func(section string) bool {
		if len(section) > workflowProposalLimit {
			return false
		}
		lease.Brief = job.Brief + section
		return apiserver.LeaseFits(lease)
	}
	const heading = "\n## Matched workflow proposals\n\nCheck these suggestions against the admitted issue and code. Each takes effect only if adopted.\n"
	leftOut := len(proposals)
	omitted := func(count int) string {
		if count == 0 {
			return ""
		}
		return fmt.Sprintf("\nMatched proposals left out to bound this brief: %d.\n", count)
	}
	section := heading
	if !fits(section + omitted(leftOut)) {
		return nil
	}
	// Prefer proposals from the most recently filed sources.
	for _, proposal := range slices.Backward(proposals) {
		text := fmt.Sprintf("\nProposal from filing on #%d\n\n%s", proposal.Source, proposal.Workflow.Markdown())
		if fits(section + text + omitted(leftOut-1)) {
			section += text
			leftOut--
		}
	}
	job.Brief += section + omitted(leftOut)
	return nil
}

func appendPlanWorkflowRequirements(brief *strings.Builder, result controlplane.ResultContext) {
	brief.WriteString("\n## Plan workflow requirements\n\n")
	switch {
	case result.HasWorkflow:
		brief.WriteString("Return null `workflow` to keep the route in force. To correct it, supply a complete replacement.\n")
	case result.Marked:
		brief.WriteString("Supply a non-null `workflow`. A null `workflow` is refused for marked work without a route.\n")
	case result.MarkConfigured:
		brief.WriteString("Return null `workflow` if no operator route changes. If you supply a `workflow`, include a non-null `journey` in the same result.\n")
	default:
		brief.WriteString("You may supply a `workflow` without a `journey`.\n")
	}
}

func appendJourneyContext(brief *strings.Builder, item itemRecord, result *controlplane.ResultContext) error {
	switch {
	case result.Marked:
		brief.WriteString("\nThis change is user-facing. A journey is required.\n")
	case result.RequestKind == "plan" && result.MarkConfigured && !result.HasWorkflow:
		brief.WriteString("\nThis change has no recorded user-facing mark. A journey is required if this plan supplies a workflow.\n")
	default:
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

func appendMaterial(brief *strings.Builder, material admission.Material, body string) {
	if material.Admitted {
		fmt.Fprintf(brief, "%s\n\n%s\n", material.Title.String(), body)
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

func appendTriageBrief(brief *strings.Builder, f Facts, stop workStop, grant controlplane.Grant, requiredSection string) error {
	if stop.review.Generation != 0 {
		fmt.Fprintf(brief, "\n## Review stop\n\n%s\n", stop.reviewWhat)
	} else {
		fmt.Fprintf(brief, "\n## Typed need from attempt %d\n", stop.attempt.Generation)
		appendNeed(brief, stop.need)
		if stop.prerequisiteRefusal != "" {
			fmt.Fprintf(brief, "\n### Named prerequisites\n\n%s\n", field.Neutralise(stop.prerequisiteRefusal))
		}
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
	if grant.Triage.Mode == controlplane.TriageFinal {
		limits := *grant.Triage.Limits
		actions := (triageDecision{Input: grant.Triage}).finalTriageActions()
		fmt.Fprintf(brief, "\n## Final triage\n\n%s\n\n%s\n\nActions on offer: `%s`.\n\nAny other action is refused and goes to the maintainer.\n",
			finalTriageReason(limits), describeTriageLimits(limits), strings.Join(actions, "`, `"))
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
