package spread

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// Reject indexing observations by their historical spelling or current class,
// and transferring state across a split, an unmatched deletion or a gap.
func TestWindowNamesAcrossMoves(t *testing.T) {
	write, remove, commit, git := movementRepo(t)
	const part = "extract one\nextract two\nextract three\n"
	write("old/a_test.go", part+"setting zero\n")
	write("old/keep.go", "kept content\n")
	write("companion.go", "companion zero\n")
	write("occupied/another.go", "another content\n")
	commit()
	write("old/a_test.go", part+"setting one\n")
	write("companion.go", "companion one\n")
	first := commit()
	remove("old/a_test.go")
	remove("old/keep.go")
	write("mid/a.go", part+"setting one\n")
	write("mid/keep.go", "kept content\n")
	commit()
	write("mid/a.go", part+"setting two\n")
	write("companion.go", "companion two\n")
	cursor := commit()
	remove("mid/a.go")
	remove("mid/keep.go")
	remove("companion.go")
	write("final/a.go", part+"setting two\n")
	write("final/keep.go", "kept content\n")
	write("renamed.go", "companion two\n")
	commit()
	write("final/a.go", part+"setting three\n")
	write("renamed.go", "companion three\n")
	end := commit()
	settings := Defaults()
	settings.Window, settings.Stride, settings.TogetherCount, settings.TestCount = 5, 1, 2, 2
	settings.TogetherPercent = 60
	measure := func(end string) Window {
		t.Helper()
		steps, err := ReadWindow(git, end, settings.Window, testClass)
		if err != nil {
			t.Fatal(err)
		}
		w, err := MeasureWindow(steps, settings)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	w := measure(end)
	key := Key{Measure: Together, Path: "final/a.go", Companion: "renamed.go"}
	s := w.Observation(key)
	if !s.Qualifies() || s.Denominator != 3 || !slices.Equal(s.Support, []int{0, 2, 4}) {
		t.Fatalf("translated pair = %+v", s)
	}
	if got := w.Observation(Key{Measure: TestMaintenance, Path: "final/a.go"}); !slices.Equal(got.Support, []int{0}) || w.Files[Tests].Counts[0] != 1 || w.Files[Tests].Counts[4] != 0 {
		t.Fatalf("original test classification lost: %+v, %+v", got, w.Files)
	}
	evidence, err := w.Evidence(git, []Signal{s})
	if err != nil {
		t.Fatal(err)
	}
	old := evidence[0].Changes[2]
	if old.Commit != first || len(old.Paths) != 2 || old.Paths[1].Path != "old/a_test.go" || old.Paths[1].Class != Tests || !slices.Contains(old.Paths[1].Lines, "-setting zero") {
		t.Fatalf("original evidence = %+v", old)
	}
	unit := Key{Measure: "unit", Path: "old", Unit: true}
	translatedUnit, _ := w.translation.TranslateKey(unit, first)
	if translatedUnit.Path != "final" || !translatedUnit.Active() || !slices.Equal(w.evidencePaths(translatedUnit, 2), []string{"mid/a.go"}) {
		t.Fatalf("whole unit move = %+v", translatedUnit)
	}
	// The first move falls out of the next full window. Saved and late names
	// need only the steps since their own end, rather than a replay of that move.
	write("unrelated.go", "one\n")
	commit()
	write("unrelated.go", "two\n")
	write("different.go", "a different companion\n")
	write("final/a.go", part+"setting three and a half\n")
	later := commit()
	w = measure(later)
	if w.Changes[0].Parent == first || !slices.Equal(w.Observation(key).Support, []int{0, 2}) ||
		w.Observation(key).Denominator != 3 || w.Observation(Key{Measure: Together, Path: "final/a.go", Companion: "different.go"}).Count != 1 {
		t.Fatalf("sliding support = %+v", w.Observation(key))
	}
	saved := Key{Measure: Together, Path: "mid/a.go", Companion: "companion.go"}
	steps, err := ReadWindow(git, later, 4, testClass)
	if err != nil {
		t.Fatal(err)
	}
	advance := NewTranslation(later, steps)
	advanced, _ := advance.TranslateKey(saved, cursor)
	if advanced != key || saved.Path != "mid/a.go" || saved.Companion != "companion.go" {
		t.Fatalf("saved key advanced to %+v, original %+v", advanced, saved)
	}
	set := (Key{Measure: "set"}).WithMembers([]Name{{Path: "mid/a.go", Revision: cursor}, {Path: "companion.go", Revision: cursor}})
	movedSet, _ := advance.TranslateKey(set, cursor)
	if got := movedSet.Names(later); !slices.Equal(got, []Name{{Path: "final/a.go", Revision: later}, {Path: "renamed.go", Revision: later}}) {
		t.Fatalf("translated membership = %+v", got)
	}
	leave := Disposition{}
	leave.Judge(s.Level(), settings, "leave")
	if !w.Observation(advanced).Qualifies() {
		t.Fatal("sliding pair must still qualify to test the saved leave")
	}
	if selected, _ := SelectCrossings([]Signal{w.Observation(advanced)}, map[Key]Disposition{advanced: leave}, func(int) bool { return false }, 10); len(selected) != 0 {
		t.Fatalf("move reopened leave: %+v", selected)
	}
	write("final/a.go", "setting four\n")
	write("parts/extract.go", part)
	split := commit()
	w = measure(split)
	brokenAtSplit, _ := w.translation.TranslateKey(key, later)
	historical := w.Observation(brokenAtSplit)
	if historical.Qualifies() || !slices.Equal(historical.Support, []int{1}) || !slices.ContainsFunc(w.Historical, func(s Signal) bool { return s.Key == brokenAtSplit }) {
		t.Fatalf("old support after split = %+v", historical)
	}
	remove("final/a.go")
	commit()
	write("final/a.go", "unrelated replacement\n")
	write("renamed.go", "companion four\n")
	reused := commit()
	steps, err = ReadWindow(git, reused, 3, testClass)
	if err != nil {
		t.Fatal(err)
	}
	broken := NewTranslation(reused, steps)
	retired, links := broken.TranslateKey(key, later)
	if retired.Active() || retired == key || links[0].Name != (Name{Path: "final/a.go", Revision: later, State: Retired}) ||
		!slices.Equal(links[0].Successors, []Name{{Path: "final/a.go", Revision: split, State: Retired}, {Path: "parts/extract.go", Revision: reused}}) {
		t.Fatalf("split identity = %+v, links %+v", retired, links)
	}
	w = measure(reused)
	if got := w.Observation(key); !slices.Equal(got.Support, []int{4}) || w.Observation(retired).Qualifies() {
		t.Fatalf("fresh spelling matched historical activity: %+v, old %+v", got, w.Observation(retired))
	}
	_, live := broken.FollowCohort([]Name{{Path: "final/a.go", Revision: later}, {Path: "parts/extract.go", Revision: split}})
	if !slices.Equal(live, []Name{{Path: "parts/extract.go", Revision: reused}}) {
		t.Fatalf("successor union = %+v", live)
	}
	gap, gapLinks := NewTranslation(reused, steps[1:]).TranslateKey(key, later)
	if gap.Active() || gapLinks[0].Name.State != Lost || gap == key {
		t.Fatalf("gap transferred old identity: %+v, %+v", gap, gapLinks)
	}
	hot := Key{Measure: Hot, Path: "final/a.go"}
	for _, translation := range []Translation{broken, NewTranslation(reused, steps[1:])} {
		oldHot, _ := translation.TranslateKey(hot, later)
		state := map[Key]Disposition{oldHot: {Issue: 123, Next: Level{Count: 99}}}
		selected, _ := SelectCrossings([]Signal{w.Observation(hot)}, state, func(int) bool { return true }, 20)
		if len(selected) != 1 || selected[0].Key != hot || state[oldHot].Issue != 123 {
			t.Fatalf("old standing issue covered a fresh name: %+v, %+v", selected, state)
		}
	}
	partial := NewTranslation("missing", []Change{{
		Parent: cursor,
		Commit: later,
		Structure: Structure{
			Moves: []Move{newMove("mid/a.go", "final/a.go", false)},
		},
	}}).Follow(Name{Path: "mid/a.go", Revision: cursor})
	if partial.Name != (Name{Path: "final/a.go", Revision: later, State: Lost}) {
		t.Fatalf("lost chain discarded its last known name: %+v", partial)
	}
}

// Reject following a unit simply because its last code file moved into an
// existing directory, or keeping the old unit alive through non-code files.
func TestUnitNameEndsWhenEmptied(t *testing.T) {
	write, remove, commit, git := movementRepo(t)
	write("old/a.go", "a unique file\n")
	write("old/README.md", "unit documentation\n")
	write("old/fixture_test.go", "test fixture\n")
	write("old/nested/code.go", "nested unit\n")
	write("occupied/b.go", "other unique file\n")
	base := commit()
	remove("old/a.go")
	write("occupied/a.go", "a unique file\n")
	commit()
	write("old/a.go", "fresh unrelated\n")
	end := commit()
	steps, err := ReadWindow(git, end, 2, testClass)
	if err != nil {
		t.Fatal(err)
	}
	advance := NewTranslation(end, steps)
	if got := advance.Follow(Name{Path: "old", Revision: base, Unit: true}).Name; got.State != Retired || got.Revision != base {
		t.Fatalf("old directory = %+v", got)
	}
	if got := advance.Follow(Name{Path: "old/a.go", Revision: base}).Name; got != (Name{Path: "occupied/a.go", Revision: end}) {
		t.Fatalf("moved file = %+v", got)
	}
	remove("occupied/a.go")
	write("other/a.go", "a unique file\n")
	last := commit()
	steps, err = ReadWindow(git, last, 3, testClass)
	if err != nil {
		t.Fatal(err)
	}
	if got := NewTranslation(last, steps).Follow(Name{Path: "occupied", Revision: end, Unit: true}).Name; got != (Name{Path: "occupied", Revision: last, Unit: true}) {
		t.Fatalf("partial directory move transferred unit: %+v", got)
	}
}

// Reject matching by the clipped path list or old hash alone. The same edit
// on the same files survives a move on a rebased tree, even outside the brief.
func TestHeadNamesAcrossRebase(t *testing.T) {
	write, remove, commit, git := movementRepo(t)
	var paths []string
	for i := range 7 {
		p := fmt.Sprintf("file%d.go", i)
		paths = append(paths, p)
		write(p, fmt.Sprintf("call%d(old)\n", i))
	}
	base := commit()
	for i, p := range paths {
		write(p, fmt.Sprintf("call%d(new)\n", i))
	}
	oldHead := commit()
	remove(paths[6])
	paths[6] = "renamed.go"
	for i, p := range paths {
		write(p, fmt.Sprintf("call%d(old)\n", i))
	}
	write("unrelated.txt", "base changed\n")
	baseTree := commit()
	for i, p := range paths {
		write(p, fmt.Sprintf("call%d(new)\n", i))
	}
	headTree := commit()
	read := func(args ...string) string {
		t.Helper()
		out, err := git(args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	newBase := read("commit-tree", baseTree+"^{tree}", "-p", base, "-m", "new base")
	newHead := read("commit-tree", headTree+"^{tree}", "-p", newBase, "-m", "rebased head")
	before, err := MeasureHead(git, base, oldHead, testClass, Defaults())
	if err != nil {
		t.Fatal(err)
	}
	after, err := MeasureHead(git, newBase, newHead, testClass, Defaults())
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Identities) != 1 || len(after.Identities) != 1 || len(before.Identities[0].Key.Names(oldHead)) != 7 {
		t.Fatalf("complete identities: %+v, %+v", before.Identities, after.Identities)
	}
	a, b := before.Identities[0].ID, after.Identities[0].ID
	advance, err := ReadTreeTranslation(git, oldHead, newHead, testClass)
	if err != nil {
		t.Fatal(err)
	}
	if a == b || !reflect.DeepEqual(MatchHead(before, after, advance), map[string]string{a: b}) || before.Identities[0].ID != a {
		t.Fatalf("head matches = %+v", MatchHead(before, after, advance))
	}
	if got := MatchHead(before, after, NewTranslation(newHead, nil)); len(got) != 0 {
		t.Fatalf("gap matched head: %+v", got)
	}
	// Even an identical set hash cannot transfer a judgment through a split
	// whose retained source features the same replacement on the new head.
	retained := before
	retained.Revision = newHead
	broken := NewTranslation(newHead, []Change{{
		Parent: oldHead,
		Commit: newHead,
		Structure: Structure{
			Splits: []Split{{Source: "file6.go", Retained: true, Destinations: []string{"extracted.go"}}},
		},
	}})
	if got := MatchHead(before, retained, broken); len(got) != 0 {
		t.Fatalf("split matched head: %+v", got)
	}
}
