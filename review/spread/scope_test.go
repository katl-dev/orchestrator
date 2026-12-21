package spread

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func scopeSettings(size int) Settings {
	s := Defaults()
	s.Window, s.Stride, s.TogetherCount, s.TestCount = size, 1, 2, 2
	return s
}

func scopeWindow(t *testing.T, git func(...string) ([]byte, error), end string, settings Settings) Window {
	t.Helper()
	steps, err := ReadWindow(git, end, settings.Window, testClass)
	if err != nil {
		t.Fatal(err)
	}
	for i := range steps {
		steps[i].Cost = Cost{Dollars: new(float64(i + 1))}
	}
	w, err := MeasureWindow(steps, settings)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func unitSignal(measure Measure, unit string) Key {
	return Key{Measure: measure, Unit: true, Path: unit}
}

// Reject counting moved/split files as new files, treating nested files or
// test fixtures as production files, and requiring a hot file for unit share.
func TestUnitShareAndGrowthHistory(t *testing.T) {
	write, remove, commit, git := movementRepo(t)
	for _, p := range []string{"unit/a.go", "unit/b.go", "unit/c.go", "unit/nested/one.go", "unit/fixture_test.go", "other/transfer.go", "unit/remove.go"} {
		write(p, p+" original\n")
	}
	const extracted = "extract A\nextract B\nextract C\n"
	write("other/source.go", "keep\n"+extracted)
	commit()
	for _, p := range []string{"unit/a.go", "unit/b.go", "unit/c.go"} {
		write(p, p+" replacement\n")
		commit()
	}
	remove("other/transfer.go")
	write("unit/transfer.go", "other/transfer.go original\n")
	commit()
	write("other/source.go", "keep\n")
	write("unit/extracted.go", extracted)
	commit()
	write("unit/new1.go", "new one\n")
	write("unit/new2.go", "new two\n")
	commit()
	write("unit/new3.go", "new three\n")
	remove("unit/remove.go")
	commit()
	write("unit/nested/one.go", "nested only\n")
	write("unit/fixture_test.go", "test only\n")
	end := commit()

	settings := scopeSettings(8)
	settings.HotPercent, settings.UnitPercent, settings.UnitGrowth = 30, 62, 2
	w := scopeWindow(t, git, end, settings)
	share := w.Observation(unitSignal(UnitShare, "unit"))
	if !share.Qualifies() || share.Count != 5 || share.Denominator != 8 || !slices.Equal(share.Support, []int{0, 1, 2, 5, 6}) {
		t.Fatalf("share = %+v", share)
	}
	for _, s := range w.Signals {
		if s.Key.Measure == Hot && strings.HasPrefix(s.Key.Path, "unit/") {
			t.Fatalf("unit share had a hot file: %+v", s)
		}
	}
	growth := w.Observation(unitSignal(UnitGrowth, "unit"))
	if !growth.Qualifies() || growth.Count != 2 || !slices.Equal(growth.Support, []int{5, 6}) {
		t.Fatalf("growth = %+v", growth)
	}
	inventory := w.Inventory(Name{Path: "unit", Revision: end, Unit: true})
	if len(inventory.Before) != 4 || len(inventory.After) != 8 {
		t.Fatalf("inventory = %+v", inventory)
	}
	cost := w.CompareCost(growth)
	if cost.Support.Dollars.Total != 2 || *cost.Support.Dollars.Value != 6.5 ||
		cost.Rest.Dollars.Total != 6 || *cost.Rest.Dollars.Value != 3.5 {
		t.Fatalf("growth cost = %+v", cost)
	}
	settings.UnitPercent, settings.UnitGrowth = 63, 3
	w = scopeWindow(t, git, end, settings)
	if w.Observation(share.Key).Qualifies() || w.Observation(growth.Key).Qualifies() || w.Observation(growth.Key).Count != 2 {
		t.Fatal("below-floor unit observations must remain available")
	}
	if share.Level() != (Level{Count: 5, Denominator: 8}) || growth.Level() != (Level{Count: 2}) {
		t.Fatal("incorrect unit crossing levels")
	}
}

// Reject a division inferred from two isolated edits, a one-way unit pair,
// and counting oversized changes in either side of the coupling.
func TestUnitGroupsAndCoupling(t *testing.T) {
	write, _, commit, git := movementRepo(t)
	for _, p := range []string{"unit/a.go", "unit/b.go", "unit/c.go", "unit/d.go", "unit/hub.go", "client/a.go", "service/a.go", "peer/a.go", "other.go"} {
		write(p, p+" original\n")
	}
	commit()
	step := 0
	edit := func(paths ...string) string {
		step++
		for _, p := range paths {
			write(p, fmt.Sprintf("%s step %d\n", p, step))
		}
		return commit()
	}
	edit("unit/a.go", "unit/b.go", "client/a.go", "service/a.go")
	edit("unit/a.go", "unit/b.go", "client/a.go", "service/a.go")
	edit("unit/c.go", "unit/d.go", "service/a.go", "peer/a.go")
	edit("unit/c.go", "unit/d.go", "service/a.go", "peer/a.go")
	edit("unit/a.go", "unit/c.go")
	edit("peer/a.go", "other.go")
	edit("client/a.go", "peer/a.go", "unit/a.go", "unit/b.go", "unit/c.go", "unit/d.go") // too large
	end := edit("other.go")
	settings := scopeSettings(8)
	settings.PairFiles, settings.TogetherPercent, settings.GroupOverlapPercent = 4, 100, 34
	w := scopeWindow(t, git, end, settings)
	key := unitSignal(SeparateGroups, "unit")
	groups := w.Observation(key)
	if !groups.Qualifies() || groups.Count != 3 || !slices.Equal(groups.Support, []int{0, 1, 2, 3, 4}) ||
		!slices.Equal(groups.Groups.Overlap, []int{4}) ||
		!slices.Equal(groups.Groups.First.Support, []int{0, 1, 4}) ||
		!slices.Equal(groups.Groups.Second.Support, []int{2, 3, 4}) {
		t.Fatalf("groups = %+v, pair %+v", groups, groups.Groups)
	}
	coupled := func(a, b string) Signal {
		k := unitSignal(CoupledUnits, a)
		k.Companion = b
		return w.Observation(k)
	}
	oneWay := coupled("client", "service")
	if oneWay.Qualifies() || oneWay.Count != 2 || oneWay.Denominator != 2 || oneWay.OtherDenominator != 4 {
		t.Fatalf("one-way coupling = %+v", oneWay)
	}
	reciprocal := coupled("client", "unit")
	if reciprocal.Qualifies() || reciprocal.Count != 2 || reciprocal.OtherDenominator != 5 {
		t.Fatalf("oversized change leaked into coupling: %+v", reciprocal)
	}
	settings.TogetherPercent = 50
	settings.GroupOverlapPercent = 33
	w = scopeWindow(t, git, end, settings)
	if w.Observation(key).Qualifies() || !coupled("client", "service").Qualifies() ||
		coupled("client", "service").Level() != (Level{Count: 2}) {
		t.Fatal("reciprocal share or overlap boundary incorrect")
	}
	if reversed := coupled("service", "client"); reversed.Key != oneWay.Key || !reversed.Qualifies() ||
		!slices.Equal(reversed.Support, oneWay.Support) {
		t.Fatalf("unit pair is directional: %+v", reversed)
	}
	// A hub with two repeated edges on each side connects the graph. It
	// removes the separate-group discovery even though the original groups
	// retain measurable support for a later comparison.
	edit("unit/a.go", "unit/hub.go")
	edit("unit/a.go", "unit/hub.go")
	edit("unit/c.go", "unit/hub.go")
	end = edit("unit/c.go", "unit/hub.go")
	settings.Window = 12
	w = scopeWindow(t, git, end, settings)
	if w.Observation(key).Qualifies() || w.Observation(key).Groups != nil {
		t.Fatalf("hub failed to connect groups: %+v", w.Observation(key))
	}
	// Supply the same membership at the new pinned end.
	atEnd := func(names []Name) []Name {
		names = slices.Clone(names)
		for i := range names {
			names[i].Revision = end
		}
		return names
	}
	original := w.ObserveGroups(key, atEnd(groups.Groups.First.Members), atEnd(groups.Groups.Second.Members))
	if original.Count != 5 || len(original.Support) != 9 || w.CompareCost(original).Support.Dollars.Total != 9 {
		t.Fatalf("original memberships = %+v", original)
	}
}

// Reject intersections truncated to the floor, counting only the generating
// pair, a hot-frequency boundary rounded down, and treating pure moves or
// oversized edits as growth.
func TestRecurringGainsHistory(t *testing.T) {
	write, remove, commit, git := movementRepo(t)
	files := []string{"dispatch.go", "validation.go", "result_test.go", "extra.go"}
	for _, p := range files {
		write(p, p+" base\n")
	}
	write("busy1.go", "busy1\n")
	write("busy2.go", "busy2\n")
	write("busy3.go", "busy3\n")
	write("old/moved.go", "move content\n")
	write("other.txt", "base\n")
	commit()
	contents := map[string]string{}
	for _, p := range files {
		contents[p] = p + " base\n"
	}
	for i := range 3 {
		for j, p := range files {
			contents[p] += fmt.Sprintf("lease %d handler %d\n", i, j)
			write(p, contents[p])
		}
		commit()
	}
	for i := range 8 {
		// The dispatcher is common, but the other three gainers are rare.
		contents[files[0]] += fmt.Sprintf("dispatcher only %d\n", i)
		write(files[0], contents[files[0]])
		for _, p := range []string{"busy1.go", "busy2.go", "busy3.go"} {
			write(p, p+strings.Repeat("busy growth\n", i+1))
		}
		commit()
	}
	remove("old/moved.go")
	write("new/moved.go", "move content\n")
	commit()
	for _, p := range files {
		write(p, contents[p]+"oversized addition\n")
	}
	write("other.txt", "oversized\n")
	end := commit()
	settings := scopeSettings(13)
	settings.PairFiles, settings.HotPercent, settings.TogetherCount = 4, 26, 8
	w := scopeWindow(t, git, end, settings)
	var names []Name
	for _, p := range files {
		names = append(names, Name{Path: p, Revision: end})
	}
	key := (Key{Measure: GainSet}).WithMembers(names)
	s := w.Observation(key)
	if !s.Qualifies() || s.Count != 3 || s.Denominator != 12 || s.Infrequent != 3 ||
		!slices.Equal(s.MemberGains, []int{11, 3, 3, 3}) || !slices.Equal(s.Support, []int{0, 1, 2}) {
		t.Fatalf("gain set = %+v", s)
	}
	var discovered int
	for _, signal := range w.Signals {
		if signal.Key.Measure == GainSet {
			discovered++
			if signal.Key != key {
				t.Fatalf("unexpected gain set: %+v", signal)
			}
		}
	}
	if discovered != 1 || w.CompareCost(s).Support.Dollars.Total != 3 || s.Level() != (Level{Count: 3}) {
		t.Fatalf("gain discovery or support: %d, %+v", discovered, s)
	}
	if len(w.Changes[11].Gains) != 0 {
		t.Fatalf("pure move manufactured gains: %v", w.Changes[11].Gains)
	}
	settings.HotPercent = 25 // exactly as frequent as the hot floor
	w = scopeWindow(t, git, end, settings)
	if got := w.Observation(key); got.Qualifies() || got.Count != 3 || got.Infrequent != 0 {
		t.Fatalf("below-floor original set = %+v", got)
	}
}

// Exact overlap and support floors must qualify, and equally supported
// components must be selected by overlap and then lexical membership.
func TestDeterministicGroupChoice(t *testing.T) {
	write, _, commit, git := movementRepo(t)
	for _, p := range []string{"a.go", "b.go", "c.go", "d.go", "e.go", "f.go", "g.go", "h.go"} {
		write(p, p+" original\n")
	}
	commit()
	step := 0
	edit := func(paths ...string) string {
		step++
		for _, p := range paths {
			write(p, fmt.Sprintf("%s replacement %d\n", p, step))
		}
		return commit()
	}
	for range 9 {
		edit("a.go", "b.go")
		edit("c.go", "d.go")
		edit("g.go", "h.go")
	}
	edit("a.go", "b.go", "c.go", "d.go")
	var end string
	for range 10 {
		end = edit("e.go", "f.go")
	}
	settings := scopeSettings(38)
	settings.TogetherCount = 10
	key := unitSignal(SeparateGroups, ".")
	w := scopeWindow(t, git, end, settings)
	a, b, c := []Name{{Path: "a.go", Revision: end}, {Path: "b.go", Revision: end}},
		[]Name{{Path: "c.go", Revision: end}, {Path: "d.go", Revision: end}},
		[]Name{{Path: "e.go", Revision: end}, {Path: "f.go", Revision: end}}
	for range 10 {
		got, err := MeasureWindow(w.Changes, settings)
		if err != nil {
			t.Fatal(err)
		}
		s := got.Observation(key)
		if !s.Qualifies() || !slices.Equal(s.Groups.First.Members, a) ||
			!slices.Equal(s.Groups.Second.Members, c) || s.Count != 10 || len(s.Groups.Overlap) != 0 {
			t.Fatalf("group choice = %+v, %+v", s, s.Groups)
		}
	}
	exact := w.ObserveGroups(key, a, b)
	if !exact.Qualifies() || exact.Count != 10 || len(exact.Groups.Overlap) != 1 ||
		exact.Level() != (Level{Count: 10}) {
		t.Fatalf("exact overlap = %+v", exact)
	}
	settings.GroupOverlapPercent = 9
	settings.TogetherCount = 11
	w, err := MeasureWindow(w.Changes, settings)
	if err != nil {
		t.Fatal(err)
	}
	if w.ObserveGroups(key, a, b).Qualifies() || w.Observation(key).Qualifies() {
		t.Fatal("below-floor group qualified")
	}
	settings.TogetherCount, settings.GroupOverlapPercent, settings.GroupCount = 10, 10, 11
	w, err = MeasureWindow(w.Changes, settings)
	if err != nil {
		t.Fatal(err)
	}
	if w.Observation(key).Groups != nil {
		t.Fatal("components linked below the edge count floor")
	}
}

// Two unlike additions in exactly three files qualify at the gain floor.
// A separate sweeping change adds many files only once.
func TestTwoLeaseChanges(t *testing.T) {
	write, _, commit, git := movementRepo(t)
	for _, p := range []string{"validate.go", "dispatch.go", "result.go", "noise1.go", "noise2.go", "noise3.go", "readme.md"} {
		write(p, p+" base\n")
	}
	commit()
	write("validate.go", "validate.go base\ncase gate: validateGate()\n")
	write("dispatch.go", "dispatch.go base\nworkers[gate] = gateWorker\n")
	write("result.go", "result.go base\nresult.Payload = checkedGate\n")
	commit()
	write("validate.go", "validate.go base\ncase gate: validateGate()\ncase rebase: validateBase()\n")
	write("dispatch.go", "dispatch.go base\nworkers[gate] = gateWorker\nworkers[rebase] = rebaseWorker\n")
	write("result.go", "result.go base\nresult.Payload = checkedGate\nresult.Base = newBase\n")
	commit()
	for _, p := range []string{"noise1.go", "noise2.go", "noise3.go"} {
		write(p, p+" base\nonly sweeping addition\n")
	}
	commit()
	var end string
	for i := range 9 {
		write("readme.md", fmt.Sprintf("doc edit %d\n", i))
		end = commit()
	}
	settings := scopeSettings(12)
	settings.HotPercent, settings.TogetherCount = 20, 8
	w := scopeWindow(t, git, end, settings)
	key := (Key{Measure: GainSet}).WithMembers([]Name{
		{Path: "validate.go", Revision: end},
		{Path: "dispatch.go", Revision: end},
		{Path: "result.go", Revision: end},
	})
	count := 0
	for _, s := range w.Signals {
		if s.Key.Measure == GainSet {
			count++
			if s.Key != key || s.Count != 2 || !slices.Equal(s.Support, []int{0, 1}) {
				t.Fatalf("gain set = %+v", s)
			}
		}
	}
	if count != 1 {
		t.Fatalf("discovered %d sets, want one", count)
	}
	settings.GainCount = 3
	w, err := MeasureWindow(w.Changes, settings)
	if err != nil {
		t.Fatal(err)
	}
	if s := w.Observation(key); s.Qualifies() || s.Count != 2 {
		t.Fatalf("below-floor gain observation = %+v", s)
	}
}

// File gains follow the file identity, while unit share follows only whole
// directory moves. A single file transfer must not bring old unit activity.
func TestScopeNamesAcrossTransfers(t *testing.T) {
	write, remove, commit, git := movementRepo(t)
	contents := map[string]string{}
	for _, p := range []string{"a.go", "b.go", "c.go"} {
		contents[p] = p + " base\n"
		write("old/"+p, contents[p])
	}
	write("occupied/keep.go", "keep\n")
	write("readme.md", "initial\n")
	commit()
	for p, body := range contents {
		contents[p] = body + "first " + p + "\n"
		write("old/"+p, contents[p])
	}
	commit()
	for p, body := range contents {
		remove("old/" + p)
		write("new/"+p, body)
	}
	commit()
	for p, body := range contents {
		contents[p] = body + "second " + p + "\n"
		write("new/"+p, contents[p])
	}
	commit()
	remove("new/a.go")
	write("occupied/a.go", contents["a.go"])
	commit()
	write("occupied/a.go", strings.Replace(contents["a.go"], "second", "changed", 1))
	commit()
	write("readme.md", "only doc\n")
	end := commit()
	settings := scopeSettings(6)
	settings.HotPercent = 50
	w := scopeWindow(t, git, end, settings)
	newUnit := w.Observation(unitSignal(UnitShare, "new"))
	occupied := w.Observation(unitSignal(UnitShare, "occupied"))
	if !slices.Equal(newUnit.Support, []int{0, 2}) || !slices.Equal(occupied.Support, []int{4}) ||
		w.Observation(unitSignal(UnitShare, "old")).Count != 0 {
		t.Fatalf("unit activity after moves: new %+v, occupied %+v", newUnit, occupied)
	}
	inventory := w.Inventory(Name{Path: "new", Revision: end, Unit: true})
	if len(inventory.Before) != 3 || len(inventory.After) != 2 || w.Observation(unitSignal(UnitGrowth, "new")).Count != 0 {
		t.Fatalf("moved unit inventory = %+v", inventory)
	}
	key := (Key{Measure: GainSet}).WithMembers([]Name{
		{Path: "occupied/a.go", Revision: end},
		{Path: "new/b.go", Revision: end},
		{Path: "new/c.go", Revision: end},
	})
	if s := w.Observation(key); !s.Qualifies() || !slices.Equal(s.Support, []int{0, 2}) {
		t.Fatalf("translated gain set = %+v", s)
	}
}
