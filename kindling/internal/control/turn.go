package control

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/architecture"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/diagnose"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/plan"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/recheck"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/risk"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/scout"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/triage"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
)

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
func (l issueLaunches) Grant(a ledger.Attempt, limits config.Limits, risky bool) error {
	var denied error
	_, err := l.store.Update(l.n, func(d *issue.Document) bool {
		if !admitsAttempt(*d, a.Started, limits, risky) {
			denied = jobs.ErrSpendCap
			return false
		}
		if a.Role == config.RoleRequirementJudge && !d.HasRunning(a.Started) {
			stop := d.Ledger.Last()
			if a.Requirement == nil || !localRequirementStop(stop) || !stop.Started.Equal(a.Requirement.Stop) ||
				d.Ledger.RequirementGrantSpent() || slices.ContainsFunc(d.Running, func(prior ledger.Attempt) bool {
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
func (l issueLaunches) Save(a ledger.Attempt, _ json.RawMessage) error {
	return l.store.Edit(l.n, func(d *issue.Document) { d.Checkpoint(a) })
}

// resultSchemas holds the schemas for roles that do not run on a template.
var resultSchemas = map[string]json.RawMessage{
	"scout":        scout.Schema,
	"architecture": architecture.Schema,
	"planner":      plan.Schema,
	"resolver":     author.ResolverSchema,
	"drafting":     author.DraftingSchema,
	"rechecker":    recheck.Schema,
	"risk-judge":   risk.Schema,
	"investigator": author.InvestigatorSchema,
	"triager":      triage.Schema,
	"diagnoser":    diagnose.Schema,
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
	extended, err := author.WithConsolidated(schema)
	if err != nil {
		return nil, fmt.Errorf("implementer schema: %w", err)
	}
	return extended, nil
}
