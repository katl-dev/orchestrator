package runner

import (
	"encoding/json"
	"errors"

	"google.golang.org/protobuf/proto"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
)

type rebaseTurnKey struct {
	role, original string
}

type rebaseTurn struct {
	rebaseTurnKey
	conflicted, gitDir, status, tree string
	repair, session                  string
	report                           string
	priorFinal                       bool
}

const (
	rebaseRunning    = "running"
	rebaseResolved   = "resolved"
	rebaseHandedOver = "handed-over"
)

func rebaseRoleLease(lease *apiv1.Lease, role string) *apiv1.Lease {
	for _, grant := range lease.GetRebaseTurns() {
		if grant.GetRole() == role {
			view := proto.CloneOf(lease)
			view.Role, view.Profile = role, grant.GetProfile()
			view.Slots = map[string]int32{"agent": 1}
			return view
		}
	}
	return nil
}

// turnLease gives launch, adoption and slot accounting the model's view of
// the lease. The original lease still owns the rebase result and its push.
func (a *attempt) turnLease() *apiv1.Lease {
	if a.lease.GetKind() == apitransport.KindRebase {
		if a.prepared != nil && a.prepared.rebaseTurn != nil {
			return rebaseRoleLease(a.lease, a.prepared.rebaseTurn.role)
		}
		if a.rebaseTurn != nil {
			return rebaseRoleLease(a.lease, a.rebaseTurn.role)
		}
	}
	return a.lease
}

func (a *attempt) latestTurnUsage() *apiv1.UsageSnapshot {
	if a.lease.GetKind() == apitransport.KindRebase {
		return a.turnUsage[a.turnLease().GetRole()].GetUsage()
	}
	return a.usageLatest
}

func (a *attempt) rememberRebaseTurn(turn *rebaseTurn) {
	if a.rebaseTurns == nil {
		a.rebaseTurns = make(map[rebaseTurnKey]*rebaseTurn)
	}
	a.rebaseTurns[turn.rebaseTurnKey], a.rebaseTurn = turn, turn
}

func (a *attempt) rememberTurnUsage(usage *apiv1.TurnUsage) {
	if a.turnUsage == nil {
		a.turnUsage = make(map[string]*apiv1.TurnUsage)
	}
	a.turnUsage[usage.GetRole()] = usage
}

func (r *Runner) recordStartedTurn(a *attempt, delivery *deliveryTurn) error {
	updated := *a
	updated.phase = started
	if delivery == nil {
		if err := r.saveAttempt(&updated); err != nil {
			return err
		}
	} else {
		tx, err := r.db.Begin()
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		id := a.lease.GetAttemptId()
		turn := a.prepared.rebaseTurn
		if turn != nil {
			current := a.turnUsage[turn.role]
			next := *turn
			// A complete role total requires closing usage from every turn.
			next.priorFinal = current == nil || current.GetFinal()
			turn = &next
			if err := writeRebaseTurn(tx, id, turn); err != nil {
				return err
			}
			if turn.role == fixerRole {
				// A result repair starts another unit with the same first report.
				if _, err := tx.Exec("INSERT INTO rebase_fixes VALUES (?, ?) ON CONFLICT(attempt_id) DO NOTHING", id, turn.report); err != nil {
					return err
				}
			}
		}
		if err := saveDeliveryTurn(tx, id, delivery); err != nil {
			return err
		}
		if err := writeAttempt(tx, &updated); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if turn != nil {
			a.rememberRebaseTurn(turn)
		}
	}
	a.phase, a.turn = updated.phase, delivery
	if a.delivery != nil {
		a.delivery.step = runningTurn
	}
	return nil
}

func (r *Runner) saveRunningUsage(a *attempt, usage *agent.UsageReport) error {
	latest := a.latestTurnUsage()
	if a.rebaseTurn != nil {
		report := &apiv1.TurnUsage{Role: a.rebaseTurn.role, Usage: encodeUsage(usage, latest.GetSequence()+1)}
		if err := writeRebaseUsage(r.db, a.lease.GetAttemptId(), report); err != nil {
			return err
		}
		a.rememberTurnUsage(report)
		return nil
	}
	a.usageLatest = encodeUsage(usage, max(latest.GetSequence(), a.usageHeld)+1)
	return r.saveAttempt(a)
}

func (r *Runner) rebaseTurnEnded(a *attempt, result *apiv1.AttemptResult, session *agent.Session, usage *agent.UsageReport) error {
	turn := *a.rebaseTurn
	repair := turn.repair != ""
	turn.status, turn.repair, turn.session = rebaseHandedOver, "", ""
	if turn.role == fixerRole {
		// Keep the statuses accepted by existing runner databases. A resolved
		// fixer row with its original tree means to push the pre-fixer rebase.
		turn.status = rebaseResolved
	}
	if result.GetOutcome() == string(measures.OutcomeDone) {
		if _, safe := r.screenResult(a, result); safe {
			template, err := r.loadRole(turn.role)
			if err != nil {
				return err
			}
			turn.applyResult(template, result.GetBody(), session, repair)
		}
	}

	latest := a.latestTurnUsage()
	snapshot := encodeUsage(usage, latest.GetSequence()+1)
	if len(usage.Tokens) == 0 && latest != nil {
		// A unit that exited without closing usage can still have emitted a
		// durable snapshot before the runner lost its stream.
		snapshot = proto.CloneOf(latest)
		snapshot.Sequence++
	}
	report := &apiv1.TurnUsage{Role: turn.role, Usage: snapshot, Final: turn.priorFinal && result.GetUsageFinal()}
	updated := *a
	updated.phase = waiting
	if a.stopRequested {
		updated.phase = ended
		updated.result = &apiv1.AttemptResult{Outcome: string(measures.OutcomeStopped), UsageSequence: 1}
	}

	// Before this commit, adoption decodes the same stream using its saved
	// usage baseline. After it, replay finds the turn row and uses its
	// resolution, hand-over or pending repair. finishPassingPush records the
	// push with the ended result, so an ended lease never replays a rebase.
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	id := a.lease.GetAttemptId()
	if err := writeRebaseTurn(tx, id, &turn); err != nil {
		return err
	}
	if err := writeRebaseUsage(tx, id, report); err != nil {
		return err
	}
	if err := writeAttempt(tx, &updated); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	a.phase, a.result = updated.phase, updated.result
	a.prepared, a.delivery, a.clock = nil, nil, nil
	a.rebaseConflict, a.rebaseHandover = nil, nil
	a.rememberRebaseTurn(&turn)
	a.rememberTurnUsage(report)
	if a.phase == waiting {
		r.enqueue(a)
	} else {
		r.cleanEndedArtifacts(a)
	}
	return nil
}

func (turn *rebaseTurn) applyResult(template *roles.Template, body []byte, session *agent.Session, repair bool) {
	if err := template.Validate(body, roles.Context{}); err != nil {
		var invalid *roles.Invalid
		if !repair && errors.As(err, &invalid) {
			turn.status, turn.repair = rebaseRunning, invalid.RepairBrief()
			if session != nil {
				turn.session = string(*session)
			}
		}
		return
	}
	var result struct{ Status string }
	if err := json.Unmarshal(body, &result); err != nil {
		return
	}
	switch result.Status {
	case "resolved":
		turn.status = rebaseResolved
	case "fixed":
		turn.status, turn.tree = rebaseResolved, ""
	case "judgment":
		turn.status = rebaseHandedOver
	}
}

func (a *attempt) rebaseUsageReports() []*apiv1.TurnUsage {
	if len(a.turnUsage) == 0 {
		return nil
	}
	var reports []*apiv1.TurnUsage
	for _, grant := range a.lease.GetRebaseTurns() {
		if usage := a.turnUsage[grant.GetRole()]; usage != nil {
			reports = append(reports, usage)
		}
	}
	return reports
}
