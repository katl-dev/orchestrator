package control

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

func hotAnswers(decisions map[string]string) string {
	var answers []roles.SpreadAnswer
	for path, decision := range decisions {
		answers = append(answers, windowAnswer(hotKey(path), decision))
	}
	return mustJSON(windowResult{Status: "done", SpreadAnswers: answers})
}

// Reject keeping dispositions under the old spelling, translating over the
// overlapping window instead of the steps since the cursor, and rekeying a
// filing when its delayed answer arrives after a rename.
func TestWindowDispositionsFollowMoves(t *testing.T) {
	h := &scriptedReviewer{}
	f := windowFixture(t, h)
	both := func(a, b string, i int) {
		f.repo.commit("main", map[string]string{a: fmt.Sprintf("left %d\n", i), b: fmt.Sprintf("right %d\n", i)}, "both")
	}
	f.windowStep("unclassified", 1)
	f.windowStep("unclassified", 2)
	both("a.go", "b.go", 1)
	both("a.go", "b.go", 2)
	f.reserveSpread()
	end := f.windowDoc().Cursor

	// The rename lands while the reservation has not been judged.
	f.repo.run(f.repo.origin, "mv", "a.go", "m.go")
	f.repo.run(f.repo.origin, "mv", "b.go", "n.go")
	f.repo.commit("main", nil, "rename both")
	f.reopenStore()
	h.results = []string{hotAnswers(map[string]string{"a.go": "leave", "b.go": "issue"})}
	f.windowPass()
	doc := f.windowDoc()
	filing := spreadReviewKey(windowAnswer(hotKey("b.go"), "issue"), end)
	issue := doc.Filed[filing]
	if doc.Cursor != end || doc.Pending != nil || issue == 0 || doc.Dispositions[windowKey(hotKey("b.go"))].Issue != issue {
		t.Fatalf("delayed result did not settle at its own end: %+v", doc)
	}

	check := func() {
		t.Helper()
		f.reopenStore()
		f.windowPass()
		doc := f.windowDoc()
		left, right := doc.Dispositions[windowKey(hotKey("m.go"))], doc.Dispositions[windowKey(hotKey("n.go"))]
		if left.Judged != (spread.Level{Count: 2, Denominator: 4}) || left.Reason == "" || right.Issue != issue {
			t.Fatalf("dispositions lost at %s: %+v", doc.Cursor, doc.Dispositions)
		}
		if _, stale := doc.Dispositions[windowKey(hotKey("a.go"))]; stale || doc.Filed[filing] != issue {
			t.Fatalf("old key kept or filing rekeyed: %+v", doc)
		}
		if len(h.specs) != 1 || len(f.created()) != 1 {
			t.Fatalf("rename caused %d reviews and %d filings", len(h.specs), len(f.created()))
		}
	}
	check()
	f.windowStep("unclassified", 3)
	check()
	both("m.go", "n.go", 3)
	check()
	f.windowStep("unclassified", 4)
	check()
	// The rename has left the window and the leave's level is reached again.
	both("m.go", "n.go", 4)
	check()
	doc = f.windowDoc()
	w, err := f.s.measureHistory(context.Background(), doc.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	if len(w.Changes[0].Structure.Moves)+len(w.Changes[1].Structure.Moves) != 0 || !w.Observation(hotKey("m.go")).Qualifies() {
		t.Fatal("fixture no longer exercises a qualifying key after its rename left the window")
	}

	// An increase to the next level is still judged, once, under the new name.
	h.results = append(h.results, hotAnswers(map[string]string{"m.go": "leave"}))
	both("m.go", "n.go", 5)
	f.windowPass()
	if len(h.specs) != 2 || len(f.created()) != 1 {
		t.Fatalf("higher level: %d reviews, %d filings", len(h.specs), len(f.created()))
	}
}

// Reject inheriting an answer or coverage across a split or a reused path,
// and dropping the split source's issue from the matches offered.
func TestWindowEndedNamesBeginFresh(t *testing.T) {
	part := "extract one\nextract two\nextract three\nextract four\n"
	for _, split := range []bool{false, true} {
		t.Run(fmt.Sprint(split), func(t *testing.T) {
			h := &scriptedReviewer{}
			f := windowFixture(t, h)
			write := func(files map[string]string) { f.repo.commit("main", files, "step") }
			f.windowStep("unclassified", 1)
			f.windowStep("unclassified", 2)
			write(map[string]string{"s.go": part + "kept 1\n"})
			write(map[string]string{"s.go": part + "kept 2\n"})
			first := "leave"
			if split {
				first = "issue"
			}
			h.results = []string{hotAnswers(map[string]string{"s.go": first})}
			f.windowPass()
			issue := f.windowDoc().Dispositions[windowKey(hotKey("s.go"))].Issue

			if split {
				write(map[string]string{"s.go": "kept 2\n", "p.go": part})
			} else {
				f.repo.run(f.repo.origin, "rm", "-q", "s.go")
				f.repo.commit("main", nil, "remove")
			}
			f.windowPass()
			doc := f.windowDoc()
			var ended windowDisposition
			for _, d := range doc.Dispositions {
				if d.Key.Path == "s.go" && !d.Key.Active() {
					ended = d
				}
			}
			if ended.Judged.Count != 2 || ended.Issue != issue || len(h.specs) != 1 {
				t.Fatalf("ended record = %+v, %d reviews", ended, len(h.specs))
			}
			if split && (len(ended.Related) != 2 || ended.Related[0].Path != "p.go" || ended.Related[1].Path != "s.go") {
				t.Fatalf("split parts = %+v", ended.Related)
			}

			write(map[string]string{"s.go": "fresh 1\n"})
			f.windowPass()
			answer := windowAnswer(hotKey("s.go"), "leave")
			if split {
				answer.Decision, answer.CoveredBy = "issue", new(issue)
			}
			h.results = append(h.results, mustJSON(windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{answer}}))
			write(map[string]string{"s.go": "fresh 2\n"})
			f.windowPass()
			if len(h.specs) != 2 || !strings.Contains(h.specs[1].Brief, "Previous: {Judged:{Count:0 ") {
				t.Fatalf("ended name was not judged afresh: %d reviews", len(h.specs))
			}
			if split {
				if !strings.Contains(h.specs[1].Brief, fmt.Sprintf("Possible coverage #%d:", issue)) || len(f.created()) != 1 ||
					f.windowDoc().Dispositions[windowKey(hotKey("s.go"))].Issue != issue {
					t.Fatalf("split source's issue was not offered as a match: %+v", f.windowDoc().Dispositions)
				}
			}
		})
	}
}

// Reject losing a deferred age or a failed crossing, retiring only some of
// the keys holding an ended name, and guessing continuity across a gap.
func TestSpreadDocumentAdvance(t *testing.T) {
	pair := spread.Key{Measure: spread.Together, Path: "a", Companion: "s"}
	unit := spread.Key{Measure: spread.UnitShare, Path: "old", Unit: true}
	wide := spread.Key{Measure: spread.Wide, Class: spread.Total}
	doc := spreadDocument{Cursor: "1", Sequence: 10, Dispositions: map[string]windowDisposition{}}
	put := func(key spread.Key, d spread.Disposition) {
		doc.Dispositions[windowKey(key)] = windowDisposition{Key: key, Disposition: d}
	}
	deferred := spread.Disposition{EligibleSince: 7}
	failed := spread.Disposition{Judged: spread.Level{Count: 3}, Next: spread.Level{Count: 3}, RetryAfter: 14, Reason: "timeout"}
	put(hotKey("a"), deferred)
	put(unit, failed)
	put(wide, failed)
	put(pair, spread.Disposition{Issue: 4})
	put(hotKey("s"), spread.Disposition{Issue: 5})
	put(hotKey("gone"), spread.Disposition{Issue: 6})
	// Left by a rename before names were followed.
	put(hotKey("b"), spread.Disposition{Issue: 99})
	doc.advance("2", 1, spread.NewTranslation("2", []spread.Change{{Commit: "2", Parent: "1", Structure: spread.Structure{
		Moves:       []spread.Move{{From: "a", To: "b"}},
		Directories: []spread.DirectoryMove{{From: "old", To: "new"}},
		Splits:      []spread.Split{{Source: "s", Destinations: []string{"p"}, Retained: true}},
		Deletions:   []string{"gone"},
	}}}))
	moved := unit
	moved.Path = "new"
	for key, want := range map[spread.Key]spread.Disposition{hotKey("b"): deferred, moved: failed, wide: failed} {
		if got := doc.Dispositions[windowKey(key)]; got.Key != key || got.Disposition != want {
			t.Errorf("%+v = %+v, want %+v", key, got, want)
		}
	}
	if doc.Cursor != "2" || doc.Sequence != 11 || len(doc.Dispositions) != 6 {
		t.Fatalf("document = %+v", doc)
	}
	doc.advance("3", 1, spread.NewTranslation("3", []spread.Change{{Commit: "3", Parent: "2", Structure: spread.Structure{
		Moves: []spread.Move{{From: "p", To: "q"}},
	}}}))
	related := func(path string, want ...int) {
		t.Helper()
		if got := doc.relatedIssues(hotKey(path), doc.Cursor); !slices.Equal(got, want) {
			t.Errorf("related to %s = %v, want %v", path, got, want)
		}
	}
	related("q", 4, 5)
	related("s", 4, 5)
	related("p")
	related("gone")
	put(hotKey("c"), spread.Disposition{Issue: 8})
	related("c")
	doc.advance("other", 1, spread.NewTranslation("other", nil))
	for _, d := range doc.Dispositions {
		if d.Key.Active() != (d.Key == wide) {
			t.Errorf("key after gap = %+v", d.Key)
		}
	}
	related("c", 8)
	related("q", 4, 5)
	related("gone")
}

// Reject assuming that the measured window always covers the steps since the
// cursor, which an enlarged window can exceed.
func TestWindowTranslationReadsMissingSteps(t *testing.T) {
	f := windowFixture(t, &scriptedReviewer{})
	cursor := f.windowStep("a.go", 1)
	f.repo.run(f.repo.origin, "mv", "a.go", "m.go")
	f.repo.commit("main", nil, "rename")
	f.windowStep("unclassified", 1)
	end := f.windowStep("unclassified", 2)
	ctx := context.Background()
	if err := f.s.ws.sync(ctx); err != nil {
		t.Fatal(err)
	}
	names, err := f.s.windowTranslation(ctx, end, 3, false, f.s.config().Architecture, make([]spread.Change, 1))
	if err != nil {
		t.Fatal(err)
	}
	if key, _ := names.TranslateKey(hotKey("a.go"), cursor); key != hotKey("m.go") {
		t.Fatalf("translated key = %+v", key)
	}
}

// Reject starting a review for a qualifying unit, using rows measured under
// other path classes, and showing the rows without their issue or new files.
func TestUnitContextAnnotatesDueReview(t *testing.T) {
	for _, tc := range []struct {
		name          string
		due, shown    bool
		incompatible  bool
		missingWindow bool
	}{
		{name: "due", due: true, shown: true},
		{name: "not due"},
		{name: "other path classes", due: true, incompatible: true},
		{name: "no window", due: true, missingWindow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &scriptedReviewer{}
			f, head, _ := spreadFixture(t, h, false, 100)
			const branch = "kindling/issue-7"
			if tc.due {
				head = f.repo.commit(branch, map[string]string{"unit/new.go": "package unit\n"}, "add a file")
			} else {
				f.repo.run(f.repo.origin, "branch", "-f", branch, "main")
				head = f.repo.commit(branch, map[string]string{"unit/new.go": "package unit\n"}, "add a file")
			}
			f.edit(func(st *ghState) { st.PR.Head.SHA = head })
			f.record(implemented(head, 0))
			before := f.next()

			key := spread.Key{Measure: spread.UnitShare, Path: "unit", Unit: true}
			if !tc.missingWindow {
				paths := windowPaths(f.s.config().Architecture)
				if tc.incompatible {
					paths.Code = []string{"other/**"}
				}
				if err := f.s.store.editSpread(func(d *spreadDocument) {
					d.Cursor = "window-end"
					d.Summaries = map[string]windowSummary{"window-end": {Paths: paths, Units: []spread.Signal{{Key: key, Count: 90, Denominator: 300, Threshold: 25}}}}
					d.Dispositions = map[string]windowDisposition{windowKey(key): {Key: key, Disposition: spread.Disposition{Issue: 41}}}
				}); err != nil {
					t.Fatal(err)
				}
			}
			document := mustJSON(f.windowDoc())
			o := spreadObserve(t, f)
			act := derive(o, f.s.config().Limits)
			if act.kind != before.kind || (act.kind == actArchReview) != tc.due {
				t.Fatalf("action = %+v, before the window %+v", act, before)
			}
			if !tc.due {
				return
			}
			h.results = []string{mustJSON(archResult{Status: "judged", SpreadAnswers: []roles.SpreadAnswer{answerSpread(o.spreadHead.Candidates[0], "leave")}})}
			if err := f.s.archReviewJob(context.Background(), o, "two/c/low"); err != nil {
				t.Fatal(err)
			}
			if last := f.lastAttempt(config.RoleArchitecture); !last.archJudgment() || len(h.specs) != 1 {
				t.Fatalf("judgment = %+v, %d calls", last, len(h.specs))
			}
			_, note, shown := strings.Cut(h.specs[0].Brief, unitContextText)
			if shown != tc.shown {
				t.Fatalf("unit context shown = %t, want %t", shown, tc.shown)
			}
			if shown {
				var got spread.UnitNote
				if err := json.NewDecoder(strings.NewReader(note)).Decode(&got); err != nil {
					t.Fatal(err)
				}
				if got.End != "window-end" || len(got.Rows) != 1 || got.Rows[0].Issue != 41 || got.Rows[0].Count != 90 || !slices.Equal(got.Rows[0].NewPaths, []string{"unit/new.go"}) {
					t.Fatalf("note = %+v", got)
				}
			}
			if mustJSON(f.windowDoc()) != document {
				t.Fatal("the annotation changed the window's record")
			}
		})
	}
}
