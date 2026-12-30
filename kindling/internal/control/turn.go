package control

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
)

// agentRun is one turn as rounds reads it.
type agentRun struct {
	outcome  string // "" when it ended with a valid result, else failed or timeout
	detail   string
	session  string
	resume   string // the session requested, for a run that names none
	result   json.RawMessage
	progress *issue.RoundProgress // restored when resuming a suspended round
}

// runOf is the reply as rounds reads a launch.
func runOf(r jobs.Reply) agentRun {
	return agentRun{outcome: r.Outcome, detail: r.Detail, result: r.Result, session: r.Session, progress: r.Progress}
}

// agentTurn carries the full brief for a fresh session when text relies on
// context from a resumed session.
type agentTurn struct {
	text, resume, freshBrief string
	progress                 *issue.RoundProgress
}

// issueLaunches keeps a launch in its issue's document.
type issueLaunches struct {
	store *store.Store
	n     int
}

func (l issueLaunches) Admit(started time.Time, limits config.Limits, risky bool) error {
	doc, err := l.store.Load(l.n)
	if err != nil {
		return err
	}
	if !admitsAttempt(doc, started, limits, risky) {
		return jobs.ErrSpendCap
	}
	return nil
}

// Grant binds the first Grant and its checkpoint in one store write. Later
// launches of this identity are part of the existing bounded attempt. A
// different attempt in the same job must pass admission again.
func (l issueLaunches) Grant(a issue.Attempt, limits config.Limits, risky bool) error {
	var denied error
	_, err := l.store.Update(l.n, func(d *issue.Document) bool {
		if !admitsAttempt(*d, a.Started, limits, risky) {
			denied = jobs.ErrSpendCap
			return false
		}
		if a.Role == config.RoleRequirementJudge && !d.HasRunning(a.Started) {
			stop := d.Ledger.Last()
			if a.Requirement == nil || !localRequirementStop(stop) || !stop.Started.Equal(a.Requirement.Stop) ||
				d.Ledger.RequirementGrantSpent() || slices.ContainsFunc(d.Running, func(prior issue.Attempt) bool {
				return prior.Role == config.RoleRequirementJudge
			}) {
				denied = errRequirementGrant
				return false
			}
			if documentSpend(*d, limits, risky).Outcome == issues.AtCeiling {
				denied = errRequirementCeiling
				return false
			}
		}
		bindCeiling(d, limits, risky)
		d.Checkpoint(a)
		return true
	})
	if denied != nil {
		return denied
	}
	return err
}

// A document that cannot be read cannot rule the launch out.
func (l issueLaunches) Holds(started time.Time) bool {
	doc, err := l.store.Load(l.n)
	return err != nil || doc.HasRunning(started)
}

// Save replaces the checkpoint with the same attempt identity, so later
// harness turns update the same entry even after a reload.
func (l issueLaunches) Save(a issue.Attempt, _ json.RawMessage) error {
	return l.store.Edit(l.n, func(d *issue.Document) { d.Checkpoint(a) })
}

// resultSchemas holds the schemas for roles that do not run on a template.
var resultSchemas = map[string]json.RawMessage{
	"scout":        scoutSchema,
	"architecture": architectureSchema,
	"planner":      plannerSchema,
	"resolver":     resolverSchema,
	"drafting":     draftingSchema,
	"rechecker":    recheckerSchema,
	"risk-judge":   riskJudgeSchema,
	"investigator": investigatorSchema,
	"triager":      triagerSchema,
	"diagnoser":    diagnoserSchema,
}

// resultSchema is the schema of a turn of role: the turn's own, else that of
// the role's template or the built-in one. An implementer's carries the
// consolidated findings.
func resultSchema(cfg *config.Config, role string, turn json.RawMessage) (json.RawMessage, error) {
	schema := turn
	if schema == nil {
		schema = resultSchemas[config.Declared(role).Schema]
		if template := cfg.Templates[role]; template != nil {
			schema = template.Schema()
		}
	}
	if role != config.RoleImplementer {
		return schema, nil
	}
	extended, err := withConsolidated(schema)
	if err != nil {
		return nil, fmt.Errorf("implementer schema: %w", err)
	}
	return extended, nil
}
