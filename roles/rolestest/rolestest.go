// Package rolestest provides current-schema role results for tests.
package rolestest

import (
	"encoding/json"
	"maps"
)

// Planner returns a plan result with the supplied top-level fields replaced.
func Planner(fields map[string]any) string {
	var paths any = []string{}
	if status, present := fields["status"]; present && status != "plan" {
		paths = nil
	}
	return result(map[string]any{
		"status":   "plan",
		"steps":    []map[string]string{{"title": "Fix the parser", "kind": "planned"}},
		"paths":    paths,
		"risk":     []any{},
		"need":     nil,
		"workflow": nil,
		"journey":  nil,
	}, fields)
}

// Implementer returns a delivery result with the supplied top-level fields replaced.
func Implementer(fields map[string]any) string {
	return result(map[string]any{
		"status":     "done",
		"summary":    "Update the parser.",
		"commit":     map[string]string{"subject": "Update the parser", "body": "Handle an empty input."},
		"risks":      []string{},
		"decisions":  []any{},
		"follow_ups": []any{},
		"need":       nil,
		"met":        nil,
		"workflow":   nil,
		"journey":    nil,
	}, fields)
}

// Debugger returns a fix result with the supplied top-level fields replaced.
func Debugger(fields map[string]any) string {
	return result(map[string]any{
		"status":    "done",
		"commit":    map[string]string{"subject": "Fix the parser", "body": "Explain the parser fix."},
		"cause":     "The parser read an empty input.",
		"ruled_out": "The registry was available.",
		"need":      nil,
		"workflow":  nil,
	}, fields)
}

// Architecture returns a head result with the supplied fields replaced.
func Architecture(fields map[string]any) string {
	return result(map[string]any{
		"status":         "judged",
		"summary":        "Architecture judgment.",
		"instances":      []any{},
		"spread_answers": []any{},
		"need":           nil,
	}, fields)
}

func result(defaults, fields map[string]any) string {
	maps.Copy(defaults, fields)
	data, err := json.Marshal(defaults)
	if err != nil {
		panic(err)
	}
	return string(data)
}
