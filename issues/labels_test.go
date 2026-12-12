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
	Priorities: []string{"priority/p0", "priority/p1", "priority/p2"},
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

func TestReadLabelPriority(t *testing.T) {
	unlabelled := testLabels.Read(nil, "")
	if unlabelled.Kind != "task" || unlabelled.Priority != 0 {
		t.Errorf("unlabelled issue = %+v, want task with no priority", unlabelled)
	}
	if got := testLabels.Read([]string{"priority/p2"}, "").Priority; got != 1 || got <= unlabelled.Priority {
		t.Errorf("lowest priority = %d, want 1, ahead of the unlabelled issue", got)
	}
	if got := testLabels.TopPriority(); got != 3 {
		t.Errorf("top priority = %d, want 3", got)
	}
	if got := testLabels.Read([]string{"priority/p2", "PRIORITY/P0"}, "").Priority; got != testLabels.TopPriority() {
		t.Errorf("issue carrying bottom then top priority = %d, want top priority", got)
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

func TestSetPriority(t *testing.T) {
	add, remove, err := testLabels.SetPriority(2, []string{"priority/p0", "area/runner", "PRIORITY/P2"})
	if err != nil || !slices.Equal(add, []string{"priority/p1"}) || !slices.Equal(remove, []string{"priority/p0", "PRIORITY/P2"}) {
		t.Errorf("replace priorities = +%v -%v, %v, want second added and both other priorities removed", add, remove, err)
	}
	add, remove, err = testLabels.SetPriority(2, []string{"PRIORITY/P1", "area/runner"})
	if err != nil || len(add)+len(remove) != 0 {
		t.Errorf("repeat priority = +%v -%v, %v, want no changes", add, remove, err)
	}
	for _, position := range []int{0, 4} {
		add, remove, err := testLabels.SetPriority(position, []string{"priority/p0"})
		if err == nil || len(add)+len(remove) != 0 {
			t.Errorf("priority position %d = +%v -%v, %v, want an error with no changes", position, add, remove, err)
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
