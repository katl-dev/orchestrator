package controlplane

import (
	"encoding/json"
	"errors"

	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
)

func validateArchitectureReport(record AttemptRecord, result AttemptResult) error {
	template, err := roles.Load(roles.ArchitectureRole)
	if err != nil {
		return err
	}
	inputs, _ := record.Inputs.KindInputs.(RoleInputs)
	if err := template.Validate(result.Body, roles.Context{
		Architecture:    inputs.Architecture,
		RequiredSection: inputs.RequiredSection,
	}); err != nil {
		return err
	}
	var wire struct {
		Status string
		Need   struct{ Kind string }
	}
	if err := json.Unmarshal(result.Body, &wire); err != nil {
		return err
	}
	if (wire.Status == "stopped") != (result.Outcome == measures.OutcomeStopped) ||
		wire.Need.Kind != result.Need || result.Verdict != "" {
		return errors.New("architectural review outcome does not match its result")
	}
	return nil
}
