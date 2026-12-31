package issues

import (
	"slices"
	"testing"
)

var testLabels = Labels{
	Task:       []string{"kind/task", "enhancement"},
	Design:     []string{"kind/design", "proposal"},
	Spike:      []string{"kind/spike", "investigation"},
	Epic:       []string{"kind/epic", "deliverable"},
	Bug:        []string{"regression", "bug"},
	AreaPrefix: "area/",
	Exclude:    []string{"declined", "deferred"},
}

func TestReadLabelKindPrecedence(t *testing.T) {
	for _, tt := range []struct {
		name      string
		issueType string
		labels    []string
		want      string
	}{
		{"design beats earlier task label", "", []string{"kind/task", "PROPOSAL"}, "design"},
		{"spike beats earlier design label", "", []string{"kind/design", "investigation"}, "spike"},
		{"Epic type beats spike label", "ePiC", []string{"kind/spike"}, "epic"},
		{"epic label alone defaults to task", "", []string{"kind/epic"}, "task"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := testLabels.Read(tt.labels, tt.issueType).Kind; got != tt.want {
				t.Errorf("kind = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReadLabelFacts(t *testing.T) {
	// A defect and an exclusion are independent of kind, and areas keep issue order.
	facts := testLabels.Read([]string{"AREA/runner", "BUG", "DEFERRED", "PROPOSAL", "area/control-plane", "subarea/checks"}, "")
	if !facts.Defect || !facts.Excluded || facts.Kind != "design" || !slices.Equal(facts.Areas, []string{"AREA/runner", "area/control-plane"}) {
		t.Errorf("facts = %+v, want excluded design defect with runner then control-plane areas", facts)
	}
	if facts := testLabels.Read([]string{"kind/task", "bugs", "deferred-work"}, ""); facts.Defect || facts.Excluded {
		t.Errorf("facts = %+v, want full-label matches for defect and exclusion", facts)
	}
}

// Only a full label on a task can skip planning.
func TestReadNoPlan(t *testing.T) {
	for _, tt := range []struct {
		name      string
		issueType string
		labels    []string
		want      bool
	}{
		{"task", "", []string{"kind/task", "KINDLING/NO-PLAN"}, true},
		{"design", "", []string{"kind/design", NoPlanLabel}, false},
		{"spike", "", []string{"kind/spike", NoPlanLabel}, false},
		{"epic", "Epic", []string{NoPlanLabel}, false},
		{"partial match", "", []string{NoPlanLabel + "-extra"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := testLabels.Read(tt.labels, tt.issueType).NoPlan; got != tt.want {
				t.Errorf("NoPlan = %t, want %t", got, tt.want)
			}
		})
	}
}

// Reject default names, case-sensitive or partial matches, and changes to other facts.
func TestReadUserFacing(t *testing.T) {
	names := []string{"operator-workflow", "visible-change"}
	for _, tt := range []struct {
		name       string
		configured []string
		label      string
		want       bool
	}{
		{"absent list", nil, "operator-workflow", false},
		{"empty list", []string{}, "operator-workflow", false},
		{"first name", names, "OPERATOR-WORKFLOW", true},
		{"second name", names, "VISIBLE-CHANGE", true},
		{"unrelated", names, "documentation", false},
		{"partial match", names, "visible-change-extra", false},
		{"unconfigured literal", names, "user-facing", false},
		{"no default literal", nil, "user-facing", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := testLabels
			config.UserFacing = tt.configured
			for _, source := range []struct {
				issueType string
				labels    []string
			}{
				{"Epic", []string{"AREA/runner", "BUG", "DEFERRED", "PROPOSAL", "area/control-plane"}},
				{"", nil}, // A pull request with no other labels.
			} {
				want := testLabels.Read(source.labels, source.issueType)
				got := config.Read(append(slices.Clone(source.labels), tt.label), source.issueType)
				if got.UserFacing != tt.want {
					t.Errorf("UserFacing = %v, want %v", got.UserFacing, tt.want)
				}
				if got.Kind != want.Kind || got.Defect != want.Defect || got.Excluded != want.Excluded || !slices.Equal(got.Areas, want.Areas) {
					t.Errorf("other facts changed: got %+v, originally %+v", got, want)
				}
			}
		})
	}
}

func TestKindLabels(t *testing.T) {
	for _, tt := range []struct {
		name    string
		kind    string
		defect  bool
		current []string
		wantAdd []string
	}{
		{"ordinary task uses first task label", "task", false, nil, []string{"kind/task"}},
		{"defect task uses first bug label only", "task", true, nil, []string{"regression"}},
		{"existing defect label is recognized regardless of case", "task", true, []string{"REGRESSION"}, nil},
		{"design defect uses first design label", "design", true, nil, []string{"kind/design"}},
		{"spike uses first spike label", "spike", false, nil, []string{"kind/spike"}},
		{"epic uses first epic label", "epic", false, nil, []string{"kind/epic"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			add, remove := testLabels.KindLabels(tt.kind, tt.defect, tt.current)
			if !slices.Equal(add, tt.wantAdd) || len(remove) != 0 {
				t.Errorf("label changes = +%v -%v, want +%v and no removals", add, remove, tt.wantAdd)
			}
		})
	}
	config := testLabels
	config.Task, config.Epic = nil, nil
	for _, kind := range []string{"task", "epic"} {
		if add, remove := config.KindLabels(kind, false, nil); len(add)+len(remove) != 0 {
			t.Errorf("unconfigured %s label changes = +%v -%v, want none", kind, add, remove)
		}
	}
}

func TestAreas(t *testing.T) {
	labels, dropped := testLabels.Areas([]string{"runner", "Area/RUNNER", "checks"}, []string{"AREA/Runner", "area/checks"})
	if !slices.Equal(labels, []string{"AREA/Runner", "area/checks"}) || len(dropped) != 0 {
		t.Errorf("resolved areas = %v, dropped %v, want each target spelling once", labels, dropped)
	}
	labels, dropped = testLabels.Areas([]string{"runner", "AREA/Runner"}, []string{"runner"})
	if len(labels) != 0 || !slices.Equal(dropped, []string{"runner"}) {
		t.Errorf("resolved areas = %v, dropped %v, want missing prefixed label reported once as runner", labels, dropped)
	}
}

func TestLabelMatching(t *testing.T) {
	if !SameLabel("deſign", "design") {
		t.Error(`SameLabel("deſign", "design") = false, want true`)
	}
	if !HasLabelPrefix("ſ/hold", "s/") {
		t.Error(`HasLabelPrefix("ſ/hold", "s/") = false, want true`)
	}
	if HasLabelPrefix("s", "s/") {
		t.Error(`HasLabelPrefix("s", "s/") = true, want false`)
	}
}

func TestAreaPrefixFoldsRunesOfDifferentWidths(t *testing.T) {
	config := testLabels
	config.AreaPrefix = "katl/"
	const label = "KATL/runner"
	if got := config.Read([]string{label}, "").Areas; !slices.Equal(got, []string{label}) {
		t.Errorf("read areas = %v, want [%s]", got, label)
	}
	if labels, dropped := config.Areas([]string{label}, []string{"katl/runner"}); !slices.Equal(labels, []string{"katl/runner"}) || len(dropped) != 0 {
		t.Errorf("resolved areas = %v, dropped %v, want [katl/runner]", labels, dropped)
	}
}

func TestEpicPass(t *testing.T) {
	current := []string{"kind/task", "PROPOSAL", "INVESTIGATION", "bug", "area/runner"}
	config := testLabels
	config.Epic = nil
	if add, remove := config.EpicPass("Epic", current); len(add)+len(remove) != 0 {
		t.Errorf("epic pass without epic labels = +%v -%v, want no changes", add, remove)
	}
	add, remove := testLabels.EpicPass("EPIC", current)
	if !slices.Equal(add, []string{"kind/epic"}) || !slices.Equal(remove, current[:3]) {
		t.Errorf("epic pass = +%v -%v, want first epic label added and task, design and spike labels removed", add, remove)
	}
	if add, remove := testLabels.EpicPass("Epic", []string{"DELIVERABLE", "bug", "area/runner"}); len(add)+len(remove) != 0 {
		t.Errorf("epic already carrying a configured epic label = +%v -%v, want no changes", add, remove)
	}
	add, remove = testLabels.EpicPass("Task", []string{"kind/epic", "DELIVERABLE", "kind/task"})
	if len(add) != 0 || !slices.Equal(remove, []string{"kind/epic", "DELIVERABLE"}) {
		t.Errorf("epic pass for another type = +%v -%v, want both epic labels removed", add, remove)
	}
}
