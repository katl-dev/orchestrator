package control

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/window"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

func hotAnswers(decisions map[string]string) string {
	var answers []roles.SpreadAnswer
	for path, decision := range decisions {
		answers = append(answers, windowAnswer(hotKey(path), decision))
	}
	return jobstest.JSON(windowResult{Status: "done", SpreadAnswers: answers})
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
			f.record(decidetest.Implemented(head, 0))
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
			document := jobstest.JSON(f.windowDoc())
			o := spreadObserve(t, f)
			act := deriveUnder(f.s, o, f.s.config().Limits)
			if act.Kind != before.Kind || (act.Kind == decide.ActArchReview) != tc.due {
				t.Fatalf("action = %+v, before the window %+v", act, before)
			}
			if !tc.due {
				return
			}
			h.results = []string{jobstest.JSON(archResult{Status: "judged", SpreadAnswers: []roles.SpreadAnswer{jobstest.SpreadAnswer(o.SpreadHead.Candidates[0], "leave")}})}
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
			if jobstest.JSON(f.windowDoc()) != document {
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
			f.record(decidetest.Implemented(head, 0))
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
			h.results = []string{jobstest.JSON(archResult{Status: "judged", SpreadAnswers: []roles.SpreadAnswer{jobstest.SpreadAnswer(*c, "leave")}})}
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
