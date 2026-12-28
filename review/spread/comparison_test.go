package spread

import (
	"slices"
	"strings"
	"testing"
)

// Reject searching for the old replacement text, using paths outside the
// original cohort, losing a renamed member, or losing the measure when a
// correction deletes a member.
func TestSpreadCorrectionTracksOriginalHeadPaths(t *testing.T) {
	write, remove, commit, git := movementRepo(t)
	settings := Defaults()
	settings.Window, settings.Stride = 2, 1
	settings.TestCount, settings.TogetherCount = 2, 2
	classify := func(p string) Class {
		if strings.HasSuffix(p, ".go") {
			return Code
		}
		return Other
	}
	files := []string{"a.go", "b.go", "c.go", "d.go", "retired.go"}
	for _, p := range files {
		write(p, p+" call(1)\n")
	}
	write("other.go", "other call(2)\n")
	commit()
	for _, p := range files {
		write(p, p+" call(2)\n")
	}
	commit()
	write("note", "first window")
	findingEnd := commit()

	remove("d.go")
	remove("retired.go")
	write("renamed.go", "d.go call(2)\n")
	commit()
	for _, p := range []string{"a.go", "b.go", "c.go", "other.go"} {
		write(p, p+" call(3)\n")
	}
	commit()
	for _, p := range []string{"a.go", "b.go", "c.go", "renamed.go"} {
		if p == "renamed.go" {
			write(p, "d.go call(2, flag)\n")
		} else {
			write(p, p+" call(3, flag)\n")
		}
	}
	afterEnd := commit()
	window := func(end string) Window {
		t.Helper()
		changes, err := ReadWindow(git, end, settings.Window, classify)
		if err != nil {
			t.Fatal(err)
		}
		w, err := MeasureWindow(changes, settings)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	raw, err := git("rev-list", "--first-parent", afterEnd)
	if err != nil {
		t.Fatal(err)
	}
	before, after := window(findingEnd), window(afterEnd)
	for _, tc := range []struct {
		kind  CandidateKind
		after int
	}{{RepeatedEdit, 1}, {AuthorDecision, 2}} {
		f := Finding{Revision: findingEnd, Key: headKey(findingEnd, files), Head: tc.kind}
		result, err := CompareCorrection(git, classify, strings.Fields(string(raw)), before, after, f)
		if err != nil {
			t.Fatal(err)
		}
		if result.Before.Measure == nil || result.Before.Measure.Count != 1 ||
			result.After.Measure == nil || result.After.Measure.Count != tc.after ||
			result.After.Affected.Changes != tc.after || result.After.Whole.Changes != 2 ||
			result.After.Whole.Cost.Dollars.Known != 0 || result.After.Whole.Cost.Dollars.Total != 2 ||
			!slices.ContainsFunc(result.After.Names, func(n ComparedName) bool {
				return n.Original.Path == "d.go" && n.AtEnd.Name.Path == "renamed.go" && n.AtEnd.Name.State == Live
			}) ||
			!slices.ContainsFunc(result.After.Names, func(n ComparedName) bool {
				return n.Original.Path == "retired.go" && n.AtEnd.Name.State == Retired && n.Support.Changes == 0
			}) {
			t.Fatalf("%s comparison: %+v", tc.kind, result)
		}
	}
}

// Reject reinstating the same path after a deletion and using it as evidence
// that the originally reported obligation still reaches that file.
func TestSpreadCorrectionReportsMissingPaths(t *testing.T) {
	write, remove, commit, git := movementRepo(t)
	write("a.go", "a\n")
	commit()
	write("a.go", "b\n")
	commit()
	write("a.go", "c\n")
	beforeEnd := commit()
	remove("a.go")
	commit()
	write("a.go", "a new and unrelated file\n")
	commit()
	write("a.go", "more unrelated work\n")
	afterEnd := commit()

	settings := Defaults()
	settings.Window, settings.Stride = 2, 1
	settings.TestCount, settings.TogetherCount = 2, 2
	classify := func(string) Class { return Code }
	read := func(end string) Window {
		t.Helper()
		changes, err := ReadWindow(git, end, 2, classify)
		if err != nil {
			t.Fatal(err)
		}
		w, err := MeasureWindow(changes, settings)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	raw, err := git("rev-list", "--first-parent", afterEnd)
	if err != nil {
		t.Fatal(err)
	}
	f := Finding{Revision: beforeEnd, Key: Key{Measure: Hot, Path: "a.go"}}
	c, err := CompareCorrection(git, classify, strings.Fields(string(raw)), read(beforeEnd), read(afterEnd), f)
	if err != nil {
		t.Fatal(err)
	}
	if c.Before.Measure == nil || c.Before.Measure.Count != 2 || c.After.Measure != nil ||
		len(c.After.Names) != 1 || c.After.Names[0].AtEnd.Name.State != Retired ||
		c.After.Affected.Changes != 0 || c.After.Whole.Changes != 2 {
		t.Fatalf("missing path comparison: %+v", c)
	}
}

// Reject requiring the original gain set to be rediscovered in the after
// window before measuring its remaining support.
func TestSpreadCorrectionMeasuresOriginalGainSet(t *testing.T) {
	write, _, commit, git := movementRepo(t)
	files := []string{"a.go", "b.go", "c.go"}
	var members []Name
	for _, p := range files {
		write(p, p+"\n")
		members = append(members, Name{Path: p})
	}
	commit()
	grow := func(lines string) string {
		for _, p := range files {
			write(p, p+"\n"+lines)
		}
		return commit()
	}
	grow("first\n")
	grow("first\nsecond\n")
	write("note", "before\n")
	beforeEnd := commit()
	grow("first\nsecond\ncorrection\n")
	grow("first\nsecond\ncorrection\none later\n")
	write("note", "after one\n")
	commit()
	write("note", "after two\n")
	afterEnd := commit()

	settings := scopeSettings(3)
	settings.HotPercent = 100
	before, after := scopeWindow(t, git, beforeEnd, settings), scopeWindow(t, git, afterEnd, settings)
	key := (Key{Measure: GainSet}).WithMembers(members)
	signal := before.Observation(key)
	if !signal.Qualifies() || slices.ContainsFunc(after.Signals, func(s Signal) bool { return s.Key == key }) {
		t.Fatal("fixture must qualify the original set and leave it undiscovered after correction")
	}
	raw, err := git("rev-list", "--first-parent", afterEnd)
	if err != nil {
		t.Fatal(err)
	}
	result, err := CompareCorrection(git, testClass, strings.Fields(string(raw)), before, after, before.Finding(signal))
	if err != nil {
		t.Fatal(err)
	}
	if result.Before.Measure == nil || result.Before.Measure.Count != 2 ||
		result.After.Measure == nil || result.After.Measure.Count != 1 || result.After.Affected.Changes != 1 ||
		!slices.Contains(result.After.Notes, "below threshold") {
		t.Fatalf("original gain set missing below threshold: %+v", result)
	}
}

// Reject comparing the old pathname, losing edits before a move inside
// either window, or assigning the excluded move's cost to a cohort.
func TestSpreadCorrectionComparesCostAcrossMoves(t *testing.T) {
	write, remove, commit, git := movementRepo(t)
	move := func(from, to, body string) string {
		remove(from)
		write(to, body)
		return commit()
	}
	write("old/a.go", "base\n")
	commit()
	write("old/a.go", "earlier edit\n")
	commit()
	finding := move("old/a.go", "first/a.go", "earlier edit\n")
	write("first/a.go", "last earlier edit\n")
	beforeEnd := commit()
	correction := move("first/a.go", "new/a.go", "last earlier edit\n")
	write("new/a.go", "later edit\n")
	commit()
	move("new/a.go", "final/a.go", "later edit\n")
	write("final/a.go", "last later edit\n")
	afterEnd := commit()
	raw, err := git("rev-list", "--first-parent", afterEnd)
	if err != nil {
		t.Fatal(err)
	}
	settings := scopeSettings(3)
	before, after := scopeWindow(t, git, beforeEnd, settings), scopeWindow(t, git, afterEnd, settings)
	f := Finding{Revision: finding, Key: Key{Measure: Hot, Path: "first/a.go"}}
	for _, test := range []struct {
		name  string
		delta float64
	}{{"unchanged", 0}, {"lower", 1}} {
		t.Run(test.name, func(t *testing.T) {
			for i := range after.Changes {
				after.Changes[i].Cost.Dollars = new(float64(i+1) - test.delta)
			}
			c, err := CompareCorrection(git, testClass, strings.Fields(string(raw)), before, after, f)
			if err != nil {
				t.Fatal(err)
			}
			if c.Before.Measure == nil || c.After.Measure == nil ||
				c.Before.Measure.Key.Path != "first/a.go" || c.After.Measure.Key.Path != "final/a.go" ||
				c.Before.Measure.Count != 2 || c.After.Measure.Count != 2 ||
				len(c.Movement) != 1 || c.Movement[0].Commit != correction {
				t.Fatalf("unexpected comparison: %+v", c)
			}
			b, a := c.Before.Affected.Cost.Dollars, c.After.Affected.Cost.Dollars
			if b.Value == nil || a.Value == nil || *b.Value != 2 || *a.Value != 2-test.delta {
				t.Fatalf("unexpected supporting cost: before %+v after %+v", b, a)
			}
		})
	}
}

// Reject losing the original unit's files because the unit itself survives,
// counting a joint edit twice, or reporting a split as a measured fall.
func TestSpreadCorrectionFollowsUnitFilesThroughSplit(t *testing.T) {
	write, remove, commit, git := movementRepo(t)
	const a = "part A1\npart A2\npart A3\n"
	const b = "part B1\npart B2\npart B3\n"
	write("unit/source.go", a+b)
	write("unit/stays.go", "unchanged\n")
	commit()
	write("unit/source.go", a+b+"new line\n")
	commit()
	write("note", "before\n")
	beforeEnd := commit()
	remove("unit/source.go")
	write("left/a.go", a)
	write("right/b.go", b)
	correction := commit()
	write("left/a.go", a+"first A edit\n")
	write("right/b.go", b+"first B edit\n")
	commit()
	write("right/b.go", b+"second B edit\n")
	afterEnd := commit()
	raw, err := git("rev-list", "--first-parent", afterEnd)
	if err != nil {
		t.Fatal(err)
	}
	settings := scopeSettings(2)
	before, after := scopeWindow(t, git, beforeEnd, settings), scopeWindow(t, git, afterEnd, settings)
	for _, key := range []Key{{Measure: Hot, Path: "unit/source.go"}, unitSignal(UnitShare, "unit")} {
		c, err := CompareCorrection(git, testClass, strings.Fields(string(raw)), before, after, before.Finding(before.Observation(key)))
		if err != nil {
			t.Fatal(err)
		}
		if c.Before.Measure == nil || c.After.Measure != nil || c.After.Affected.Changes != 2 ||
			len(c.Movement) != 1 || c.Movement[0].Commit != correction || len(c.Movement[0].Splits) != 1 {
			t.Fatalf("%s split comparison: %+v", key.Measure, c)
		}
		checkParts := func(row ComparedName, left, right string) {
			t.Helper()
			if row.Support.Changes != 2 || row.Source != nil || len(row.Parts) != 2 ||
				row.Parts[0].Name.Path != left || row.Parts[0].Changes != 1 ||
				row.Parts[1].Name.Path != right || row.Parts[1].Changes != 2 ||
				row.Support.Cost.Dollars.Known != 2 || *row.Support.Cost.Dollars.Value != 1.5 {
				t.Fatalf("wrong split support and costs: %+v", row)
			}
		}
		row := c.After.Names[0]
		if row.Original.Path != "unit/source.go" || row.AtEnd.Name.State != Retired {
			t.Fatalf("split path did not retire: %+v", row)
		}
		checkParts(row, "left/a.go", "right/b.go")
		if key.Unit {
			unit := c.After.Names[len(c.After.Names)-1]
			if unit.Original.Path != "unit" || unit.AtEnd.Name.State != Live {
				t.Fatalf("surviving unit lost: %+v", unit)
			}
			// The unchanged original file still has a known directory with
			// empty support, alongside both active parts of the split.
			if len(unit.Parts) != 3 || unit.Parts[2].Name.Path != "unit" || unit.Parts[2].Changes != 0 {
				t.Fatalf("wrong unit scope: %+v", unit)
			}
			unit.Parts = unit.Parts[:2]
			checkParts(unit, "left", "right")
		}
	}
}

// Reject substituting the after window's discovered groups for the original
// pair when one of the original groups drops below its discovery floor.
func TestSpreadCorrectionMeasuresOriginalGroups(t *testing.T) {
	write, remove, commit, git := movementRepo(t)
	files := []string{"a.go", "b.go", "c.go", "d.go"}
	edit := func(dir, body string, members []string) string {
		for _, file := range members {
			write(dir+"/"+file, file+"\n"+body)
		}
		return commit()
	}
	edit("old", "base\n", files)
	edit("old", "first\n", files[:2])
	edit("old", "first\n", files[2:])
	edit("old", "second\n", files[:2])
	beforeEnd := edit("old", "second\n", files[2:])
	for _, file := range files {
		remove("old/" + file)
		write("new/"+file, file+"\nsecond\n")
	}
	commit()
	edit("new", "one later\n", files[:2])
	edit("new", "two later\n", files[:2])
	edit("new", "one later\n", files[2:])
	write("note", "unrelated\n")
	afterEnd := commit()
	raw, err := git("rev-list", "--first-parent", afterEnd)
	if err != nil {
		t.Fatal(err)
	}
	settings := scopeSettings(4)
	before, after := scopeWindow(t, git, beforeEnd, settings), scopeWindow(t, git, afterEnd, settings)
	signal := before.Observation(unitSignal(SeparateGroups, "old"))
	if !signal.Qualifies() || after.Observation(unitSignal(SeparateGroups, "new")).Qualifies() {
		t.Fatal("fixture needs qualifying groups before and no qualifying groups after")
	}
	result, err := CompareCorrection(git, testClass, strings.Fields(string(raw)), before, after, before.Finding(signal))
	if err != nil {
		t.Fatal(err)
	}
	if result.Before.GroupSupport != [3]int{2, 2, 0} || result.After.GroupSupport != [3]int{2, 1, 0} ||
		result.After.Measure == nil || result.After.Measure.Key != unitSignal(SeparateGroups, "new") ||
		result.After.Measure.Count != 1 || result.After.Support != 3 || !slices.Contains(result.After.Notes, "below threshold") {
		t.Fatalf("wrong original group observations: %+v", result)
	}
}
