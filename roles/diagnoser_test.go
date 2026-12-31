package roles

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
)

func TestDiagnoserTemplate(t *testing.T) {
	role := loadRole(t, "diagnoser")
	if role.Access != agent.ReadOnly || role.Web || role.DifferFromAuthor ||
		role.AllowsRequests() || role.AllowsWorlds() || len(role.Paths) != 0 || len(role.Files()) != 0 ||
		len(role.Credentials) != 0 {
		t.Fatalf("unexpected diagnosis capabilities: %+v", role)
	}
	if role.Limits.TurnRuntime != 30*time.Minute || role.Limits.Compactions != 2 ||
		role.Limits.HandoverRuntime != 0 {
		t.Fatalf("unexpected diagnosis limits: %+v", role.Limits)
	}
	_, properties := orderedProperties(t, readSchema(t, role.Schema()).Properties)
	want := []any{"retry", "existing", "task", "design", "seter", "maintainer"}
	if got := readSchema(t, properties["action"]).Enum; !slices.Equal(got, want) {
		t.Errorf("action enum = %v, want %v", got, want)
	}
}

// Every action requires its active fields, and cannot carry fields for other
// remedies. In particular, a diagnosis cannot become a replan or closure.
func TestValidateDiagnoser(t *testing.T) {
	role := loadRole(t, "diagnoser")
	ctx := Context{RequiredSection: "Acceptance"}
	draft := document{
		"title":               "Resolve the prerequisite",
		"body":                "**Acceptance:** The prerequisite check passes.",
		"blocked_by":          []int{},
		"defect":              "none",
		"defect_pull_request": nil,
		"workflow":            nil,
	}
	statement := document{
		"category": "installation",
		"missing":  "Corrected runner",
		"blocks":   "The runner rejected the result.",
		"why":      "The operator owns installation.",
		"steps":    "Install the corrected runner.",
	}
	fields := document{
		"guidance":          "Run the check on the corrected input.",
		"blocked_by":        []int{12},
		"draft":             draft,
		"mode":              "direct",
		"mode_reason":       "The approach is decided.",
		"affected_attempts": []string{"attempt-a"},
		"component":         "runner",
		"fix_link":          "https://example.com/fix",
		"statement":         statement,
	}
	base := document{"cause": "The result was refused.", "evidence": "The refusal identifies the obstacle."}
	for name := range fields {
		base[name] = nil
	}
	for _, tc := range []struct {
		action string
		active []string
	}{
		{"retry", []string{"guidance"}},
		{"existing", []string{"guidance", "blocked_by"}},
		{"task", []string{"guidance", "draft", "mode", "mode_reason"}},
		{"design", []string{"guidance", "draft"}},
		{"seter", []string{"affected_attempts", "component"}},
		{"maintainer", []string{"statement"}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			valid := maps.Clone(base)
			valid["action"] = tc.action
			for _, name := range tc.active {
				valid[name] = fields[name]
			}
			assertProblems(t, role.Validate(schemaJSON(valid), ctx))
			for _, name := range append([]string{"cause", "evidence"}, tc.active...) {
				t.Run("null "+name, func(t *testing.T) {
					changed := maps.Clone(valid)
					changed[name] = nil
					if name == "mode" {
						changed["mode_reason"] = nil
					}
					assertProblems(t, role.Validate(schemaJSON(changed), ctx), name)
				})
			}
			for name, value := range fields {
				if valid[name] != nil || (name == "fix_link" && tc.action == "seter") {
					continue
				}
				t.Run("foreign "+name, func(t *testing.T) {
					changed := maps.Clone(valid)
					changed[name] = value
					if name == "mode" {
						// The inactive mode activates its dependent reason.
						changed["mode_reason"] = fields["mode_reason"]
					}
					assertProblems(t, role.Validate(schemaJSON(changed), ctx), name)
				})
			}
			for _, name := range []string{"cause", "evidence"} {
				changed := maps.Clone(valid)
				changed[name] = "  "
				assertProblems(t, role.Validate(schemaJSON(changed), ctx), name)
			}
			switch tc.action {
			case "task":
				checkDraftWorkflow(t, role, schemaJSON(valid), ctx, "draft.workflow")
				changed := maps.Clone(valid)
				changed["mode"], changed["mode_reason"] = "plan", nil
				defect := maps.Clone(draft)
				defect["defect"], defect["defect_pull_request"] = "fails_check", 13
				changed["draft"] = defect
				assertProblems(t, role.Validate(schemaJSON(changed), ctx))
				defect["body"] = "**Done when:** The check passes."
				assertProblems(t, role.Validate(schemaJSON(changed), ctx), "draft.body")
			case "design":
				changed := maps.Clone(valid)
				withWorkflow := maps.Clone(draft)
				withWorkflow["workflow"], _ = decodeDocument([]byte(completeWorkflow))
				changed["draft"] = withWorkflow
				assertProblems(t, role.Validate(schemaJSON(changed), ctx), "draft.workflow")
			case "existing":
				changed := maps.Clone(valid)
				changed["blocked_by"] = []int{}
				assertProblems(t, role.Validate(schemaJSON(changed), ctx), "blocked_by")
			case "seter":
				changed := maps.Clone(valid)
				for _, component := range []string{"control-plane", "runner", "both"} {
					changed["component"] = component
					changed["fix_link"] = fields["fix_link"]
					assertProblems(t, role.Validate(schemaJSON(changed), ctx))
				}
				for _, invalid := range []struct {
					name  string
					value any
					path  string
				}{
					{"component", "target", "component"},
					{"component", "control_plane", "component"},
					{"affected_attempts", []string{}, "affected_attempts"},
					{"affected_attempts", []string{" "}, "affected_attempts[0]"},
					{"affected_attempts", []string{"a", "a"}, "affected_attempts[1]"},
					{"affected_attempts", []int{1}, "affected_attempts[0]"},
					{"fix_link", "", "fix_link"},
					{"fix_link", "http://example.com/fix", "fix_link"},
					{"fix_link", "not a link", "fix_link"},
				} {
					bad := maps.Clone(valid)
					bad[invalid.name] = invalid.value
					assertProblems(t, role.Validate(schemaJSON(bad), ctx), invalid.path)
				}
			}
		})
	}
	for _, action := range []string{"change", "redo", "split", "close_issue", "scope"} {
		changed := maps.Clone(base)
		changed["action"] = action
		assertProblems(t, role.Validate(schemaJSON(changed), ctx), "action")
	}
}
