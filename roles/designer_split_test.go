package roles

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/issues"
)

func TestDesignerSplitTemplate(t *testing.T) {
	role := loadRole(t, "designer-split")
	if role.Access != agent.ReadOnly || role.AllowsRequests() || role.AllowsWorlds() || len(role.Files()) != 0 {
		t.Fatal("split template grants access beyond a read-only result")
	}
	_, properties := orderedProperties(t, readSchema(t, role.Schema()).Properties)
	groups := readSchema(t, properties["groups"])
	_, groupProperties := orderedProperties(t, readSchema(t, groups.Items).Properties)
	members := readSchema(t, groupProperties["members"])
	if *groups.MaxItems != issues.MaxSplitGroups || *groups.MinItems != 1 ||
		*members.MaxItems != issues.RelationLimit || *members.MinItems != 2 {
		t.Fatal("template bounds disagree with the shared split rules")
	}
	const valid = `{"status":"done","groups":[{"key":"build","title":"Build","body":"**Outcome:** Builds work.","members":[2,3]},{"key":"run","title":"Run","body":"**Outcome:** Runs work.","members":[4,5]}],"need":null}`
	if err := role.Validate([]byte(valid), Context{DraftCap: 2}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, old, new string
		cap            int
	}{
		{"empty groups", `[{"key":"build","title":"Build","body":"**Outcome:** Builds work.","members":[2,3]},{"key":"run","title":"Run","body":"**Outcome:** Runs work.","members":[4,5]}]`, "[]", 2},
		{"singleton", "[2,3]", "[2]", 2},
		{"duplicate member", "[4,5]", "[3,5]", 2},
		{"duplicate key", `"run"`, `"build"`, 2},
		{"invalid slug", `"build"`, `"Build--work"`, 2},
		{"invalid reference", "[2,3]", "[0,3]", 2},
		{"new drafts", `"need":null`, `"need":null,"drafts":[]`, 2},
		{"cap", "", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := strings.Replace(valid, tc.old, tc.new, 1)
			if err := role.Validate([]byte(result), Context{DraftCap: tc.cap}); err == nil {
				t.Fatal("invalid grouping accepted")
			}
		})
	}
}
