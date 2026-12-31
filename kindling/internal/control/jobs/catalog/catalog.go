// Package catalog names which result each role's turn is asked for: the schema
// of every role that does not run on a template, and what an implementer's
// carries besides. The schemas belong to the jobs and to control/author, and
// building the jobs belongs to the loop's wiring.
package catalog

import (
	"encoding/json"
	"fmt"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/architecture"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/diagnose"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/plan"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/recheck"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/risk"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/scout"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/triage"
)

// resultSchemas holds the schemas for roles that do not run on a template.
var resultSchemas = map[string]json.RawMessage{
	"scout":        scout.Schema,
	"architecture": architecture.Schema,
	"planner":      plan.Schema,
	"resolver":     author.ResolverSchema,
	"drafting":     author.DraftingSchema,
	"fixer":        author.FixerSchema,
	"rechecker":    recheck.Schema,
	"risk-judge":   risk.Schema,
	"investigator": author.InvestigatorSchema,
	"triager":      triage.Schema,
	"diagnoser":    diagnose.Schema,
}

// ResultSchema is the schema of a turn of role: the turn's own, else that of
// the role's template or the built-in one. An implementer's carries the
// consolidated findings and ownership account.
func ResultSchema(cfg *config.Config, role string, turn json.RawMessage) (json.RawMessage, error) {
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
	extended, err := author.ImplementerSchema(schema)
	if err != nil {
		return nil, fmt.Errorf("implementer schema: %w", err)
	}
	return extended, nil
}
