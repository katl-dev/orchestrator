package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
)

// recoverJourneySpec supplies the selection for records whose accepted attempts
// already contain specs. An absent selection can also mean the current cycle
// has no spec, so only inspect applied results in that cycle.
func (r reconciler) recoverJourneySpec(ctx context.Context, key controlplane.Key, row *controlplane.Resource, item *itemRecord, attempts []controlplane.AttemptRecord) error {
	if item.Journey != nil {
		return nil
	}
	plan := latestPlan(item.Plans)
	for _, attempt := range slices.Backward(attempts) {
		if attempt.Generation < plan.Generation {
			break
		}
		if attempt.State != measures.StateSettled || attempt.Settlement != measures.SettlementApplied ||
			attempt.Outcome != measures.OutcomeDone || attempt.EnvironmentError != "" || attempt.JourneyRequestGeneration != 0 {
			continue
		}
		var result struct {
			Status  string             `json:"status"`
			Journey *roles.JourneySpec `json:"journey"`
		}
		if err := json.Unmarshal(attempt.Result, &result); err != nil || result.Journey == nil {
			continue
		}
		var head string
		switch attempt.Role {
		case planner:
			if result.Status != "plan" || plan.Generation != attempt.Generation ||
				(plan.Attempt != "" && plan.Attempt != attempt.ID) {
				continue
			}
			template, err := roles.Load(planner)
			if err != nil {
				return err
			}
			if err := template.Validate(attempt.Result, roles.Context{}); err != nil {
				continue
			}
			head = plan.Head
		case implementer, debugger:
			// A settled author result without a moved push did not publish
			// a delivery and need not even have passed result validation.
			if _, err := deliveryMessage(attempt); err != nil {
				var invalid *roles.Invalid
				if errors.As(err, &invalid) {
					continue
				}
				return err
			}
			pushes, err := r.store.Pushes(ctx, attempt.ID)
			if err != nil {
				return err
			}
			commit, pending := deliveryPushHead(pushes)
			if pending || commit == "" {
				continue
			}
			head = commit
		default:
			continue
		}
		item.selectJourney(attempt.Generation, head, result.Journey)
		// The selected generation makes recovery a no-op on later passes;
		// the write fences against a concurrent change of plan cycle.
		return r.saveItemProgress(ctx, key, row, *item)
	}
	return nil
}

// requestJourneySpec runs after delivery work has had its opportunity to
// dispatch. Its request survives a restart before or after the lease grant.
func (r reconciler) requestJourneySpec(ctx context.Context, key controlplane.Key, item itemRecord, f Facts, readyLabel string) (time.Duration, error) {
	generation := nextGeneration(f.Attempts)
	if item.requestedJourney(f.PR) {
		req := item.JourneyRequest
		// Reuse the stopped-attempt routing for this request alone. Normal
		// delivery's phase and author history must not depend on it.
		stopFacts := f
		stopFacts.journeyRequestGeneration = req.Generation
		stop := stopFacts.currentStop()
		switch stop.phase {
		case WaitMaintainer:
			return r.keepStopHold(ctx, key, item.Issue, stop, 0, nil)
		case ToTriage:
			if f.Hold || f.Unanswered || !stop.grantTriager {
				return 0, nil
			}
			oversized, err := r.dispatch(ctx, key, item, stopFacts, 0, triager, generation, readyLabel, nil, req)
			if err != nil || !oversized {
				return 0, err
			}
			stop.holdReason = oversizedTriageReason
			return r.keepStopHold(ctx, key, item.Issue, stop, 0, nil)
		}
	}
	if f.Hold || f.Unanswered {
		return 0, nil
	}
	req := journeyRequest{
		Generation: generation, PlanGeneration: latestPlan(item.Plans).Generation,
		PR: f.PR.Number, Head: f.PR.Head,
	}
	if item.JourneyRequest == nil || *item.JourneyRequest != req {
		// The phase write may have advanced the row. Record the request
		// before offering demand; repeats use the same next generation.
		row, err := r.store.Get(ctx, key)
		if err != nil {
			return 0, err
		}
		if err := json.Unmarshal(row.Data, &item); err != nil {
			return 0, err
		}
		if !item.needsJourneySpec(f.PR) || latestPlan(item.Plans).Generation != req.PlanGeneration {
			r.store.Requeue(key)
			return 0, nil
		}
		item.JourneyRequest = &req
		if err := r.saveItemProgress(ctx, key, &row, item); err != nil {
			return 0, err
		}
	}
	_, err := r.dispatch(ctx, key, item, f, 0, planner, generation, readyLabel, nil, &req)
	return 0, err
}

func (r reconciler) checkJourneyRequest(ctx context.Context, key controlplane.Key, pr *PRFact, attempt controlplane.AttemptRecord) error {
	row, err := r.store.Get(ctx, key)
	if err != nil {
		return err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return err
	}
	return item.checkJourneyRequest(pr, attempt)
}

func (item itemRecord) checkJourneyRequest(pr *PRFact, attempt controlplane.AttemptRecord) error {
	// If a crash occurred after recording the answer, settlement can finish
	// without applying the result again.
	if item.Journey != nil && item.Journey.Generation == attempt.Generation {
		return nil
	}
	if !item.requestedJourney(pr) || item.JourneyRequest.Generation != attempt.JourneyRequestGeneration ||
		attempt.Role == planner && (item.JourneyRequest.Generation != attempt.Generation ||
			attempt.BriefPR != pr.Number || attempt.BriefPRHead != pr.Head || attempt.StartHead != pr.Head) {
		return &roles.Invalid{Problems: []roles.Problem{{Path: "journey", Message: "request no longer applies to this change"}}}
	}
	return nil
}

func (r reconciler) settleJourneySpec(ctx context.Context, key controlplane.Key, pr *PRFact, attempt controlplane.AttemptRecord) error {
	row, err := r.store.Get(ctx, key)
	if err != nil {
		return err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return err
	}
	if err := item.checkJourneyRequest(pr, attempt); err != nil {
		return err
	}
	if _, err := r.readResultFiles(ctx, attempt); err != nil {
		return err
	}
	var result struct {
		Status  string             `json:"status"`
		Journey *roles.JourneySpec `json:"journey"`
	}
	if err := json.Unmarshal(attempt.Result, &result); err != nil {
		return err
	}
	if result.Status != "journey" || result.Journey == nil {
		return &roles.Invalid{Problems: []roles.Problem{{Path: "status", Message: "expected journey"}}}
	}
	// Persist the selection and retire the request in one revision-fenced
	// write. The selected generation identifies a replay before settlement.
	item.selectJourney(attempt.Generation, attempt.StartHead, result.Journey)
	return r.saveItemProgress(ctx, key, &row, item)
}
