package control

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/window"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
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
		f.repo.Commit("main", map[string]string{a: fmt.Sprintf("left %d\n", i), b: fmt.Sprintf("right %d\n", i)}, "both")
	}
	f.windowStep("unclassified", 1)
	f.windowStep("unclassified", 2)
	both("a.go", "b.go", 1)
	both("a.go", "b.go", 2)
	f.reserveSpread()
	end := f.windowDoc().Cursor

	// The rename lands while the reservation has not been judged.
	f.repo.Run(f.repo.Origin, "mv", "a.go", "m.go")
	f.repo.Run(f.repo.Origin, "mv", "b.go", "n.go")
	f.repo.Commit("main", nil, "rename both")
	f.reopenStore()
	h.results = []string{hotAnswers(map[string]string{"a.go": "leave", "b.go": "issue"})}
	f.windowPass()
	doc := f.windowDoc()
	filing := issue.SpreadReviewKey(windowAnswer(hotKey("b.go"), "issue"), end)
	number := doc.Filed[filing]
	if doc.Cursor != end || doc.Pending != nil || number == 0 || doc.Dispositions[window.ID(hotKey("b.go"))].Issue != number {
		t.Fatalf("delayed result did not settle at its own end: %+v", doc)
	}

	check := func() {
		t.Helper()
		f.reopenStore()
		f.windowPass()
		doc := f.windowDoc()
		left, right := doc.Dispositions[window.ID(hotKey("m.go"))], doc.Dispositions[window.ID(hotKey("n.go"))]
		if left.Judged != (spread.Level{Count: 2, Denominator: 4}) || left.Reason == "" || right.Issue != number {
			t.Fatalf("dispositions lost at %s: %+v", doc.Cursor, doc.Dispositions)
		}
		if _, stale := doc.Dispositions[window.ID(hotKey("a.go"))]; stale || doc.Filed[filing] != number {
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
	cfg := f.s.config()
	changes, err := spread.ReadWindow(func(args ...string) ([]byte, error) {
		return f.s.ws.GitOutput(t.Context(), f.s.ws.Mirror(), "", nil, args...)
	}, doc.Cursor, cfg.Spread.Window, cfg.Architecture.Classify)
	if err != nil {
		t.Fatal(err)
	}
	w, err := spread.MeasureWindow(changes, cfg.Spread)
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

// Reject selecting with ages under the old names, dropping the original age
// when saving a renamed disposition, and repeatedly postponing a key by
// restarting its age at each rename.
func TestWindowDeferredOverflowFollowsMoves(t *testing.T) {
	h := &scriptedReviewer{}
	f := windowFixture(t, h)
	f.configure(func(c *config.Config) { c.Spread.Stride = 2 })
	groupEdits := func(step int, group string, extra ...string) map[string]string {
		content := fmt.Sprintf("var a = %d\n", step)
		files := map[string]string{}
		for i := range 5 {
			files[fmt.Sprintf("%s%d.go", group, i)] = content
		}
		for _, path := range extra {
			files[path] = content
		}
		return files
	}
	reserve := func(deferred int, paths ...string) window.Document {
		t.Helper()
		f.reserveSpread()
		f.reopenStore()
		doc := f.windowDoc()
		if doc.Pending == nil {
			t.Fatalf("window %d has no pending review", doc.Sequence)
		}
		if got := doc.Pending.Selected; !slices.EqualFunc(got, paths, func(signal spread.Signal, path string) bool {
			return signal.Key == hotKey(path)
		}) {
			t.Fatalf("window %d selected %+v, want hot keys %v in order", doc.Sequence, got, paths)
		}
		if got := doc.Summaries[doc.Cursor].Deferred; got != deferred {
			t.Fatalf("window %d deferred %d, want %d", doc.Sequence, got, deferred)
		}
		return doc
	}
	settle := func(doc window.Document) {
		t.Helper()
		answers := map[string]string{}
		for _, signal := range doc.Pending.Selected {
			answers[signal.Key.Path] = "leave"
		}
		h.results = append(h.results, hotAnswers(answers))
		f.windowPass()
		doc = f.windowDoc()
		if attempt := doc.Summaries[doc.Cursor].Attempt; doc.Pending != nil || attempt == nil || attempt.Outcome != ledger.OutcomeStructured {
			t.Fatalf("window %d did not settle the leave answers", doc.Sequence)
		}
		f.reopenStore()
	}

	// Ten equally hot rivals put x.go in overflow for two ends. At most six
	// files are edited per step, below the width floors.
	f.repo.Commit("main", groupEdits(1, "a"), "step 1")
	f.repo.Commit("main", groupEdits(2, "a", "x.go"), "step 2")
	f.repo.Commit("main", groupEdits(3, "b", "x.go"), "step 3")
	f.repo.Commit("main", groupEdits(4, "b"), "step 4")
	doc := reserve(6, "a0.go", "a1.go", "a2.go", "a3.go", "a4.go")
	x := window.ID(hotKey("x.go"))
	first := doc.Dispositions[x].EligibleSince
	if first == 0 || first != doc.Sequence {
		t.Fatalf("x.go eligible since %d, want first window sequence %d", first, doc.Sequence)
	}
	settle(doc)

	// Move the one-line file without editing it so the exact move adds no support.
	f.windowStep("x.go", 5)
	f.repo.Run(f.repo.Origin, "mv", "x.go", "y.go")
	f.repo.Commit("main", nil, "step 6")
	doc = reserve(1, "b0.go", "b1.go", "b2.go", "b3.go", "b4.go")
	y := window.ID(hotKey("y.go"))
	if got := doc.Dispositions[y].EligibleSince; got != first || doc.Sequence <= first {
		t.Fatalf("y.go eligible since %d at window %d, want %d from an earlier window", got, doc.Sequence, first)
	}
	if _, stale := doc.Dispositions[x]; stale {
		t.Fatal("x.go disposition survived the move to y.go")
	}
	settle(doc)

	// Both edits supporting z.go were made under earlier names, in steps 5
	// and 7. All qualifying keys have two edits in four steps, so only age
	// can put z.go ahead of the newcomers.
	f.repo.Commit("main", groupEdits(7, "n", "y.go"), "step 7")
	f.repo.Run(f.repo.Origin, "mv", "y.go", "z.go")
	f.repo.Commit("main", groupEdits(8, "n"), "step 8")
	doc = reserve(1, "z.go", "n0.go", "n1.go", "n2.go", "n3.go")
	if got := doc.Dispositions[window.ID(hotKey("z.go"))].EligibleSince; got != first {
		t.Fatalf("z.go eligible since %d, want %d", got, first)
	}
	if got := doc.Dispositions[window.ID(hotKey("n4.go"))].EligibleSince; got != doc.Sequence {
		t.Fatalf("n4.go eligible since %d, want current window sequence %d", got, doc.Sequence)
	}
	if _, stale := doc.Dispositions[y]; stale {
		t.Fatal("y.go disposition survived the move to z.go")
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
			write := func(files map[string]string) { f.repo.Commit("main", files, "step") }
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
			number := f.windowDoc().Dispositions[window.ID(hotKey("s.go"))].Issue

			if split {
				write(map[string]string{"s.go": "kept 2\n", "p.go": part})
			} else {
				f.repo.Run(f.repo.Origin, "rm", "-q", "s.go")
				f.repo.Commit("main", nil, "remove")
			}
			f.windowPass()
			doc := f.windowDoc()
			var ended window.Tracked
			for _, d := range doc.Dispositions {
				if d.Key.Path == "s.go" && !d.Key.Active() {
					ended = d
				}
			}
			if ended.Judged.Count != 2 || ended.Issue != number || len(h.specs) != 1 {
				t.Fatalf("ended record = %+v, %d reviews", ended, len(h.specs))
			}
			if split && (len(ended.Related) != 2 || ended.Related[0].Path != "p.go" || ended.Related[1].Path != "s.go") {
				t.Fatalf("split parts = %+v", ended.Related)
			}

			write(map[string]string{"s.go": "fresh 1\n"})
			f.windowPass()
			answer := windowAnswer(hotKey("s.go"), "leave")
			if split {
				answer.Decision, answer.CoveredBy = "issue", new(number)
			}
			h.results = append(h.results, mustJSON(windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{answer}}))
			write(map[string]string{"s.go": "fresh 2\n"})
			f.windowPass()
			if len(h.specs) != 2 || !strings.Contains(h.specs[1].Brief, "Previous: {Judged:{Count:0 ") {
				t.Fatalf("ended name was not judged afresh: %d reviews", len(h.specs))
			}
			if split {
				if !strings.Contains(h.specs[1].Brief, fmt.Sprintf("Possible coverage #%d:", number)) || len(f.created()) != 1 ||
					f.windowDoc().Dispositions[window.ID(hotKey("s.go"))].Issue != number {
					t.Fatalf("split source's issue was not offered as a match: %+v", f.windowDoc().Dispositions)
				}
			}
		})
	}
}

// Reject following an absent format-8 key through a fresh file or choosing
// between two records that would translate along the same move chain.
func TestWindowUpgradeRetiresAbsentPaths(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%t", existing), func(t *testing.T) {
			f := windowFixture(t, &scriptedReviewer{})
			f.configure(func(c *config.Config) { c.Spread.Stride = 3 })
			f.windowStep("a.go", 1)
			f.repo.Run(f.repo.Origin, "rm", "a.go")
			files := map[string]string{"unclassified": "cursor\n"}
			if existing {
				files["x.go"] = "still present\n"
			}
			cursor := f.repo.Commit("main", files, "remove the old a.go")
			cfg := f.s.config()
			stale := spread.Disposition{Issue: 91, Reason: "old path", Next: spread.Level{Count: 4, Denominator: 4}}
			live := spread.Disposition{Issue: 92, Reason: "live path"}
			if err := f.s.spreadRow().Edit(func(d *window.Document) {
				d.Cursor, d.Sequence = cursor, 4
				d.Settings, d.Paths = cfg.Spread, cfg.Architecture
				d.Dispositions = map[string]window.Tracked{window.ID(hotKey("a.go")): {Key: hotKey("a.go"), Disposition: stale}}
				if existing {
					d.Dispositions[window.ID(hotKey("x.go"))] = window.Tracked{Key: hotKey("x.go"), Disposition: live}
				}
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.database().Exec("PRAGMA user_version = 8"); err != nil {
				t.Fatal(err)
			}
			f.reopenStore()
			if !f.windowDoc().CheckLegacyPaths {
				t.Fatal("upgrade did not mark legacy path keys")
			}
			f.add(github.Issue{Number: 91, Title: "Old issue"})
			f.add(github.Issue{Number: 92, Title: "Live issue"})
			if existing {
				f.repo.Run(f.repo.Origin, "mv", "x.go", "a.go")
				f.repo.Commit("main", nil, "move through vacant a.go")
			} else {
				f.windowStep("a.go", 2)
			}
			f.repo.Run(f.repo.Origin, "mv", "a.go", "b.go")
			f.repo.Commit("main", nil, "move onward")
			end := f.windowStep("b.go", 3)
			f.reserveSpread()
			f.reopenStore()
			doc := f.windowDoc()
			if doc.Cursor != end || doc.CheckLegacyPaths {
				t.Fatalf("advance did not settle the migration at %s: %+v", end, doc)
			}
			retired := hotKey("a.go")
			retired.PathHistory = string(spread.Retired) + ":" + cursor
			if d := doc.Dispositions[window.ID(retired)]; d.Disposition != stale {
				t.Fatalf("absent key's evidence was lost: %+v", d)
			}
			got := doc.Dispositions[window.ID(hotKey("b.go"))]
			if existing {
				if got.Disposition != live || doc.Pending != nil {
					t.Fatalf("live file lost its own disposition: %+v, pending %+v", got, doc.Pending)
				}
			} else if got.Issue != 0 || got.Reason != "" || doc.Pending == nil ||
				len(doc.Pending.Selected) != 1 || doc.Pending.Selected[0].Key != hotKey("b.go") {
				t.Fatalf("new file did not qualify afresh: %+v, pending %+v", got, doc.Pending)
			}
		})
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
				head = f.repo.Commit(branch, map[string]string{"unit/new.go": "package unit\n"}, "add a file")
			} else {
				f.repo.Run(f.repo.Origin, "branch", "-f", branch, "main")
				head = f.repo.Commit(branch, map[string]string{"unit/new.go": "package unit\n"}, "add a file")
			}
			f.edit(func(st *githubtest.State) { st.PR.Head.SHA = head })
			f.record(implemented(head, 0))
			before := f.next()

			key := spread.Key{Measure: spread.UnitShare, Path: "unit", Unit: true}
			if !tc.missingWindow {
				paths := f.s.config().Architecture
				if tc.incompatible {
					paths.Code = []string{"other/**"}
				}
				if err := f.s.spreadRow().Edit(func(d *window.Document) {
					d.Cursor = "window-end"
					d.Summaries = map[string]window.Summary{"window-end": {Paths: paths, Units: []spread.Signal{{Key: key, Count: 90, Denominator: 300, Threshold: 25}}}}
					d.Dispositions = map[string]window.Tracked{window.ID(key): {Key: key, Disposition: spread.Disposition{Issue: 41}}}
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
			h.results = []string{mustJSON(archResult{Status: "judged", SpreadAnswers: []roles.SpreadAnswer{answerSpread(o.SpreadHead.Candidates[0], "leave")}})}
			if err := runArchReview(f.s, context.Background(), jobOf(o), o, "two/c/low"); err != nil {
				t.Fatal(err)
			}
			if last := f.lastAttempt(config.RoleArchitecture); !last.ArchJudgment() || len(h.specs) != 1 {
				t.Fatalf("judgment = %+v, %d calls", last, len(h.specs))
			}
			_, note, shown := strings.Cut(h.specs[0].Brief, unitContextHeading)
			if shown != tc.shown {
				t.Fatalf("unit context shown = %t, want %t", shown, tc.shown)
			}
			if shown {
				var got spread.UnitNote
				if err := json.NewDecoder(strings.NewReader(note[strings.IndexByte(note, '{'):])).Decode(&got); err != nil {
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

// Reject leaving room based on the candidate's stored JSON instead of the
// actual brief, which includes issue excerpts and omits the membership list.
func TestUnitContextUsesRenderedEvidenceBudget(t *testing.T) {
	for _, largeExcerpts := range []bool{false, true} {
		t.Run(fmt.Sprintf("large excerpts=%t", largeExcerpts), func(t *testing.T) {
			h := &scriptedReviewer{}
			f, _, _ := spreadFixture(t, h, false, 100)
			head := f.repo.Commit("kindling/issue-7", map[string]string{"unit/new.go": "package unit\n"}, "add a file")
			f.edit(func(st *githubtest.State) { st.PR.Head.SHA = head })
			f.record(implemented(head, 0))
			key := spread.Key{Measure: spread.UnitShare, Path: "unit", Unit: true}
			if err := f.s.spreadRow().Edit(func(d *window.Document) {
				d.Cursor = "window-end"
				d.Summaries = map[string]window.Summary{d.Cursor: {
					Paths: f.s.config().Architecture,
					Units: []spread.Signal{{Key: key, Count: 90, Denominator: 300, Threshold: 25}},
				}}
			}); err != nil {
				t.Fatal(err)
			}
			o := spreadObserve(t, f)
			c := &o.SpreadHead.Candidates[0]
			if largeExcerpts {
				c.Edit.Before, c.Edit.After = strings.Repeat("x", 6000), strings.Repeat("y", 6000)
				for i := range c.Sites {
					c.Sites[i].Before, c.Sites[i].After = c.Edit.Before, c.Edit.After
				}
				for n := 91; n <= 93; n++ {
					f.add(github.Issue{Number: n, Title: "Repeated edit", Body: "a.go b.go c.go d.go\n" + strings.Repeat("z", 2000)})
				}
			} else {
				c.Paths = append(c.Paths, strings.Repeat("x", spread.MaxEvidenceBytes-300)+".go")
			}
			h.results = []string{mustJSON(archResult{Status: "judged", SpreadAnswers: []roles.SpreadAnswer{answerSpread(*c, "leave")}})}
			if err := runArchReview(f.s, t.Context(), jobOf(o), o, "two/c/low"); err != nil {
				t.Fatal(err)
			}
			if len(h.specs) != 1 || !f.lastAttempt(config.RoleArchitecture).ArchJudgment() {
				t.Fatalf("expected one completed review, got %d", len(h.specs))
			}
			const heading = "\n## Repeated edits and author decisions"
			_, evidence, found := strings.Cut(h.specs[0].Brief, heading)
			if !found || len(heading)+len(evidence) > spread.MaxEvidenceBytes {
				t.Fatalf("rendered spread evidence uses %d bytes", len(heading)+len(evidence))
			}
			if largeExcerpts {
				if !strings.Contains(evidence, "Possible coverage #93:") || !strings.Contains(evidence, "Evidence 4 at") {
					t.Fatal("the brief lost coverage matches or numbered sites")
				}
			} else if !strings.Contains(evidence, unitContextHeading) {
				t.Fatal("the unrendered membership list crowded out the unit note")
			}
		})
	}
}

const unitContextHeading = "\n## Units gaining code files\n"
