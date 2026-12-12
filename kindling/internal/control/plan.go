package control

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// planJob asks the planner for an initial or replacement plan. The ledger
// records the attempt before the plan itself. A stop between those records
// costs a repeated plan, and a missing display is retried from its record.
func (s *Kindling) planJob(ctx context.Context, o observed) error {
	n := o.issue.Number
	profile := escalate(o.ledger, config.RolePlanner, s.config().Roles[config.RolePlanner].Profiles, 0)
	started := time.Now()
	work, env, _, err := s.readOnlyCheckout(ctx, n, "origin/"+s.defaultBranch)
	if err != nil {
		return err
	}
	brief, err := s.planBrief(ctx, o)
	if err != nil {
		return err
	}
	rec := Attempt{Role: config.RolePlanner, Profile: profile, EnvID: env.ID, Started: started}
	run, err := s.runAgent(ctx, n, &rec, env, work, agentTurn{text: brief}, nil, nil)
	if err != nil {
		return err
	}

	var result plannerResult
	read := func(run agentRun) ([]string, error) {
		rec.Outcome, rec.Detail = run.outcome, run.detail
		if run.outcome != "" {
			return nil, nil
		}
		result = plannerResult{}
		switch err := json.Unmarshal(run.result, &result); {
		case err != nil:
			rec.Outcome, rec.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
		case result.Status == outcomeStopped:
			problems := validateNeed(rec.Role, result.Need)
			if len(problems) == 0 {
				rec.stop(result.Need)
			}
			return problems, nil
		case result.Status == outcomeMet:
			return nil, s.checkMet(ctx, work, result.Met, &rec)
		case result.Status != "plan" || strings.TrimSpace(result.Plan) == "":
			rec.Outcome, rec.Detail = outcomeFailed, "returned no plan"
		default:
			rec.Outcome = outcomeDone
		}
		return nil, nil
	}
	problems, err := read(run)
	if err != nil {
		return err
	}
	if err := s.repairResult(ctx, n, &rec, env, work, brief, "result", run, nil, problems, read); err != nil {
		return err
	}
	if err := s.appendAttempt(ctx, n, rec); err != nil {
		return err
	}
	if rec.Outcome != outcomeDone {
		return nil
	}
	plan := Plan{Started: started, Profile: profile, Text: result.Plan, Risk: result.Risk}
	return s.recordDisplay(ctx, n, func(d *issueDocument) {
		addRecord(&d.Plans, plan, n, keyMarker(kindPlan, timeKey(started)), renderPlan(plan))
	})
}
