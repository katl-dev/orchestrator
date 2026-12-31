package window

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

func TestWindowFirstParentEnds(t *testing.T) {
	settings := spread.Defaults()
	settings.Window, settings.Stride = 3, 2
	history := []string{"g", "f", "e", "d", "c", "b", "a"}
	doc := Document{Cursor: "c"}
	if end, steps, gap := nextWindowEnd(history, doc, settings); end != "e" || steps != 2 || gap {
		t.Fatalf("end %s %d %t", end, steps, gap)
	}
	doc.Cursor = "lost"
	if end, _, gap := nextWindowEnd(history, doc, settings); end != "g" || !gap {
		t.Fatalf("gap %s %t", end, gap)
	}
	doc.Cursor = "b"
	settings.Window = 5
	if end, steps, gap := nextWindowEnd(history, doc, settings); end != "f" || steps != 4 || gap {
		t.Fatalf("larger window end %s %d %t", end, steps, gap)
	}
}

// Reject briefs that lose the commit, path, or side behind a path ID, and
// validation that counts commit-only, invented, or one-sided citations.
func TestWindowBoundaryCitations(t *testing.T) {
	f := newFixture(t)
	f.configure(func(c *config.Config) {
		c.Architecture = config.Architecture{Code: []string{"**/*.go"}}
		c.Spread.HotPercent = 75
		c.Spread.TogetherCount = 2
	})
	files := func(text string) map[string]string {
		return map[string]string{"unit/a.go": "dispatch " + text + "\n", "unit/b.go": "register " + text + "\n", "zunit/z.go": "select " + text + "\n"}
	}
	first := f.repo.Commit("main", files("first"), "add a choice")
	secondChanges := files("first")
	for path, content := range files("second") {
		secondChanges[path] += content
	}
	second := f.repo.Commit("main", secondChanges, "add another choice")
	f.step("unclassified", 3)
	end := f.step("unclassified", 4)
	cfg := f.cfg
	ctx := context.Background()
	w, err := f.controller().measureHistory(ctx, end, cfg.Spread, cfg.Architecture)
	if err != nil {
		t.Fatal(err)
	}
	coupled := spread.Key{Measure: spread.CoupledUnits, Path: "unit", Companion: "zunit", Unit: true}
	gain := (spread.Key{Measure: spread.GainSet}).WithMembers([]spread.Name{
		{Path: "unit/a.go", Revision: end},
		{Path: "unit/b.go", Revision: end},
		{Path: "zunit/z.go", Revision: end},
	})
	for _, key := range []spread.Key{coupled, gain} {
		t.Run(string(key.Measure), func(t *testing.T) {
			p := &Review{End: end, Selected: []spread.Signal{w.Observation(key)}}
			brief, evidence, err := f.controller().brief(ctx, Document{Settings: cfg.Spread, Paths: cfg.Architecture, Pending: p})
			if err != nil {
				t.Fatal(err)
			}
			excerpts, err := w.Evidence(f.controller().historyGit(ctx), p.Selected)
			if err != nil {
				t.Fatal(err)
			}
			if len(evidence) != 1 {
				t.Fatalf("got %d citation values for one window candidate", len(evidence))
			}
			want := excerpts[0].Citations()
			got := evidence[0]
			if got.ID != ID(key) || got.Measure != key.Measure {
				t.Fatalf("window citation ID and measure: got %q %q, want %q %q", got.ID, got.Measure, ID(key), key.Measure)
			}
			if !maps.Equal(got.Sites, want.Sites) || !maps.Equal(got.WindowSites, want.WindowSites) {
				t.Fatalf("window citations: got %v %v, want %v %v", got.Sites, got.WindowSites, want.Sites, want.WindowSites)
			}
			if !strings.Contains(brief, `"ID":"1.2"`) ||
				evidence[0].WindowSites["1.1"].Commit != second || evidence[0].WindowSites["2.1"].Commit != first ||
				strings.ContainsRune(brief, '\x00') {
				t.Fatalf("numbered brief or citation context missing: %s, %+v", brief, evidence)
			}
			// The same validation is available after restoring a saved review.
			var saved []spread.Evidence
			if err := json.Unmarshal([]byte(mustJSON(t, evidence)), &saved); err != nil {
				t.Fatal(err)
			}
			p.Evidence = saved
			check := func(decision string, ids []string, want string) []issue.Draft {
				t.Helper()
				a := windowAnswer(key, decision)
				a.Candidates[0].Evidence = ids
				a.Reason = "The same route choice appears in the cited files."
				if decision == "leave" {
					a.Reason = "The first addition alone cannot establish a shared choice."
				} else {
					a.Obligation = "Dispatcher and registrar choose the same route."
					a.NextEdit = "One registration interface removes the separate dispatch entries. The callers still choose distinct handlers."
					a.Cost = "Migrate both callers and pass handlers through the registration boundary."
					a.Correction = &roles.SpreadCorrection{
						Title:      "Design a route registration interface",
						Kind:       "design",
						Change:     "Design one route owner while preserving the caller-specific handlers.",
						Acceptance: "Before, new routes require matching edits in both files. After, the design shows one registration and preserves distinct handlers.",
					}
				}
				raw := json.RawMessage(mustJSON(t, windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{a}}))
				_, drafts, problems := validateWindow(p, raw)
				if want == "" && len(problems) != 0 || want != "" && !strings.Contains(strings.Join(problems, "\n"), want) {
					t.Fatalf("validation for %v = %v, want %q", ids, problems, want)
				}
				return drafts
			}
			check("leave", []string{"1"}, "")
			check("leave", []string{"1.9"}, "unknown or repeated evidence")
			if key.Measure == spread.CoupledUnits {
				check("issue", []string{"1.1", "2.1", "2.3"}, "both sides")
				check("issue", []string{"1.1", "1.2", "2"}, "two distinct changes")
			} else {
				check("issue", []string{"1.1", "2.2"}, "two cited files in each")
			}
			drafts := check("issue", []string{"1.1", "1.2", "2.1", "2.2"}, "")
			if len(drafts) != 1 || drafts[0].Kind != "design" || !strings.Contains(drafts[0].Body, first) ||
				!strings.Contains(drafts[0].Body, second) || !strings.Contains(drafts[0].Body, "unit/a.go") {
				t.Fatalf("draft did not carry the accepted citations: %+v", drafts)
			}
		})
	}
}

// Reject excluding unit or gain-set keys from selection, giving them places of
// their own, or saving their supports with the levels.
func TestWindowScopeSignalsCompete(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name       string
		hotPercent int
		paths      []string
		want       []spread.Measure
		deferred   int
	}{
		{
			"unit share",
			50,
			[]string{"unit/a.go", "unit/b.go", "unit/c.go", "unit/d.go", "unit/e.go"},
			[]spread.Measure{spread.UnitShare, spread.Hot, spread.Hot, spread.Hot, spread.Hot},
			1,
		},
		{
			"gain set",
			75,
			[]string{"unit/a.go", "unit/b.go", "unit/c.go"},
			[]spread.Measure{spread.UnitShare, spread.GainSet},
			0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.configure(func(c *config.Config) {
				c.Architecture = config.Architecture{Code: []string{"**/*.go"}}
				c.Spread.HotPercent = tc.hotPercent
			})
			f.step("unclassified", 1)
			f.step("unclassified", 2)
			text := ""
			for i := range 2 {
				files := map[string]string{}
				text += fmt.Sprintf("addition %d\n", i)
				for _, path := range tc.paths {
					files[path] = path + "\n" + text
				}
				f.repo.Commit("main", files, "extend the unit")
			}
			f.reserve()
			doc := f.doc()
			summary := doc.Summaries[doc.Cursor]
			var got []spread.Measure
			for _, signal := range summary.Selected {
				got = append(got, signal.Key.Measure)
				if signal.Support != nil || signal.Groups != nil {
					t.Errorf("saved support with %+v", signal)
				}
			}
			if !slices.Equal(got, tc.want) || summary.Deferred != tc.deferred {
				t.Fatalf("selected %v with %d deferred, want %v and %d", got, summary.Deferred, tc.want, tc.deferred)
			}
			if len(summary.Units) != 1 || summary.Units[0].Key.Path != "unit" || summary.Units[0].Count != 2 {
				t.Fatalf("unit rows = %+v", summary.Units)
			}
			if _, evidence, err := f.controller().brief(ctx, doc); err != nil || len(evidence) != len(tc.want) {
				t.Fatalf("brief evidence %+v, error %v", evidence, err)
			}
		})
	}
}

// Reject raw failure details in a disposition or brief, byte-based truncation,
// and reasons that retain newlines or bare mentions.
func TestWindowFailureReasonBounded(t *testing.T) {
	f := newFixture(t)
	for i := range 4 {
		f.step("a.go", i)
	}
	f.reserve()
	ctx := context.Background()
	_, ev, err := f.controller().brief(ctx, f.doc())
	if err != nil {
		t.Fatal(err)
	}
	a := windowAnswer(hotKey("a.go"), "leave")
	candidate := "@someone\n" + strings.Repeat("界", 500)
	a.Candidates[0].Candidate = candidate
	if err := f.store.Edit(func(d *Document) {
		d.Pending.Evidence = ev
		d.Pending.Attempt = &ledger.Attempt{Role: config.RoleArchitecture, Head: d.Cursor}
		d.Pending.Raw = json.RawMessage(mustJSON(t, windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{a}}))
	}); err != nil {
		t.Fatal(err)
	}
	f.pass()
	doc := f.doc()
	key := ID(hotKey("a.go"))
	reason := doc.Dispositions[key].Reason
	if utf8.RuneCountInString(reason) != field.LineCap || !utf8.ValidString(reason) ||
		strings.ContainsAny(reason, "\r\n") || strings.Contains(reason, "@someone") ||
		!strings.Contains(reason, "@\u200bsomeone 界") || !strings.HasSuffix(reason, "…") {
		t.Fatalf("failure reason is not a bounded, neutralised line: %q", reason)
	}
	if Reason(reason) != reason {
		t.Fatalf("stored reason changes when rendered again: %q", reason)
	}
	if rec := doc.Summaries[doc.Cursor].Attempt; rec == nil || !rec.Refused || !strings.Contains(rec.Detail, candidate) {
		t.Fatalf("missing original refusal detail: %+v", rec)
	}

	// After a full window of fresh changes, the next brief can read a reason
	// persisted by an older version of Kindling.
	for i := range 4 {
		f.step("a.go", i+4)
		if i < 3 {
			f.pass()
		}
	}
	f.reserve()
	raw := "old @someone\n" + strings.Repeat("界", 500)
	if err := f.store.Edit(func(d *Document) {
		k := d.Dispositions[key]
		k.Reason = raw
		d.Dispositions[key] = k
	}); err != nil {
		t.Fatal(err)
	}
	brief, _, err := f.controller().brief(ctx, f.doc())
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(brief, "Previous: ")
	previous, next, _ := strings.Cut(rest, "\n")
	if !found || !strings.HasSuffix(previous, "Reason:"+Reason(raw)+"}") || !strings.HasPrefix(next, "Evidence 1:") ||
		strings.Contains(brief, raw) || strings.Contains(previous, "@someone") {
		t.Fatalf("brief did not show a single bounded previous reason: %q", previous)
	}
}

// A match closed between validation and binding cannot become coverage.
func TestWindowClosedMatch(t *testing.T) {
	f := newFixture(t)
	for i := range 4 {
		f.step("a.go", i)
	}
	f.reserve()
	f.filing.open = github.Issue{Number: 90, Title: "Consolidate the resolver", State: "closed"}
	f.filing.problem = "#90 is closed"
	a := windowAnswer(hotKey("a.go"), "issue")
	a.Correction = nil
	a.CoveredBy = new(90)
	doc := f.doc()
	if err := f.controller().checkpoint(ledger.Attempt{Role: config.RoleArchitecture}, []roles.SpreadAnswer{a}, nil); err != nil {
		t.Fatal(err)
	}
	f.pass()
	got := f.doc()
	disposition := got.Dispositions[ID(hotKey("a.go"))]
	if f.filing.drafts != 0 || len(got.Summaries[doc.Cursor].Unfiled) != 1 || disposition.Issue != 0 || disposition.Next != (spread.Level{}) {
		t.Fatalf("closed match: %+v", got)
	}
}

// Reject losing a deferred age or a failed crossing, retiring only some of
// the keys holding an ended name, and guessing continuity across a gap.
func TestDocumentAdvance(t *testing.T) {
	pair := spread.Key{Measure: spread.Together, Path: "a", Companion: "s"}
	unit := spread.Key{Measure: spread.UnitShare, Path: "old", Unit: true}
	wide := spread.Key{Measure: spread.Wide, Class: spread.Total}
	doc := Document{Cursor: "1", Sequence: 10, Dispositions: map[string]Tracked{}}
	put := func(key spread.Key, d spread.Disposition) {
		doc.Dispositions[ID(key)] = Tracked{Key: key, Disposition: d}
	}
	deferred := spread.Disposition{EligibleSince: 7}
	failed := spread.Disposition{Judged: spread.Level{Count: 3}, Next: spread.Level{Count: 3}, RetryAfter: 14, Reason: "timeout"}
	put(hotKey("a"), deferred)
	put(unit, failed)
	put(wide, failed)
	put(pair, spread.Disposition{Issue: 4})
	put(hotKey("s"), spread.Disposition{Issue: 5})
	put(hotKey("gone"), spread.Disposition{Issue: 6})
	doc.advance("2", 1, spread.NewTranslation("2", []spread.Change{{
		Commit: "2",
		Parent: "1",
		Structure: spread.Structure{
			Moves:       []spread.Move{{From: "a", To: "b"}},
			Directories: []spread.DirectoryMove{{From: "old", To: "new"}},
			Splits:      []spread.Split{{Source: "s", Destinations: []string{"p"}, Retained: true}},
			Deletions:   []string{"gone"},
		},
	}}))
	moved := unit
	moved.Path = "new"
	for key, want := range map[spread.Key]spread.Disposition{hotKey("b"): deferred, moved: failed, wide: failed} {
		if got := doc.Dispositions[ID(key)]; got.Key != key || got.Disposition != want {
			t.Errorf("%+v = %+v, want %+v", key, got, want)
		}
	}
	if doc.Cursor != "2" || doc.Sequence != 11 || len(doc.Dispositions) != 6 {
		t.Fatalf("document = %+v", doc)
	}
	doc.advance("3", 1, spread.NewTranslation("3", []spread.Change{{
		Commit: "3",
		Parent: "2",
		Structure: spread.Structure{
			Moves: []spread.Move{{From: "p", To: "q"}},
		},
	}}))
	related := func(path string, want ...int) {
		t.Helper()
		if got := doc.relatedIssues(hotKey(path), doc.Cursor); !slices.Equal(got, want) {
			t.Errorf("related to %s = %v, want %v", path, got, want)
		}
	}
	related("q", 4, 5)
	related("s", 4, 5)
	related("b")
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

// Reject offering an ordinarily retired pair's issue merely because the
// other file survived, which could fill every place ahead of an exact match.
func TestWindowRelatedMatchesRequireSplitOrGap(t *testing.T) {
	doc := Document{Cursor: "old", Dispositions: map[string]Tracked{}}
	corpus := map[int]issues.Text{}
	var removed []string
	for i := range 5 {
		path := fmt.Sprintf("deleted%d.go", i)
		key := spread.Key{Measure: spread.Together, Path: "a.go", Companion: path}
		doc.Dispositions[ID(key)] = Tracked{Key: key, Disposition: spread.Disposition{Issue: i + 1}}
		corpus[i+1] = issues.Text{Title: "Unrelated configuration work", Body: path}
		removed = append(removed, path)
	}
	doc.advance("end", 1, spread.NewTranslation("end", []spread.Change{{
		Parent:    "old",
		Commit:    "end",
		Structure: spread.Structure{Deletions: removed},
	}}))
	query := issues.Text{Title: "hot spread", Body: "a.go"}
	corpus[6] = query
	got := spread.CoverageMatches(issues.NewScorer(corpus), corpus, query, doc.relatedIssues(hotKey("a.go"), doc.Cursor), issues.MatchFloor)
	if !slices.Equal(got, []int{6}) {
		t.Fatalf("offered matches = %v, want only the exact match", got)
	}
}

// Reject assuming that the measured window always covers the steps since the
// cursor, which an enlarged window can exceed.
func TestWindowTranslationReadsMissingSteps(t *testing.T) {
	f := newFixture(t)
	cursor := f.step("a.go", 1)
	f.repo.Run(f.repo.Origin, "mv", "a.go", "m.go")
	f.repo.Commit("main", nil, "rename")
	f.step("unclassified", 1)
	end := f.step("unclassified", 2)
	ctx := context.Background()
	names, err := f.controller().translation(ctx, Document{Cursor: cursor}, end, 3, false, f.cfg.Architecture, make([]spread.Change, 1))
	if err != nil {
		t.Fatal(err)
	}
	if key, _ := names.TranslateKey(hotKey("a.go"), cursor); key != hotKey("m.go") {
		t.Fatalf("translated key = %+v", key)
	}
}
