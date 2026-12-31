package runner

import (
	"context"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
)

// Each kind owns its preparation step's outcome and its slot requirements.
// finish returns false when the common preparation error path must run.
type leaseKind struct {
	prepare            func(*Runner, context.Context, *apiv1.Lease, prepareInput) prepareOutcome
	finish             func(*Runner, *attempt, prepareOutcome) (bool, error)
	prepareSlots       func(*attempt) map[string]int32
	reservesModelSlots bool
	mirrorOnly         bool
}

var leaseKinds map[string]leaseKind

// Preparation and finish can reenter the scheduler, which uses this table.
func init() {
	leaseKinds = map[string]leaseKind{
		apitransport.KindRole: {
			prepare: (*Runner).prepareRoleLease,
			finish: func(r *Runner, a *attempt, outcome prepareOutcome) (bool, error) {
				if outcome.err != nil {
					if repair := a.readRepair; repair != nil {
						cause := outcome.cause
						if cause == "" {
							// Keep the classification for failures rebuilding a parked repair's setup.
							cause = apitransport.CauseExecution
						}
						return true, r.failReadRepair(a, repair.result, cause, outcome.err)
					}
					return false, nil
				}
				a.prepared = outcome.step.(*prepared)
				if repair := a.readRepair; repair != nil {
					if cause, err := r.prepareReadRepairTurn(a, repair.result, repair.session, repair.brief); err != nil {
						return true, r.failReadRepair(a, repair.result, cause, err)
					}
					return true, nil
				}
				if a.prepared.role.Access == agent.Write {
					a.delivery = &deliveryJob{round: 1, usageFinal: true}
				}
				return true, nil
			},
			prepareSlots:       rolePrepareSlots,
			reservesModelSlots: true,
		},
		apitransport.KindGate: {
			prepare: (*Runner).prepareGate,
			finish: func(r *Runner, a *attempt, outcome prepareOutcome) (bool, error) {
				gate, ok := outcome.step.(*apiv1.GateResult)
				if !ok {
					return false, nil
				}
				return true, r.endAttempt(a, &apiv1.AttemptResult{
					Outcome:       string(measures.OutcomeDone),
					UsageSequence: 1,
					Gate:          gate,
				})
			},
			prepareSlots: buildPrepareSlots,
		},
		apitransport.KindSpread: {
			prepare: (*Runner).prepareSpread,
			finish: func(r *Runner, a *attempt, outcome prepareOutcome) (bool, error) {
				report, ok := outcome.step.(*apiv1.SpreadResult)
				if !ok {
					return false, nil
				}
				return true, r.endAttempt(a, &apiv1.AttemptResult{
					Outcome: string(measures.OutcomeDone),
					Spread:  report,
				})
			},
			prepareSlots: func(*attempt) map[string]int32 { return nil },
			mirrorOnly:   true,
		},
		apitransport.KindRebase: {
			prepare: (*Runner).prepareRebase,
			finish: func(r *Runner, a *attempt, outcome prepareOutcome) (bool, error) {
				step, ok := outcome.step.(rebaseStep)
				if !ok {
					return false, nil
				}
				if outcome.err != nil {
					return false, nil
				}
				switch {
				case step.conflict != nil:
					a.rebaseConflict, a.rebaseHandover = step.conflict, step.result
					return true, nil
				case step.prepared != nil:
					a.prepared = step.prepared
					return true, nil
				case step.result != nil:
					result := &apiv1.AttemptResult{Outcome: string(measures.OutcomeDone), Rebase: step.result}
					if step.result.GetStatus() == "pushed" {
						return true, r.finishPassingPush(a, step.result.GetCommit(), step.env.ID, result)
					}
					return true, r.endAttempt(a, result)
				case step.tip != "":
					a.rebased, a.firstConflict = step.tip, step.firstConflict
					return true, nil
				}
				return false, nil
			},
			prepareSlots: func(a *attempt) map[string]int32 {
				if a.rebased == "" && a.rebaseConflict == nil {
					return nil
				}
				return buildPrepareSlots(a)
			},
		},
	}
}

func buildPrepareSlots(*attempt) map[string]int32 {
	return map[string]int32{"build": 1}
}

func rolePrepareSlots(a *attempt) map[string]int32 {
	slots := buildPrepareSlots(a)
	if vm := a.lease.GetSlots()["vm"]; a.lease.GetRole() == "journey-runner" && vm > 0 {
		slots["vm"] = vm
	}
	return slots
}

func kindOf(lease *apiv1.Lease) (leaseKind, bool) {
	kind, ok := leaseKinds[lease.GetKind()]
	return kind, ok
}
