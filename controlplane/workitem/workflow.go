package workitem

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/roles"
)

type workflowRevision struct {
	ID             string                 `json:"id"`
	Route          roles.OperatorWorkflow `json:"route"`
	Generation     int64                  `json:"generation,omitempty"`
	PlanGeneration int64                  `json:"plan_generation,omitempty"`
	Head           string                 `json:"head,omitempty"`
}

// workflowUse records the last answer covering the route in force, including
// answers that kept the same revision.
type workflowUse struct {
	Generation     int64  `json:"generation"`
	PlanGeneration int64  `json:"plan_generation"`
	Head           string `json:"head"`
}

func (item *itemRecord) currentWorkflow() *workflowRevision {
	if len(item.Workflows) == 0 {
		return nil
	}
	return &item.Workflows[len(item.Workflows)-1]
}

// filedWorkflow returns the route seeded from the issue's original draft,
// whether or not a correction has replaced it. Only a seed has no generation.
func (item *itemRecord) filedWorkflow() *roles.OperatorWorkflow {
	if len(item.Workflows) == 0 || item.Workflows[0].Generation != 0 {
		return nil
	}
	return &item.Workflows[0].Route
}

func (item *itemRecord) seedWorkflow(draft *filing.WorkflowDraft) {
	item.WorkflowSeeded = true
	if draft == nil || draft.Workflow == nil || item.currentWorkflow() != nil {
		return
	}
	id := fmt.Sprintf("filing/%d/%s", draft.Source, draft.Key)
	item.Workflows = append(item.Workflows, workflowRevision{ID: id, Route: *draft.Workflow})
}

func (item *itemRecord) acceptWorkflow(source string, generation, cycle int64, head string, route *roles.OperatorWorkflow) string {
	current := item.currentWorkflow()
	if generation > item.WorkflowUse.Generation {
		if route != nil && (current == nil || current.Route != *route) {
			item.Workflows = append(item.Workflows, workflowRevision{
				ID:             "attempt/" + source,
				Route:          *route,
				Generation:     generation,
				PlanGeneration: cycle,
				Head:           head,
			})
			current = item.currentWorkflow()
		}
		if current != nil {
			item.WorkflowUse = workflowUse{Generation: generation, PlanGeneration: cycle, Head: head}
		}
	}
	if current == nil {
		return ""
	}
	return current.ID
}

// checkWorkflowAnswer uses the snapshot the result write will fence, so a
// plan recorded during the live reads cannot be superseded by this answer.
func (r reconciler) checkWorkflowAnswer(ctx context.Context, item *itemRecord, f Facts, a controlplane.AttemptRecord) error {
	if f.IssueClosed || f.PR != nil && f.PR.Merged && !f.ReopenedAfterMerge {
		return invalidStop("workflow", "the issue has closed or its pull request has merged")
	}
	if a.Generation <= max(item.WorkflowUse.Generation, latestPlan(item.Plans).Generation) {
		return invalidStop("workflow", "the answer was superseded")
	}
	if a.Role != planner {
		if f.PR != nil && !f.PR.Closed && !f.PR.Merged {
			if a.StartHead != f.PR.Head {
				return invalidStop("workflow", "the pull request head moved")
			}
		} else if a.InitialBranchHead == nil {
			return invalidStop("workflow", "the pull request is no longer open")
		}
	}
	issue, err := r.issues.RefreshIssue(ctx, item.Issue)
	if err != nil {
		return err
	}
	if issue.State == "CLOSED" {
		return invalidStop("workflow", "the issue has closed")
	}
	cfg, _, _ := r.store.Target()
	material, err := r.material.IssueMaterial(ctx, item.Issue, cfg.Work.ReadyLabel)
	if err != nil {
		return err
	}
	if !material.Admitted {
		return invalidStop("workflow", "issue admission was withdrawn")
	}
	return nil
}

func workflowDiscovery(a controlplane.AttemptRecord) bool {
	var result struct{ Status string }
	return json.Unmarshal(a.Result, &result) == nil && result.Status == "workflow"
}

func (r reconciler) recordWorkflowAnswer(ctx context.Context, issue int, f Facts, a controlplane.AttemptRecord) error {
	return recordItemResult(ctx, r.store, issue, "workflow:"+a.ID, func(item *itemRecord) error {
		// Earlier check rounds can leave report.md in the stored files. The
		// workflow answer is entirely in the result, so validate it alone.
		if _, err := validateStoredResult(a); err != nil {
			return err
		}
		var result struct {
			Workflow *roles.OperatorWorkflow `json:"workflow"`
		}
		if err := json.Unmarshal(a.Result, &result); err != nil {
			return err
		}
		if err := r.checkWorkflowAnswer(ctx, item, f, a); err != nil {
			return err
		}
		item.acceptWorkflow(a.ID, a.Generation, latestPlan(item.Plans).Generation, a.StartHead, result.Workflow)
		return nil
	})
}
