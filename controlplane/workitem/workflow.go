package workitem

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

type workflowRevision struct {
	ID             string                 `json:"id"`
	Route          roles.OperatorWorkflow `json:"route"`
	Original       bool                   `json:"original,omitempty"`
	Generation     int64                  `json:"generation,omitempty"`
	PlanGeneration int64                  `json:"plan_generation,omitempty"`
	Head           string                 `json:"head,omitempty"`
	MarkReady      bool                   `json:"mark_ready,omitempty"`
	Post           github.KeyedCreate     `json:"post"`
}

type workflowUse struct {
	Revision       string `json:"revision,omitempty"`
	Generation     int64  `json:"generation,omitempty"`
	PlanGeneration int64  `json:"plan_generation,omitempty"`
	Head           string `json:"head,omitempty"`
	Salvage        string `json:"salvage,omitempty"`
}

func (item *itemRecord) currentWorkflow() *workflowRevision {
	if len(item.Workflows) == 0 {
		return nil
	}
	return &item.Workflows[len(item.Workflows)-1]
}

func (item *itemRecord) acceptWorkflow(source string, generation, cycle int64, head string, route *roles.OperatorWorkflow) {
	if generation <= item.WorkflowUse.Generation {
		return
	}
	current := item.currentWorkflow()
	if route != nil && (current == nil || current.Route != *route) {
		if current != nil {
			item.Journey = nil
			item.JourneyRequest = nil
		}
		item.Workflows = append(item.Workflows, workflowRevision{
			ID: "attempt/" + source, Route: *route, Generation: generation, PlanGeneration: cycle, Head: head,
		})
		current = item.currentWorkflow()
	}
	if current != nil {
		item.WorkflowUse = workflowUse{Revision: current.ID, Generation: generation, PlanGeneration: cycle, Head: head}
	}
}

func (r reconciler) filedWorkflows(ctx context.Context, issue int) (filing.IssueWorkflows, error) {
	source, ok := r.filer.(interface {
		Workflows(context.Context, int) (filing.IssueWorkflows, error)
	})
	if !ok {
		return filing.IssueWorkflows{}, nil
	}
	return source.Workflows(ctx, issue)
}

func (item *itemRecord) seedWorkflow(draft *filing.WorkflowDraft) {
	item.WorkflowSeeded = true
	if draft == nil || draft.Workflow == nil || item.currentWorkflow() != nil {
		return
	}
	id := fmt.Sprintf("filing/%d/%s", draft.Source, draft.Key)
	item.Workflows = append(item.Workflows, workflowRevision{ID: id, Route: *draft.Workflow, Original: true})
	item.WorkflowUse.Revision = id
}

func (f Facts) requestAttempt(a controlplane.AttemptRecord) bool {
	return a.JourneyRequestGeneration == f.journeyRequestGeneration &&
		a.WorkflowRequestGeneration == f.workflowRequestGeneration
}

func plannerRequest(grant controlplane.Grant) string {
	switch {
	case grant.Role != planner:
		return ""
	case grant.WorkflowRequestGeneration != 0:
		return "workflow"
	case grant.JourneyRequestGeneration != 0:
		return "journey"
	default:
		return "plan"
	}
}

func matchesBriefPR(pr *PRFact, grant controlplane.Grant) bool {
	if grant.BriefPR == 0 {
		return pr == nil || pr.Closed || pr.Merged
	}
	return pr != nil && pr.Number == grant.BriefPR && pr.Head == grant.BriefPRHead && !pr.Closed && !pr.Merged
}

func workflowDiscovery(a controlplane.AttemptRecord) bool {
	if a.Role != implementer && a.Role != debugger {
		return false
	}
	var result struct{ Status string }
	return json.Unmarshal(a.Result, &result) == nil && result.Status == "workflow"
}

func (item itemRecord) legacyJourney() bool {
	return item.Journey != nil && item.Journey.WorkflowRevision == "" && len(item.Workflows) == 0
}

func (item itemRecord) needsWorkflow(f Facts) bool {
	return len(item.Workflows) == 0 && !item.legacyJourney() && (item.JourneyRequired || f.marked()) &&
		f.PR != nil && f.PR.Head != "" && (!f.PR.Closed || f.PR.Merged)
}

func (f Facts) marked() bool {
	return f.IssueUserFacing || f.PR != nil && f.PR.UserFacing
}

func (r reconciler) checkWorkflowRequest(ctx context.Context, key controlplane.Key, f Facts, a controlplane.AttemptRecord) error {
	row, err := r.store.Get(ctx, key)
	if err != nil {
		return err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return err
	}
	if err := item.checkWorkflowRequest(f, a); err != nil {
		return err
	}
	return r.checkWorkflowAdmission(ctx, key, item.Issue, f, a.BriefPRHead)
}

func (item itemRecord) checkWorkflowRequest(f Facts, a controlplane.AttemptRecord) error {
	req := item.WorkflowRequest
	if item.WorkflowUse.Generation == a.Generation {
		return nil
	}
	if !item.needsWorkflow(f) || req == nil || req.Generation != a.WorkflowRequestGeneration ||
		req.PlanGeneration != latestPlan(item.Plans).Generation || req.PR != f.PR.Number || req.Head != f.PR.Head ||
		a.Role == planner && (a.Generation != req.Generation || a.StartHead != req.Head ||
			a.BriefPR != req.PR || a.BriefPRHead != req.Head) {
		return invalidStop("workflow", "request no longer applies to this change")
	}
	return nil
}

func (r reconciler) checkWorkflowAdmission(ctx context.Context, key controlplane.Key, issue int, f Facts, head string) error {
	cfg, _, _ := r.store.Target()
	material, err := r.material.IssueMaterial(ctx, issue, cfg.Work.ReadyLabel)
	if err != nil {
		return err
	}
	if !material.Admitted {
		return invalidStop("workflow", "issue admission was withdrawn")
	}
	if f.PR != nil && head != "" {
		admitted, err := r.material.HeadAdmitted(ctx, key, Branch(issue), head)
		if err != nil {
			return err
		}
		if !admitted {
			return invalidStop("workflow", "head admission was withdrawn")
		}
	}
	return nil
}

func (r reconciler) recordWorkflowAnswer(ctx context.Context, key controlplane.Key, issue int, f Facts, a controlplane.AttemptRecord) (bool, error) {
	if _, err := r.readResultFiles(ctx, a); err != nil {
		return false, err
	}
	var result struct {
		Status   string                  `json:"status"`
		Workflow *roles.OperatorWorkflow `json:"workflow"`
	}
	if err := json.Unmarshal(a.Result, &result); err != nil {
		return false, err
	}
	if result.Status != "workflow" || result.Workflow == nil {
		return false, invalidStop("workflow", "expected a complete workflow answer")
	}
	row, err := r.store.Get(ctx, key)
	if err != nil {
		return false, err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return false, err
	}
	if item.WorkflowUse.Generation == a.Generation {
		return true, nil
	}
	cycle := latestPlan(item.Plans).Generation
	if a.Generation <= item.WorkflowUse.Generation || a.WorkflowContext != nil && a.WorkflowPlanGeneration != cycle ||
		a.Generation < nextGeneration(f.Attempts)-1 || f.IssueClosed && a.WorkflowRequestGeneration == 0 {
		return false, invalidStop("workflow", "answer was superseded")
	}
	head := a.StartHead
	var salvage string
	if a.WorkflowRequestGeneration != 0 {
		if err := item.checkWorkflowRequest(f, a); err != nil {
			return false, err
		}
		if err := r.checkWorkflowAdmission(ctx, key, issue, f, head); err != nil {
			return false, err
		}
	} else {
		pushes, err := r.store.Pushes(ctx, a.ID)
		if err != nil {
			return false, err
		}
		for _, push := range pushes {
			if push.Kind != controlplane.PushSalvage {
				continue
			}
			if push.Outcome == controlplane.PushPending {
				return false, nil
			}
			if push.Outcome == controlplane.PushHeld && push.Replaces == head {
				salvage = push.Commit
			}
		}
		if !matchesBriefPR(f.PR, a.Grant) {
			return false, invalidStop("workflow", "answer belongs to a superseded pull request or head")
		}
		admittedHead := ""
		if a.BriefPR != 0 {
			admittedHead = head
		}
		if err := r.checkWorkflowAdmission(ctx, key, issue, f, admittedHead); err != nil {
			return false, err
		}
		if current := item.currentWorkflow(); current != nil && current.Route == *result.Workflow {
			return false, invalidStop("workflow", "workflow repeats the route in force")
		}
	}
	item.acceptWorkflow(a.ID, a.Generation, cycle, head, result.Workflow)
	item.WorkflowUse.Salvage = salvage
	item.WorkflowRequest = nil
	return true, r.saveItemStep(ctx, key, &row, item, "workflow:"+a.ID)
}

const workflowCommentKind = "operator-workflow"

func (item *itemRecord) workflowPending() bool {
	current := item.currentWorkflow()
	return current != nil && (!current.MarkReady || !current.Original && current.Post.ObjectID == 0)
}

func (item *itemRecord) workflowPublicationNeeded(now time.Time) bool {
	return item.workflowPending() || slices.ContainsFunc(item.Workflows, func(rev workflowRevision) bool { return rev.Post.Watching(now) })
}

func (r reconciler) publishWorkflows(ctx context.Context, key controlplane.Key, item itemRecord, f Facts, cfg target.Config) (time.Duration, error) {
	now := r.now()
	if f.Hold || !item.workflowPublicationNeeded(now) || f.IssueClosed && (f.PR == nil || !f.PR.Merged) {
		return 0, nil
	}
	row, err := r.store.Get(ctx, key)
	if err != nil {
		return 0, err
	}
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return 0, err
	}
	material, err := r.material.IssueMaterial(ctx, item.Issue, cfg.Work.ReadyLabel)
	if err != nil || !material.Admitted {
		return 0, err
	}
	issue, err := r.issues.RefreshIssue(ctx, item.Issue)
	if err != nil {
		return 0, err
	}
	if slices.ContainsFunc(slices.Collect(maps.Keys(issue.Labels)), isActionNeeded) {
		return 0, nil
	}
	if f.PR != nil && f.PR.Head != "" && (!f.PR.Closed || f.PR.Merged) {
		admitted, err := r.material.HeadAdmitted(ctx, key, Branch(item.Issue), f.PR.Head)
		if err != nil || !admitted {
			return 0, err
		}
	}
	current := item.currentWorkflow()
	if item.workflowPending() {
		if len(cfg.Labels.UserFacing) != 0 {
			// Observe aliases before a write and again on the next pass if
			// the response was lost or membership has yet to become visible.
			marked := func(issue github.Issue) bool {
				return cfg.Labels.Read(slices.Collect(maps.Keys(issue.Labels)), issue.Type).UserFacing
			}
			if !marked(issue) {
				if err := r.repo.EnsureLabel(ctx, item.Issue, cfg.Labels.UserFacing[0]); err != nil {
					return 0, err
				}
				issue, err = r.issues.RefreshIssue(ctx, item.Issue)
				if err != nil || !marked(issue) {
					return interval, err
				}
			}
			item.JourneyRequired = true
			// RefreshIssue leaves the cache intact. The next brief must
			// observe the confirmed membership through the ordinary read.
			if !f.IssueUserFacing {
				r.issues.InvalidateIssue(item.Issue)
			}
		}
		current.MarkReady = true
		if err := r.saveItemProgress(ctx, key, &row, item); err != nil {
			return 0, err
		}
	}
	var after time.Duration
	scope := newCommentScope(r, key, item.Issue, workflowCommentKind, now)
	for i := range item.Workflows {
		rev := &item.Workflows[i]
		if !rev.Original {
			scope.posts[attemptKey(item.Issue, rev.ID)] = &rev.Post
		}
	}
	for i := range item.Workflows {
		rev := &item.Workflows[i]
		if rev.Original || rev.Post.ObjectID != 0 && !rev.Post.Watching(now) {
			continue
		}
		marker := attemptKey(item.Issue, rev.ID)
		heading := fmt.Sprintf("Operator workflow revision %s.", field.CodeSpan(field.Neutralise(rev.ID)))
		if i > 0 {
			heading += fmt.Sprintf(" Supersedes %s.", field.CodeSpan(field.Neutralise(item.Workflows[i-1].ID)))
		}
		body := heading + "\n\n" + rev.Route.Markdown() + "\n" + issues.Marker(issues.ToolPrefix, workflowCommentKind, marker)
		if len(body) > github.TextLimit {
			return 0, fmt.Errorf("operator workflow comment exceeds the issue comment limit")
		}
		wait, err := scope.step(ctx, marker, &rev.Post, body, func(ctx context.Context) error {
			return r.saveItemProgress(ctx, key, &row, item)
		})
		after = controlplane.Sooner(after, wait)
		if err != nil {
			return after, err
		}
	}
	return after, nil
}

func workflowResume(f Facts, item itemRecord) (controlplane.AttemptRecord, bool) {
	for _, a := range slices.Backward(f.Attempts) {
		if !f.requestAttempt(a) || !isAuthor(a.Role) || a.EnvironmentError != "" {
			continue
		}
		return a, appliedAuthor(a) && workflowDiscovery(a) && item.WorkflowUse.Generation == a.Generation &&
			a.WorkflowStep != 0 && a.WorkflowPlanGeneration == latestPlan(item.Plans).Generation
	}
	return controlplane.AttemptRecord{}, false
}
