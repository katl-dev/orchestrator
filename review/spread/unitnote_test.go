package spread

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// Reject counting moved, split or test files as new, unordered or unbounded
// rows, hidden omissions, and a note taking room from candidate evidence.
func TestUnitNote(t *testing.T) {
	unit := func(measure Measure, path, companion string) Signal {
		return Signal{Key: Key{Measure: measure, Path: path, Companion: companion, Unit: true}, Count: 9}
	}
	head := Head{Structure: Structure{Creations: []string{"a/new.go", "a/new_test.go", "z/new.go"}}}
	for _, p := range []string{"a/moved.go", "a/new.go", "a/new_test.go", "m/part.go", "z/new.go"} {
		head.Paths = append(head.Paths, ChangedPath{p, testClass(p)})
	}
	units := []Signal{
		unit(UnitShare, "z", ""), unit(UnitGrowth, "z", ""), unit(UnitShare, "m", ""),
		unit(CoupledUnits, "b", "z"), unit(CoupledUnits, "a", "z"), unit(UnitShare, "a", ""), unit(SeparateGroups, "z", ""),
	}
	issue := func(k Key) int { return len(k.Path) }
	note, ok := NewUnitNote("end", units, head, issue, 0)
	var got []string
	for _, r := range note.Rows {
		got = append(got, fmt.Sprintf("%s %s %s %v", r.Unit, r.Companion, r.Measure, r.NewPaths))
	}
	want := []string{
		"a z coupled_units [a/new.go z/new.go]", "a  unit_share [a/new.go]", "b z coupled_units [z/new.go]",
		"z  separate_groups [z/new.go]", "z  unit_growth [z/new.go]",
	}
	if !ok || !slices.Equal(got, want) || note.OmittedRows != 1 || note.End != "end" || note.Rows[0].Issue != 1 {
		t.Fatalf("note = %+v", note)
	}

	for i := range 40 {
		p := fmt.Sprintf("a/%02d%s.go", i, strings.Repeat("<", 60))
		head.Paths = append(head.Paths, ChangedPath{p, Code})
		head.Structure.Creations = append(head.Structure.Creations, p)
	}
	const reserved = 500
	note, _ = NewUnitNote("end", units, head, issue, reserved)
	data, _ := json.Marshal(note)
	if len(data) > unitNoteBytes-reserved || len(note.Rows) != 5 || note.Rows[1].OmittedPaths != 41-len(note.Rows[1].NewPaths) {
		t.Fatalf("%d bytes: %+v", len(data), note)
	}
	head.Candidates = []Candidate{{ID: strings.Repeat("x", evidenceBytes-300)}}
	if note, ok := NewUnitNote("end", units, head, issue, reserved); ok {
		t.Fatalf("note crowded the evidence cap: %+v", note)
	}
}
