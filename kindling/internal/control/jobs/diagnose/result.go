package diagnose

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Schema is the schema of the diagnoser's result. It holds the part of a Triage
// that the diagnoser's actions use, so the loop carries out either role's
// decision.
//
// Deliberate duplication: triage.Schema states the same fields. A shared
// schema would offer this role the replanning fields that it may not use. Join
// them if the diagnoser gains those actions.
var Schema = json.RawMessage(strings.ReplaceAll(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["action", "reason", "title", "body", "blocked_by", "release_dependants", "defect", "guidance", "kindling_change", "summary", "why", "do", "category"],
  "properties": {
    "action": {"type": "string", "enum": ["retry", "existing", "task", "design", "maintainer"]},
    "reason": {"type": "string"},
    "title": {"type": "string"},
    "body": {"type": "string"},
    "blocked_by": {"type": "array", "items": {"type": "integer"}, "description": "For existing, the open issues that fix the cause. For task or design, the open prerequisites of the filed issue. Otherwise empty."},
    "release_dependants": {"type": "array", "items": {"type": "integer"}, "description": "For existing, the open dependants of this issue whose need has already merged. Otherwise empty."},
    "defect": {"type": "string", "enum": ["none", "merged", "fails_check"]},
    "guidance": {"type": "string"},
    "kindling_change": {"type": "boolean"},
    "summary": {"type": "string"},
    "why": {"type": "string"},
    "do": {"type": "string"},
    "category": {"type": "string", "enum": [STATEMENT_CATEGORIES]}
  }
}`, "STATEMENT_CATEGORIES", `"", "`+strings.Join(issue.StatementCategories, `", "`)+`"`))

// ceilingSchema is Schema with the actions and the field of a diagnosis at the
// spend ceiling.
func ceilingSchema() (json.RawMessage, error) {
	// Narrow the enum before addRequiredProperty compacts the JSON.
	schema := json.RawMessage(strings.ReplaceAll(string(Schema), `"retry", "existing"`, `"scope", "existing"`))
	extended, err := answers.AddRequiredProperty(schema, "affected_attempts", json.RawMessage(`{"type":"array","items":{"type":"string"},"description":"Exact attempt timestamps from the brief for an orchestrator fault, otherwise empty."}`))
	if err != nil {
		return nil, fmt.Errorf("ceiling diagnoser schema: %w", err)
	}
	return extended, nil
}

// readCeiling checks a ceiling diagnosis and records its finding on d.
func readCeiling(d *ledger.CeilingDiagnosis, o issue.Snapshot, t ledger.Triage, raw json.RawMessage) error {
	var result struct {
		Affected []time.Time `json:"affected_attempts"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return err
	}
	if result.Affected == nil {
		return fmt.Errorf("ceiling diagnosis lacks affected_attempts")
	}
	if strings.TrimSpace(t.Reason) == "" {
		return fmt.Errorf("ceiling diagnosis lacks a cause")
	}
	switch t.Action {
	case ledger.DiagnosisScope, ledger.TriageMaintainer:
		if len(result.Affected) != 0 {
			return fmt.Errorf("only a fault diagnosis may cite affected attempts")
		}
	case ledger.TriageExisting, ledger.TriageTask, ledger.TriageDesign:
		if o.Generation >= issues.MaxFilingGeneration && t.Action != ledger.TriageExisting {
			return fmt.Errorf("the diagnosis filing chain is exhausted")
		}
		if len(result.Affected) == 0 ||
			(t.Action != ledger.TriageExisting && (!t.KindlingChange || t.Defect == issue.DefectNone || t.Defect == "")) {
			return fmt.Errorf("fault diagnosis lacks evidence of the stopping attempt or a Kindling fix")
		}
		for _, at := range result.Affected {
			if at.IsZero() || !slices.ContainsFunc(o.Ledger.SinceRelease(), func(a ledger.Attempt) bool {
				return a.Started.Equal(at) && a.Role != ledger.RoleKindling && a.Role != config.RoleDiagnoser
			}) {
				return fmt.Errorf("fault diagnosis cites unknown attempt %s", at)
			}
		}
		// A diagnosis may explain an earlier rejected review that led to
		// subsequent futile triages. It must cite that review or its checker.
		if slices.ContainsFunc(o.RejectedAttempts(), func(a ledger.Attempt) bool { return slices.ContainsFunc(result.Affected, a.Started.Equal) }) {
			d.Role = config.RoleReviewer
		} else if !slices.ContainsFunc(result.Affected, d.Stop.Equal) || d.Role == "" {
			return fmt.Errorf("fault diagnosis does not identify the interrupted step")
		}
		d.Affected = result.Affected
		d.IncludeReview(o.Ledger)
		d.Cause = t.Reason
	default:
		return fmt.Errorf("invalid ceiling diagnosis action %q", t.Action)
	}
	return nil
}
