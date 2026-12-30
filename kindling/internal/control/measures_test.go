package control

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

// A resumed fix spends rounds and can pass its first check without starting
// a new session. Non-implementer turns contribute only their spend.
func TestMeasureMergedWork(t *testing.T) {
	got := measure(map[int]ledger.Ledger{7: {Attempts: []ledger.Attempt{
		doneRow(config.RoleImplementer, withCost(3), func(a *ledger.Attempt) { a.Rounds = 2 }),
		doneRow(config.RoleImplementer, withCost(1), func(a *ledger.Attempt) {
			a.Rounds = 1
			a.Resumed = true
		}),
		reviewRow(config.RoleReviewer, ledger.OutcomeApprove, "", withCost(2)),
	}}})
	want := Measures{Merged: 1, Cost: 6, ReachedCheck: 2, PassedFirst: 1, Rounds: 3, FreshStarts: 1}
	if got != want {
		t.Errorf("measures = %+v, want %+v", got, want)
	}
}

// Reject a walk through branch commits, counting a pure rename as edits, text-only counts,
// omission of zeroes, symmetric coupling, and allowing large changes into
// either side of the directional fraction.
func TestSpreadHistoryWindow(t *testing.T) {
	f := newFixture(t)
	r := f.repo
	r.Commit("main", map[string]string{
		"config.go": "a\n", "manual.md": "a\n", "example.toml": "a\n",
		"case_test.go": "case A\n", "old.txt": "rename me\n",
	}, "setup")
	r.Commit("squash", map[string]string{"config.go": "b\n", "manual.md": "b\n"}, "part one")
	r.Commit("squash", map[string]string{"example.toml": "b\n", "case_test.go": "case B\n"}, "part two")
	r.Run(r.Origin, "merge", "--squash", "squash")
	r.Run(r.Origin, "commit", "-qm", "squash")
	squash := r.Run(r.Origin, "rev-parse", "HEAD")
	r.Commit("branch", map[string]string{"config.go": "c\n"}, "part one")
	r.Commit("branch", map[string]string{"manual.md": "c\n", "example.toml": "c\n"}, "part two")
	r.Run(r.Origin, "merge", "--no-ff", "-qm", "branch merge", "branch")
	merge := r.Run(r.Origin, "rev-parse", "HEAD")
	r.Commit("main", map[string]string{"manual.md": "d\n"}, "manual alone")
	r.Run(r.Origin, "mv", "old.txt", "new.txt")
	if err := os.WriteFile(filepath.Join(r.Origin, "binary"), []byte{0, 1, 2}, 0o644); err != nil {
		t.Fatal(err)
	}
	r.Run(r.Origin, "add", "-A")
	r.Run(r.Origin, "commit", "-qm", "rename and binary")
	r.Commit("main", map[string]string{"case_test.go": "case C\n"}, "replace test")
	r.Commit("main", map[string]string{"case_test.go": "case C\ncase D\n"}, "add test")
	r.Commit("main", map[string]string{
		"config.go": "d\n", "a": "a", "b": "b", "c": "c", "d": "d",
	}, "large change without companion")
	r.Commit("main", map[string]string{
		"config.go": "e\n", "manual.md": "e\n", "example.toml": "e\n",
		"a": "aa", "b": "bb", "c": "cc",
	}, "large change with companion")
	r.Run(r.Origin, "commit", "--allow-empty", "-qm", "empty step")
	end := r.Commit("main", map[string]string{"manual.md": "f\n"}, "manual alone again")
	r.Fetch()

	settings := spread.Defaults()
	settings.Window, settings.Stride = 10, 1
	settings.PairFiles, settings.TogetherCount, settings.TestCount = 4, 2, 2
	settings.TotalP90, settings.CodeP90, settings.TestsP90, settings.DocsP90 = 5, 1, 1, 1
	f.s.config().Spread = settings
	f.s.config().Architecture = config.Architecture{
		Code: []string{"**/*.go"}, Tests: []string{"**/*_test.go"}, Docs: []string{"**/*.md"},
	}
	f.edit(func(st *githubtest.State) {
		p := github.PR{Number: 70, State: "closed", MergedAt: new("2026-12-01T00:00:00Z"), MergeCommitSHA: squash}
		p.Head.Ref, p.Base.Ref = issue.BranchName(7), "main"
		st.OtherPRs = []github.PR{p}
	})
	git := func(args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return r.WS.GitOutput(ctx, r.WS.Mirror(), "", nil, args...)
	}
	w, err := f.s.measureHistory(context.Background(), end)
	if err != nil {
		t.Fatal(err)
	}
	changes := w.Changes
	if changes[0].Commit != squash || changes[0].PR != 70 || changes[1].Commit != merge || changes[9].Commit != end {
		t.Fatalf("wrong first-parent steps: %+v", changes)
	}
	renamed := changes[3].Paths
	if !slices.Equal(renamed, []spread.ChangedPath{{Path: "binary", Class: spread.Other}, {Path: "new.txt", Class: spread.Other}, {Path: "old.txt", Class: spread.Other}}) {
		t.Fatalf("rename and binary paths = %+v", renamed)
	}
	for class, want := range map[spread.Class]spread.Distribution{
		spread.Total:       {Counts: []int{4, 3, 1, 1, 1, 1, 5, 6, 0, 1}, Median: 1, P90: 5},
		spread.Code:        {Counts: []int{1, 1, 0, 0, 0, 0, 1, 1, 0, 0}, Median: 0, P90: 1},
		spread.Tests:       {Counts: []int{1, 0, 0, 0, 1, 1, 0, 0, 0, 0}, Median: 0, P90: 1},
		spread.Docs:        {Counts: []int{1, 1, 1, 0, 0, 0, 0, 1, 0, 1}, Median: 0, P90: 1},
		spread.Other:       {Counts: []int{1, 1, 0, 1, 0, 0, 4, 4, 0, 0}, Median: 0, P90: 4},
		spread.Maintenance: {Counts: []int{1, 0, 0, 0, 1, 0, 0, 0, 0, 0}, Median: 0, P90: 1},
	} {
		got := w.Files[class]
		if !slices.Equal(got.Counts, want.Counts) || got.Median != want.Median || got.P90 != want.P90 {
			t.Errorf("%s distribution = %+v, want %+v", class, got, want)
		}
	}
	find := func(key spread.Key) *spread.Signal {
		for _, s := range w.Signals {
			if s.Key == key {
				return &s
			}
		}
		return nil
	}
	pair := find(spread.Key{Measure: spread.Together, Path: "config.go", Companion: "manual.md"})
	if pair == nil || pair.Count != 2 || pair.Denominator != 2 || !slices.Equal(pair.Support, []int{0, 1}) {
		t.Fatalf("directional pair = %+v", pair)
	}
	if find(spread.Key{Measure: spread.Together, Path: "manual.md", Companion: "config.go"}) != nil {
		t.Fatal("frequent manual incorrectly implies config change")
	}
	reverse := w.Observation(spread.Key{Measure: spread.Together, Path: "manual.md", Companion: "config.go"})
	if reverse.Count != 2 || reverse.Denominator != 4 || reverse.Qualifies() {
		t.Fatalf("below-floor reverse pair = %+v", reverse)
	}
	if companions := w.Companions()["config.go"]; len(companions) != 2 ||
		companions[0].Key.Companion != "example.toml" || companions[1].Key.Companion != "manual.md" {
		t.Fatalf("directional companions = %+v", companions)
	}
	hot := find(spread.Key{Measure: spread.Hot, Path: "manual.md"})
	if hot == nil || hot.Count != 5 || hot.Denominator != 10 {
		t.Fatalf("hot path = %+v", hot)
	}
	maint := find(spread.Key{Measure: spread.TestMaintenance, Path: "case_test.go"})
	if maint == nil || !slices.Equal(maint.Support, []int{0, 4}) {
		t.Fatalf("test maintenance = %+v", maint)
	}
	wide := find(spread.Key{Measure: spread.Wide, Class: spread.Total})
	if wide == nil || !slices.Equal(wide.Support, []int{6, 7}) {
		t.Fatalf("wide support = %+v", wide)
	}
	evidence, err := w.Evidence(git, []spread.Signal{*pair, *maint, *wide})
	if err != nil || len(evidence) != 3 || evidence[0].Changes[0].Commit != merge ||
		len(evidence[0].Changes[0].Paths) != 2 || evidence[0].Changes[0].Paths[0].Path != "config.go" {
		t.Fatalf("evidence = %+v, %v", evidence, err)
	}
}

// Reject process-local cost totals, attributing an older merge's attempts
// again, letting a foreign or deleted head repository claim an issue's costs
// or merge boundary, dropping its PR number, admitting a decision account for
// another revision, treating zero-priced usage as missing, or treating unpriced
// work as zero.
func TestSpreadMergeCostsFromStore(t *testing.T) {
	dir := t.TempDir()
	st := store.New(dir)
	if _, _, err := st.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	day := func(n int) time.Time { return time.Date(2026, 12, n, 0, 0, 0, 0, time.UTC) }
	row := func(n int, role string, dollars float64) ledger.Attempt {
		return ledger.Attempt{Role: role, Started: day(n), Outcome: ledger.OutcomeDone, Cost: dollars}
	}
	old := row(1, config.RoleImplementer, 10)
	old.Rounds = 3
	author := row(3, config.RoleImplementer, 3)
	author.Rounds, author.FixRounds = 4, new(2)
	failed := row(4, config.RoleReviewer, 2)
	failed.Outcome = ledger.OutcomeFailed
	// A persisted failure of preparation precedes the model launch. Counting
	// it would add an attempt and make the known cost and rounds unknown.
	prepare := row(3, config.RoleImplementer, 0)
	prepare.Started = day(3).Add(-time.Hour)
	prepare.Outcome, prepare.Detail = ledger.OutcomeFailed, "prepare failed: dependency unavailable"
	prepare.Resumed = true
	unknown := row(6, config.RoleImplementer, 0)
	unknown.Rounds = 2
	unknown.Outcome, unknown.Detail = ledger.OutcomeFailed, "prepare failed: model error"
	later := row(8, config.RoleImplementer, 99)
	zero := row(3, config.RoleImplementer, 0)
	zero.FixRounds = new(0)
	zero.Usage = []ledger.ModelUsage{{Tokens: agent.Usage{Model: "m", Input: 100}}}
	if err := st.Edit(7, func(d *issue.Document) {
		d.Ledger.Attempts = []ledger.Attempt{old, prepare, author, failed, unknown, later, row(3, ledger.RoleKindling, 0)}
	}); err != nil {
		t.Fatal(err)
	}
	checked := []spread.CheckedDecision{{Decision: "Choose a route", Sites: []spread.CheckedSite{
		{DecisionSite: roles.DecisionSite{Path: "route.go", Line: 5}, Digest: "checked"},
	}}}
	if err := st.Edit(7, func(d *issue.Document) {
		d.SpreadMerges = map[int]issue.SpreadMerge{
			11: {Revision: "second", Decisions: checked},
			13: {Revision: "stale", Decisions: checked},
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Edit(8, func(d *issue.Document) {
		d.Ledger.Attempts = []ledger.Attempt{zero}
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = store.New(dir)
	t.Cleanup(func() { _ = st.Close() })
	if _, _, err := st.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Open("o/r"); err != nil {
		t.Fatal(err)
	}
	pr := func(number, closes, date int, sha string) github.PR {
		p := github.PR{Number: number, MergedAt: new(day(date).Format(time.RFC3339)), MergeCommitSHA: sha}
		p.Head.Ref, p.Base.Ref = issue.BranchName(closes), "main"
		p.Head.Repo = new(struct {
			FullName string `json:"full_name"`
		}{FullName: "o/r"})
		return p
	}
	fork := pr(14, 7, 4, "fork")
	fork.Head.Repo.FullName = "x/r"
	deleted := pr(15, 7, 4, "deleted")
	deleted.Head.Repo = nil
	changes := []spread.Change{{Commit: "second"}, {Commit: "direct"}, {Commit: "third"}, {Commit: "zero"}, {Commit: "fork"}, {Commit: "deleted"}}
	prs := []github.PR{pr(13, 7, 7, "third"), pr(10, 7, 2, "first"), fork, deleted, pr(11, 7, 5, "second"), pr(12, 8, 5, "zero")}
	if err := attributeHistory(changes, prs, "main", "o/r", st); err != nil {
		t.Fatal(err)
	}
	second := changes[0].Cost
	if changes[0].PR != 11 || second.Dollars == nil || *second.Dollars != 5 || second.Attempts == nil || *second.Attempts != 2 ||
		second.FixRounds == nil || *second.FixRounds != 2 {
		t.Fatalf("second merge attribution = %+v", changes[0])
	}
	if changes[1].Cost.Dollars != nil || changes[1].Cost.Attempts != nil {
		t.Fatalf("direct commit priced: %+v", changes[1])
	}
	third := changes[2].Cost
	if third.Dollars != nil || third.Attempts == nil || *third.Attempts != 1 || third.FixRounds != nil || third.InexactAttempts != 1 {
		t.Fatalf("unknown spend or legacy rounds treated as observed: %+v", third)
	}
	if len(changes[0].Decisions) != 1 || len(changes[0].Decisions[0].Sites) != 1 ||
		changes[0].Decisions[0].Sites[0] != checked[0].Sites[0] || len(changes[2].Decisions) != 0 {
		t.Fatalf("merge decision accounts = %+v and %+v", changes[0].Decisions, changes[2].Decisions)
	}
	if changes[3].Cost.Dollars == nil || *changes[3].Cost.Dollars != 0 {
		t.Fatalf("known zero lost: %+v", changes[3])
	}
	for i, pr := range []github.PR{fork, deleted} {
		change := changes[i+4]
		if change.PR != pr.Number || change.Cost != (spread.Cost{}) {
			t.Errorf("foreign merge attribution = %+v, want PR %d and zero cost", change, pr.Number)
		}
	}
	w := spread.Window{Changes: changes}
	c := w.CompareCost(spread.Signal{Support: []int{0, 3}})
	if c.Support.Dollars.Value == nil || *c.Support.Dollars.Value != 2.5 || c.Support.Dollars.Known != 2 ||
		c.Rest.Dollars.Value != nil || c.Rest.Dollars.Total != 4 || c.Rest.InexactAttempts != 1 {
		t.Fatalf("cost comparison = %+v", c)
	}
}

// Reject double attribution, empty windows for both tied PRs, and tie-breaking
// based on the order of the input slices. A start exactly at the shared merge
// time belongs to the following merge.
func TestSpreadEqualTimeMergesChargeOnce(t *testing.T) {
	st := store.New(t.TempDir())
	if _, _, err := st.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	day := func(n int) time.Time { return time.Date(2026, 12, n, 0, 0, 0, 0, time.UTC) }
	row := func(n int, role string, dollars float64) ledger.Attempt {
		return ledger.Attempt{Role: role, Started: day(n), Outcome: ledger.OutcomeDone, Cost: dollars}
	}
	if err := st.Edit(7, func(d *issue.Document) {
		d.Ledger.Attempts = []ledger.Attempt{
			row(1, config.RoleImplementer, 1),
			row(2, config.RoleImplementer, 2),
			row(3, config.RoleReviewer, 4),
			row(4, config.RoleImplementer, 8),
		}
	}); err != nil {
		t.Fatal(err)
	}
	pr := func(number, closes, date int, sha string) github.PR {
		p := github.PR{Number: number, MergedAt: new(day(date).Format(time.RFC3339)), MergeCommitSHA: sha}
		p.Head.Ref, p.Base.Ref = issue.BranchName(closes), "main"
		githubtest.DefaultPRHeadRepo(&p)
		return p
	}
	for _, order := range []string{"ascending", "descending"} {
		t.Run(order, func(t *testing.T) {
			prs := []github.PR{pr(20, 7, 4, "first"), pr(21, 7, 4, "second"), pr(22, 7, 5, "next")}
			changes := []spread.Change{{Commit: "first"}, {Commit: "second"}, {Commit: "next"}}
			if order == "descending" {
				slices.Reverse(prs)
				slices.Reverse(changes)
			}
			if err := attributeHistory(changes, prs, "main", "o/r", st); err != nil {
				t.Fatal(err)
			}
			total := 0
			for _, change := range changes {
				cost := change.Cost
				if cost.Attempts != nil {
					total += *cost.Attempts
				}
				switch change.PR {
				case 20:
					if cost.Attempts == nil || *cost.Attempts != 3 || cost.Dollars == nil || *cost.Dollars != 7 {
						t.Errorf("PR 20 attribution = %+v, want 3 attempts and 7 dollars", cost)
					}
				case 21:
					if cost.Attempts != nil || cost.Dollars != nil {
						t.Errorf("PR 21 attribution = %+v, want none", cost)
					}
				case 22:
					if cost.Attempts == nil || *cost.Attempts != 1 || cost.Dollars == nil || *cost.Dollars != 8 {
						t.Errorf("PR 22 attribution = %+v, want 1 attempt and 8 dollars", cost)
					}
				default:
					t.Errorf("unexpected PR for change: %+v", change)
				}
			}
			if total != 4 {
				t.Errorf("total attempts = %d, want 4", total)
			}
		})
	}
}

// Partial observations retain their recorded spend, but cannot represent the
// entire cost of the change. The applied fallback price remains an estimate.
func TestSpreadCostCoverage(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	row := ledger.Attempt{Role: config.RoleImplementer, Started: start, Outcome: ledger.OutcomeDone, Rounds: 1}
	attempt.AddRun(&row, attempt.Result{
		Cost:  4,
		Usage: []ledger.ModelUsage{{Tokens: agent.Usage{Model: "other", Input: 100}, FallbackModel: "profile"}},
	})
	c := mergeCost(ledger.Ledger{Attempts: []ledger.Attempt{row}}, func(time.Time) bool { return true })
	if c.Dollars == nil || *c.Dollars != 4 || c.InexactAttempts != 1 || c.FixRounds == nil || *c.FixRounds != 0 {
		t.Fatalf("fallback-priced observation = %+v", c)
	}
	attempt.AddRun(&row, attempt.Result{Cost: 2, Usage: []ledger.ModelUsage{{Tokens: agent.Usage{Model: "other", Input: 50}}}, CostIncomplete: true})
	c = mergeCost(ledger.Ledger{Attempts: []ledger.Attempt{row}}, func(time.Time) bool { return true })
	if c.Dollars != nil || c.RecordedDollars != 6 || c.InexactAttempts != 1 {
		t.Fatalf("partial observation = %+v", c)
	}
}

// Reject treating spend without completeness evidence as exact, losing the
// uncertainty on a ledger rewrite, or treating a known interruption as complete.
func TestSpreadLegacyCostCoverage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		raw   string
		known bool
	}{
		{
			name: "unverified",
			raw: `{"role":"implementer","outcome":"done","rounds":1,"cost":4,
				"started":"2026-12-01T00:00:00Z","usage":[{"tokens":{"model":"m","input":100}}]}`,
			known: true,
		},
		{
			name: "switch interrupted",
			raw: `{"role":"implementer","outcome":"done","rounds":1,"cost":4,
				"started":"2026-12-01T00:00:00Z","usage":[{"tokens":{"model":"m","input":100}}],
				"switch_interrupted":true}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := func(a ledger.Attempt) {
				t.Helper()
				c := mergeCost(ledger.Ledger{Attempts: []ledger.Attempt{a}}, func(time.Time) bool { return true })
				if c.RecordedDollars != 4 || c.InexactAttempts != 1 {
					t.Fatalf("legacy spend = %+v", c)
				}
				if tc.known {
					if c.Dollars == nil || *c.Dollars != 4 {
						t.Fatalf("legacy recorded cost = %+v", c)
					}
				} else if c.Dollars != nil {
					t.Fatalf("legacy interrupted cost = %g, want unknown", *c.Dollars)
				}
			}
			var a ledger.Attempt
			if err := json.Unmarshal([]byte(tc.raw), &a); err != nil {
				t.Fatal(err)
			}
			check(a)
			data, err := json.Marshal(a)
			if err != nil {
				t.Fatal(err)
			}
			var rewritten ledger.Attempt
			if err := json.Unmarshal(data, &rewritten); err != nil {
				t.Fatal(err)
			}
			check(rewritten)
		})
	}
}

// Reject omitting explicit completeness evidence for a new, complete attempt.
func TestSpreadCompleteCostCoverageAfterRewrite(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	a := ledger.Attempt{Role: config.RoleImplementer, Started: start, Outcome: ledger.OutcomeDone, Rounds: 1}
	attempt.AddRun(&a, attempt.Result{Cost: 4, Usage: []ledger.ModelUsage{{Tokens: agent.Usage{Model: "m", Input: 100}}}})
	data, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	var rewritten ledger.Attempt
	if err := json.Unmarshal(data, &rewritten); err != nil {
		t.Fatal(err)
	}
	c := mergeCost(ledger.Ledger{Attempts: []ledger.Attempt{rewritten}}, func(time.Time) bool { return true })
	if c.Dollars == nil || *c.Dollars != 4 || c.RecordedDollars != 4 || c.InexactAttempts != 0 {
		t.Fatalf("complete observation = %+v", c)
	}
}
