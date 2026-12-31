package diagnose

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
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

func actions(d ledger.CeilingDiagnosis, atCeiling bool) string {
	switch {
	case d.Early:
		return `"continue", "scope", "seter", "maintainer"`
	case d.Scope != nil && atCeiling:
		return `"scope", "seter", "maintainer"`
	case atCeiling:
		return `"scope", "existing", "task", "design", "maintainer"`
	default:
		return `"scope", "seter", "retry", "existing", "task", "design", "maintainer"`
	}
}

func diagnosisSchema(d ledger.CeilingDiagnosis, atCeiling bool) (json.RawMessage, error) {
	schema := json.RawMessage(strings.Replace(string(Schema),
		`"retry", "existing", "task", "design", "maintainer"`, actions(d, atCeiling), 1))
	extended, err := answers.AddRequiredProperty(schema, "affected_attempts", json.RawMessage(`{"type":"array","items":{"type":"string"},"description":"Exact attempt timestamps from the brief for an orchestrator fault, otherwise empty."}`))
	if err != nil {
		return nil, fmt.Errorf("ceiling diagnoser schema: %w", err)
	}
	if d.Scope != nil {
		for _, field := range []struct{ name, schema string }{
			{"scope_verdict", `{"type":"string","enum":["divide","keep","unknown"]}`},
			{"scope_reason", `{"type":"string"}`},
			{"scope_outcomes", `{"type":["array","null"],"items":{"type":"string"}}`},
			{"scope_findings", `{"type":["array","null"],"items":{"type":"string"}}`},
			{"scope_diff", `{"type":["string","null"]}`},
			{"fix_action", `{"type":["string","null"],"enum":[null,"existing","task","design"]}`},
			{"component", `{"type":["string","null"],"enum":[null,"control-plane","runner","both"]}`},
		} {
			extended, err = answers.AddRequiredProperty(extended, field.name, json.RawMessage(field.schema))
			if err != nil {
				return nil, err
			}
		}
	}
	return extended, nil
}

func readDiagnosis(d *ledger.CeilingDiagnosis, o issue.Snapshot, t *ledger.Triage, raw json.RawMessage, atCeiling bool) error {
	var result struct {
		Affected     []time.Time `json:"affected_attempts"`
		ScopeVerdict string      `json:"scope_verdict"`
		ScopeReason  string      `json:"scope_reason"`
		Outcomes     []string    `json:"scope_outcomes"`
		Findings     []string    `json:"scope_findings"`
		Diff         *string     `json:"scope_diff"`
		Fix          *string     `json:"fix_action"`
		Component    *string     `json:"component"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return err
	}
	if result.Affected == nil {
		return fmt.Errorf("diagnosis lacks affected_attempts")
	}
	if strings.TrimSpace(t.Reason) == "" {
		return fmt.Errorf("diagnosis lacks a cause")
	}
	if !strings.Contains(actions(*d, atCeiling), strconv.Quote(t.Action)) {
		return fmt.Errorf("unavailable diagnosis action %q", t.Action)
	}
	if d.Scope != nil {
		if strings.TrimSpace(result.ScopeReason) == "" || !slices.Contains([]string{ledger.ScopeDivide, "keep", "unknown"}, result.ScopeVerdict) {
			return fmt.Errorf("reviewed delivery needs a scope verdict and reason")
		}
		if result.ScopeVerdict == ledger.ScopeDivide {
			if !slices.Contains([]string{ledger.DiagnosisSeter, ledger.DiagnosisScope, ledger.TriageMaintainer}, t.Action) ||
				d.Scope.Base == "" || result.Diff == nil || *result.Diff != d.Scope.Source.Head ||
				len(result.Findings) == 0 || slices.ContainsFunc(result.Findings, func(id string) bool { return !slices.Contains(d.Scope.Checked, id) }) {
				return fmt.Errorf("dividing scope needs an applicable action and citations to the admitted diff and checked blockers")
			}
			outcomes := make(map[string]bool)
			for _, name := range result.Outcomes {
				name = strings.TrimSpace(name)
				if name == "" || outcomes[name] {
					return fmt.Errorf("division needs distinct independent outcomes")
				}
				outcomes[name] = true
			}
			if len(outcomes) < 2 {
				return fmt.Errorf("division needs at least two independent outcomes")
			}
		} else if t.Action == ledger.DiagnosisScope || result.Diff != nil || result.Outcomes != nil || result.Findings != nil {
			return fmt.Errorf("scope rescoping and its citations require a divide verdict")
		}
		if t.Action == ledger.DiagnosisSeter {
			if result.Fix == nil || !slices.Contains([]string{ledger.TriageExisting, ledger.TriageTask, ledger.TriageDesign}, *result.Fix) ||
				result.Component == nil || !slices.Contains([]string{"control-plane", "runner", "both"}, *result.Component) {
				return fmt.Errorf("a Kindling fault needs a fix action and component")
			}
			t.Action = *result.Fix
			d.Component = *result.Component
		} else if result.Fix != nil || result.Component != nil {
			return fmt.Errorf("only a Kindling fault may name a fix action or component")
		} else if !atCeiling && !d.Early && t.Action != ledger.DiagnosisScope && t.Action != ledger.TriageMaintainer {
			if len(result.Affected) != 0 {
				return fmt.Errorf("use seter to report a Kindling fault")
			}
			d.ScopeVerdict, d.ScopeReason = result.ScopeVerdict, result.ScopeReason
			return nil
		}
	}
	switch t.Action {
	case ledger.DiagnosisScope, ledger.DiagnosisContinue, ledger.TriageMaintainer:
		if len(result.Affected) != 0 {
			return fmt.Errorf("only a fault diagnosis may cite affected attempts")
		}
	case ledger.TriageExisting, ledger.TriageTask, ledger.TriageDesign:
		if o.Generation >= issues.MaxFilingGeneration && t.Action != ledger.TriageExisting {
			return fmt.Errorf("the diagnosis filing chain is exhausted")
		}
		if len(result.Affected) == 0 ||
			(t.Action == ledger.TriageExisting && len(t.ExistingBlockers()) == 0) ||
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
		return fmt.Errorf("invalid diagnosis action %q", t.Action)
	}
	d.ScopeVerdict, d.ScopeReason = result.ScopeVerdict, result.ScopeReason
	d.ScopeOutcomes, d.ScopeFindings = result.Outcomes, result.Findings
	return nil
}
