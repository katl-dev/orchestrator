package spread

import (
	"fmt"
	"testing"
)

// Reject selecting the widest new crossing ahead of still eligible overflow,
// and rejudging a leave merely because it fell below its floor.
func TestSelectCrossings(t *testing.T) {
	settings := Defaults()
	var signals []Signal
	state := map[Key]Disposition{}
	for i := range 7 {
		signals = append(signals, Signal{Key: Key{Measure: Hot, Path: fmt.Sprint(i)}, Count: 10 + i, Denominator: 100, Threshold: 10})
	}
	open := func(i int) bool { return i == 99 }
	d := Disposition{Issue: 99}
	state[signals[6].Key] = d
	got, deferred := SelectCrossings(signals, state, open, 1)
	if len(got) != 5 || deferred != 1 || got[0].Key != signals[5].Key {
		t.Fatalf("selection %v, deferred %d", got, deferred)
	}
	for _, s := range got {
		d := state[s.Key]
		d.Judge(s.Level(), settings, "leave")
		state[s.Key] = d
	}
	signals[5].Count = 25
	got, deferred = SelectCrossings(signals, state, open, 51)
	if len(got) != 2 || deferred != 0 || got[0].Key != signals[0].Key || got[1].Key != signals[5].Key {
		t.Fatalf("selection after revisit %v, deferred %d", got, deferred)
	}
	signals[5].Count = 22
	got, _ = SelectCrossings(signals, state, open, 101)
	if len(got) != 1 {
		t.Fatalf("rounded share crossed early: %v", got)
	}
}

func TestFailedCrossingWaitsForFreshWindow(t *testing.T) {
	settings := Defaults()
	s := Signal{Key: Key{Measure: Together, Path: "a", Companion: "b"}, Count: 8, Denominator: 10, Threshold: 75, CountThreshold: 8}
	d := Disposition{}
	d.Fail(s.Level(), 1, settings, "failed")
	state := map[Key]Disposition{s.Key: d}
	open := func(int) bool { return false }
	if got, _ := SelectCrossings([]Signal{s}, state, open, 300); len(got) != 0 {
		t.Fatal(got)
	}
	if got, _ := SelectCrossings([]Signal{s}, state, open, 301); len(got) != 1 {
		t.Fatal(got)
	}
	d.Judge(s.Level(), settings, "leave")
	if d.Next.Count != 12 {
		t.Fatal(d)
	}
}

func TestRevisitLevelsAreExact(t *testing.T) {
	if got := RevisitLevel(Level{Count: 9}, 150); got.Count != 14 {
		t.Fatalf("count revisit = %+v, want 14", got)
	}
	next := RevisitLevel(Level{Count: 1, Denominator: 3}, 150)
	if (Level{Count: 49, Denominator: 100}).ratio().Cmp(next.ratio()) >= 0 ||
		(Level{Count: 50, Denominator: 100}).ratio().Cmp(next.ratio()) != 0 {
		t.Fatalf("share revisit = %s, want exactly one half", next.ratio())
	}
}

// Reject an ordering that puts units first only among keys of the same age, or
// that lets a judged unit hold its place.
func TestSelectCrossingsUnitsFirst(t *testing.T) {
	var files []Signal
	for i := range 6 {
		files = append(files, Signal{Key: Key{Measure: Hot, Path: fmt.Sprint(i)}, Count: 90, Denominator: 100, Threshold: 10})
	}
	state := map[Key]Disposition{}
	open := func(int) bool { return false }
	SelectCrossings(files, state, open, 1) // the files are now the older keys

	unit := Signal{Key: Key{Measure: UnitShare, Path: "pkg", Unit: true}, Count: 30, Denominator: 100, Threshold: 25}
	signals := append(files, unit)
	got, deferred := SelectCrossings(signals, state, open, 51)
	if len(got) != 5 || deferred != 2 || got[0].Key != unit.Key {
		t.Fatalf("selection %v, deferred %d", got, deferred)
	}

	d := state[unit.Key]
	d.Judge(unit.Level(), Defaults(), "leave")
	state[unit.Key] = d
	got, _ = SelectCrossings(signals, state, open, 101)
	for _, s := range got {
		if s.Key == unit.Key {
			t.Fatalf("a judged unit was selected below its revisit level: %v", got)
		}
	}
}
