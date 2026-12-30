package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

func windowFixture(t *testing.T, h *scriptedReviewer) *fixture {
	t.Helper()
	f := newFiling(t)
	f.fakeDelivery(h)
	f.configure(func(c *config.Config) {
		c.Slots = 1
		// These controller fixtures exercise hot-file crossings with
		// scripted answers. Use documentation paths to isolate those
		// crossings from the independent code-unit measures.
		c.Architecture = config.Architecture{Docs: []string{"**/*.go"}}
		c.Spread.DocsP90 = c.Spread.CodeP90
		c.Spread.Window, c.Spread.Stride = 4, 1
		c.Spread.HotPercent = 50
		c.Spread.TogetherCount, c.Spread.TestCount = 4, 4
		c.Roles = map[string]config.RoleSpec{config.RoleArchitecture: {Profiles: []string{"two/c/low"}}}
		c.Models = map[string]config.Model{"two/c": {ID: "review", Family: "independent"}}
	})
	return f
}

func (f *fixture) windowStep(path string, i int) string {
	return f.repo.Commit("main", map[string]string{path: fmt.Sprintf("var a = %d\n", i)}, "window change")
}

func (f *fixture) windowDoc() spreadDocument {
	f.t.Helper()
	doc, err := f.s.spreadRow().Load()
	if err != nil {
		f.t.Fatal(err)
	}
	return doc
}

func (f *fixture) windowPass() {
	f.t.Helper()
	if err := f.s.reconcileSpreadWindow(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) reserveSpread() {
	f.t.Helper()
	if err := f.s.windowController().reserve(context.Background(), f.windowDoc()); err != nil {
		f.t.Fatal(err)
	}
}

func windowAnswer(key spread.Key, decision string) roles.SpreadAnswer {
	a := answerSpread(spread.Candidate{ID: windowKey(key)}, decision)
	if decision == "issue" {
		a.Correction = &roles.SpreadCorrection{Title: "Centralize the resolver", Kind: "task", Change: "Move the resolver selection to its callers' shared boundary.", Acceptance: "Both affected callers use the same resolver.", Planning: "plan"}
	}
	return a
}

func hotKey(path string) spread.Key { return spread.Key{Measure: spread.Hot, Path: path} }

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
			"unit share", 50,
			[]string{"unit/a.go", "unit/b.go", "unit/c.go", "unit/d.go", "unit/e.go"},
			[]spread.Measure{spread.UnitShare, spread.Hot, spread.Hot, spread.Hot, spread.Hot},
			1,
		},
		{
			"gain set", 75,
			[]string{"unit/a.go", "unit/b.go", "unit/c.go"},
			[]spread.Measure{spread.UnitShare, spread.GainSet},
			0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := windowFixture(t, &scriptedReviewer{})
			f.configure(func(c *config.Config) {
				c.Architecture = config.Architecture{Code: []string{"**/*.go"}}
				c.Spread.HotPercent = tc.hotPercent
			})
			f.windowStep("unclassified", 1)
			f.windowStep("unclassified", 2)
			text := ""
			for i := range 2 {
				files := map[string]string{}
				text += fmt.Sprintf("addition %d\n", i)
				for _, path := range tc.paths {
					files[path] = path + "\n" + text
				}
				f.repo.Commit("main", files, "extend the unit")
			}
			f.reserveSpread()
			doc := f.windowDoc()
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
			if _, evidence, err := f.s.windowController().brief(ctx, doc); err != nil || len(evidence) != len(tc.want) {
				t.Fatalf("brief evidence %+v, error %v", evidence, err)
			}
		})
	}
}

// Reject recording scope measurements only for keys selected for judgment.
func TestWindowScopeRowsSurviveWithoutAReview(t *testing.T) {
	h := &scriptedReviewer{}
	f := windowFixture(t, h)
	f.configure(func(c *config.Config) {
		c.Architecture = config.Architecture{Code: []string{"**/*.go"}}
		c.Spread.HotPercent = 75
	})
	f.windowStep("unclassified", 1)
	f.windowStep("unclassified", 2)
	for _, content := range []string{"base\n", "base\naddition\n"} {
		f.repo.Commit("main", map[string]string{
			"unit/a.go": "a\n" + content, "unit/b.go": "b\n" + content, "unit/c.go": "c\n" + content,
		}, "grow the unit")
	}
	f.reserveSpread()
	doc := f.windowDoc()
	var answers []roles.SpreadAnswer
	for _, signal := range doc.Pending.Selected {
		answers = append(answers, windowAnswer(signal.Key, "leave"))
	}
	h.results = []string{mustJSON(windowResult{Status: "done", SpreadAnswers: answers})}
	f.windowPass()
	end := f.windowStep("unclassified", 3)
	f.reserveSpread()
	f.reopenStore()
	status := f.s.snapshot().Spread
	if status.End != end || status.Review != "no findings" || len(status.Measurements) != 2 {
		t.Fatalf("scope status depended on a review: %+v", status)
	}
	for _, measure := range []spread.Measure{spread.UnitShare, spread.GainSet} {
		if !slices.ContainsFunc(status.Measurements, func(row SpreadMeasurement) bool {
			return row.Signal.Key.Measure == measure && row.Support == 2 && row.Cost.Support.Dollars.Total == 2
		}) {
			t.Fatalf("missing persisted %s support and coverage: %+v", measure, status.Measurements)
		}
	}
}

// Reject a separate call per candidate, a call below the floor, forgetting
// a judged level between windows, or ignoring open recorded coverage.
func TestWindowCrossingsAndRestart(t *testing.T) {
	h := &scriptedReviewer{}
	f := windowFixture(t, h)
	f.windowStep("unclassified", 1)
	f.windowStep("unclassified", 2)
	f.windowStep("a.go", 3)
	f.windowStep("b.go", 4)
	f.windowPass()
	if len(h.specs) != 0 || f.windowDoc().Cursor == "" {
		t.Fatalf("below threshold: %d calls, %+v", len(h.specs), f.windowDoc())
	}
	// Both keys cross together after the window slides.
	f.repo.Commit("main", map[string]string{"a.go": "var a = 5\n", "b.go": "var b = 5\n"}, "both crossing")
	f.reserveSpread()
	p := f.windowDoc().Pending
	if p == nil || len(p.Selected) != 2 {
		t.Fatalf("expected both hot crossings, got %+v", p)
	}
	h.results = append(h.results, mustJSON(windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{windowAnswer(hotKey("a.go"), "leave"), windowAnswer(hotKey("b.go"), "leave")}}))
	f.reopenStore()
	f.windowPass()
	if len(h.specs) != 1 || h.specs[0].Web || !strings.Contains(h.specs[0].Instructions, "window of first-parent changes") {
		t.Fatalf("window specs %+v", h.specs)
	}
	f.windowPass()
	if len(h.specs) != 1 {
		t.Fatal("rejudged unchanged end")
	}
	f.windowStep("a.go", 6)
	h.results = append(h.results, mustJSON(windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{windowAnswer(hotKey("a.go"), "leave")}}))
	f.windowPass()
	if len(h.specs) != 2 || f.windowDoc().Dispositions[windowKey(hotKey("a.go"))].Judged.Count != 3 {
		t.Fatal("higher level did not cross")
	}
}

// Reject missing settings decoding as zero or replacing the saved settings
// wholesale with defaults or the current configuration.
func TestWindowPendingAcrossSettingsUpgrade(t *testing.T) {
	h := &scriptedReviewer{}
	f := windowFixture(t, h)
	f.windowStep("unclassified", 1)
	f.windowStep("unclassified", 2)
	for i := range 2 {
		f.repo.Commit("main", map[string]string{"a.go": fmt.Sprintf("var a = %d\n", i), "b.go": fmt.Sprintf("var b = %d\n", i)}, "both crossing")
	}
	f.reserveSpread()
	doc := f.windowDoc()
	if doc.Pending == nil || len(doc.Pending.Selected) != 2 {
		t.Fatalf("expected both hot crossings, got %+v", doc.Pending)
	}
	want := doc.Settings
	want.RevisitPercent = 200
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(marshal(t, doc)), &raw); err != nil {
		t.Fatal(err)
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(raw["Settings"], &settings); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"DecisionFiles", "GainCount", "UnitPercent", "UnitGrowth", "GroupCount", "GroupOverlapPercent"} {
		delete(settings, key)
	}
	settings["RevisitPercent"] = json.RawMessage(marshal(t, want.RevisitPercent))
	raw["Settings"] = json.RawMessage(marshal(t, settings))
	if _, err := f.database().Exec("UPDATE spread_review SET document = ? WHERE id = 1", marshal(t, raw)); err != nil {
		t.Fatal(err)
	}

	h.results = append(h.results, mustJSON(windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{windowAnswer(hotKey("a.go"), "leave"), windowAnswer(hotKey("b.go"), "leave")}}))
	f.reopenStore()
	f.windowPass()
	if len(h.specs) != 1 {
		t.Fatalf("window launched %d specs, want 1", len(h.specs))
	}
	doc = f.windowDoc()
	if summary := doc.Summaries[doc.Cursor]; doc.Pending != nil || summary.Attempt == nil || summary.Attempt.Outcome != ledger.OutcomeStructured {
		t.Fatalf("upgraded window did not complete: pending %+v, attempt %+v", doc.Pending, summary.Attempt)
	}
	if doc.Settings != want {
		t.Fatalf("upgraded settings = %+v, want %+v", doc.Settings, want)
	}
}

// Reject applying issue spend admission to the window job, or treating a
// zero cap as unlimited or exempting ordinary issue grants from admission.
func TestWindowRunsAtZeroOrdinarySpendCap(t *testing.T) {
	h := &scriptedReviewer{}
	f := windowFixture(t, h)
	f.s.config().Limits.SpendCap.Ordinary = 0
	f.s.config().Limits.RescopeAt.Ordinary = 0
	f.windowStep("unclassified", 1)
	f.windowStep("unclassified", 2)
	for i := range 2 {
		f.repo.Commit("main", map[string]string{"a.go": fmt.Sprintf("var a = %d\n", i), "b.go": fmt.Sprintf("var b = %d\n", i)}, "both crossing")
	}
	f.reserveSpread()
	if p := f.windowDoc().Pending; p == nil || len(p.Selected) != 2 {
		t.Fatalf("expected both hot crossings, got %+v", p)
	}
	h.results = append(h.results, mustJSON(windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{windowAnswer(hotKey("a.go"), "leave"), windowAnswer(hotKey("b.go"), "leave")}}))
	f.windowPass()
	if len(h.specs) != 1 {
		t.Fatalf("window launched %d specs, want 1", len(h.specs))
	}
	doc := f.windowDoc()
	if doc.Pending != nil {
		t.Fatalf("window did not settle: %+v", doc.Pending)
	}
	for _, path := range []string{"a.go", "b.go"} {
		d := doc.Dispositions[windowKey(hotKey(path))]
		if d.Judged.Count != 2 || d.RetryAfter != 0 {
			t.Fatalf("%s disposition = %+v, want a successful judgment at count 2", path, d)
		}
	}
	if err := (issueLaunches{store: f.s.store, n: 7}).Grant(ledger.Attempt{Started: time.Now(), Role: config.RoleChecker}, f.s.config().Limits, false); !errors.Is(err, jobs.ErrSpendCap) {
		t.Fatalf("ordinary issue grant at zero cap = %v, want %v", err, jobs.ErrSpendCap)
	}
}

// Reject persisting only selected keys, losing the deferred key's age across
// a reopen, or dropping the deferred count from the summary or review brief.
func TestWindowDeferredOverflowAcrossReopen(t *testing.T) {
	h := &scriptedReviewer{}
	f := windowFixture(t, h)
	f.configure(func(c *config.Config) { c.Spread.Stride = 2 })
	f.windowStep("unclassified", 1)
	f.windowStep("unclassified", 2)
	paths := []string{"a.go", "b.go", "c.go", "d.go", "e.go", "f.go"}
	for i := range 2 {
		files := map[string]string{}
		for _, path := range paths {
			files[path] = fmt.Sprintf("var a = %d\n", i)
		}
		f.repo.Commit("main", files, "initial crossings")
	}
	f.reserveSpread()
	doc := f.windowDoc()
	if doc.Pending == nil || len(doc.Pending.Selected) != 5 {
		t.Fatalf("expected five initial crossings, got %+v", doc.Pending)
	}
	var answers []roles.SpreadAnswer
	for i, path := range paths[:5] {
		key := hotKey(path)
		if got := doc.Pending.Selected[i].Key; got != key {
			t.Fatalf("initial selection %d = %+v, want %+v", i, got, key)
		}
		answers = append(answers, windowAnswer(key, "leave"))
	}
	deferredKey := windowKey(hotKey("f.go"))
	first := doc.Dispositions[deferredKey].EligibleSince
	if doc.Summaries[doc.Cursor].Deferred != 1 || first == 0 || first != doc.Sequence {
		t.Fatalf("initial overflow: deferred %d, eligible since %d, sequence %d", doc.Summaries[doc.Cursor].Deferred, first, doc.Sequence)
	}
	h.results = append(h.results, mustJSON(windowResult{Status: "done", SpreadAnswers: answers}))
	f.reopenStore()
	f.windowPass()
	if len(h.specs) != 1 || !strings.Contains(h.specs[0].Brief, "1 deferred candidates") {
		t.Fatalf("first window specs: %+v", h.specs)
	}
	doc = f.windowDoc()
	if summary := doc.Summaries[doc.Cursor]; doc.Pending != nil || summary.Attempt == nil || summary.Attempt.Outcome != ledger.OutcomeStructured {
		t.Fatalf("first judgment did not complete: %+v", doc)
	}
	if got := doc.Dispositions[deferredKey].EligibleSince; got != first {
		t.Fatalf("deferred age after reopen = %d, want %d", got, first)
	}

	// The newcomers have the same share as f.go and sort before it by path.
	// The five judged keys remain below their revisit level.
	for i := range 2 {
		files := map[string]string{}
		for _, path := range []string{"0.go", "1.go", "2.go", "3.go", "4.go"} {
			files[path] = fmt.Sprintf("var a = %d\n", i)
		}
		f.repo.Commit("main", files, "new crossings")
	}
	f.reopenStore()
	f.reserveSpread()
	doc = f.windowDoc()
	if doc.Pending == nil || len(doc.Pending.Selected) != 5 {
		t.Fatalf("expected five next crossings, got %+v", doc.Pending)
	}
	answers = nil
	for i, path := range []string{"f.go", "0.go", "1.go", "2.go", "3.go"} {
		key := hotKey(path)
		if got := doc.Pending.Selected[i].Key; got != key {
			t.Fatalf("next selection %d = %+v, want %+v", i, got, key)
		}
		answers = append(answers, windowAnswer(key, "leave"))
	}
	if got := doc.Summaries[doc.Cursor].Deferred; got != 1 {
		t.Fatalf("next deferred count = %d, want 1", got)
	}
	h.results = append(h.results, mustJSON(windowResult{Status: "done", SpreadAnswers: answers}))
	f.windowPass()
	if len(h.specs) != 2 || !strings.Contains(h.specs[1].Brief, "1 deferred candidates") {
		t.Fatalf("second window specs: %+v", h.specs)
	}
	doc = f.windowDoc()
	if summary := doc.Summaries[doc.Cursor]; doc.Pending != nil || summary.Attempt == nil || summary.Attempt.Outcome != ledger.OutcomeStructured {
		t.Fatalf("second judgment did not complete: %+v", doc)
	}
}

// Reject replaying either a validated result or the create after its response
// is lost, including across an actual store reopen.
func TestWindowRecoveryLostCreate(t *testing.T) {
	h := &scriptedReviewer{}
	f := windowFixture(t, h)
	for i := range 2 {
		f.windowStep("unclassified", i)
	}
	for i := range 2 {
		f.windowStep("a.go", i)
	}
	f.reserveSpread()
	p := f.windowDoc().Pending
	if p == nil || len(p.Selected) != 1 {
		t.Fatalf("pending: %+v", p)
	}
	h.results = []string{mustJSON(windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{windowAnswer(hotKey("a.go"), "issue")}})}
	f.edit(func(st *ghState) { st.FailAt, st.Lost = 1, true })
	if err := f.s.reconcileSpreadWindow(context.Background()); err == nil {
		t.Fatal("expected lost create response")
	}
	if p := f.windowDoc().Pending; p == nil || !p.Validated {
		t.Fatalf("no validated checkpoint: %+v", p)
	}
	f.reopenStore()
	f.windowPass()
	doc := f.windowDoc()
	if len(h.specs) != 1 || len(f.created()) != 1 || doc.Pending != nil || doc.Dispositions[windowKey(hotKey("a.go"))].Issue == 0 {
		t.Fatalf("recovery: calls %d, issues %d, doc %+v", len(h.specs), len(f.created()), doc)
	}
	f.windowStep("a.go", 5)
	f.windowPass()
	if len(h.specs) != 1 {
		t.Fatal("covered key rejudged")
	}
	var zero int
	if err := f.database().QueryRow("SELECT count(*) FROM issues WHERE number <= 0").Scan(&zero); err != nil || zero != 0 {
		t.Fatalf("repository persisted as issue: %d, %v", zero, err)
	}
}

// Reject losing a completed result on shutdown, recovering a truncated stream
// with a valid result but no end event, or relaunching after a slot interruption.
func TestWindowStartedRecovery(t *testing.T) {
	for _, tc := range []struct {
		name      string
		completed bool
	}{
		{name: "interrupted without end"},
		{name: "shutdown after end", completed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := mustJSON(windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{windowAnswer(hotKey("a.go"), "leave")}})
			h := &scriptedReviewer{results: []string{result}, scripts: []string{holdChild}}
			if tc.completed {
				h.reported = []int{0}
			} else {
				h.unfinished = []int{0}
			}
			f := windowFixture(t, h)
			model := config.Model{ID: "review", Family: "independent", Price: agent.Price{Input: 1e6}}
			f.s.config().Models["two/c"] = model
			for i := range 4 {
				f.windowStep("a.go", i)
			}
			f.reserveSpread()

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			var turnErr error
			go func() {
				defer close(done)
				turnErr = f.s.reconcileSpreadWindow(ctx)
			}()
			defer func() {
				cancel()
				<-done
			}()
			waitSwitchMarker(t, f.s.ws.IssueWorktree(windowJob), "ready")
			wantErr, wantOutcome, wantRaw := sched.ErrSlotInterrupted, ledger.OutcomeFailed, "null"
			if tc.completed {
				cancel()
				wantErr, wantOutcome, wantRaw = context.Canceled, ledger.OutcomeStructured, result
			} else {
				interruptForP0(t, f.s, 8)
			}
			<-done
			if !errors.Is(turnErr, wantErr) {
				t.Fatalf("turn error = %v, want %v", turnErr, wantErr)
			}
			p := f.windowDoc().Pending
			if p == nil || p.Attempt == nil || string(p.Raw) != wantRaw {
				t.Fatalf("checkpoint = %+v, want an attempt and raw result %q", p, wantRaw)
			}
			f.reopenStore()
			f.windowPass()
			got := f.windowDoc()
			if got.Pending != nil || len(h.specs) != 1 {
				t.Fatalf("recovery %+v, specs %d", got, len(h.specs))
			}
			wantTokens := agent.Usage{Model: model.ID, Input: 3}
			wantUsage := []ledger.ModelUsage{{Tokens: wantTokens, Price: model.Price}}
			a := got.Summaries[got.Cursor].Attempt
			if a == nil || a.Outcome != wantOutcome || a.Session != "s1" || a.Cost != 3 || a.CostIncomplete != !tc.completed ||
				!slices.Equal(a.Usage, wantUsage) || !slices.Equal(a.SessionUsage, []agent.Usage{wantTokens}) {
				t.Fatalf("recovered attempt = %+v, want %s in s1 with usage %+v and cost 3", a, wantOutcome, wantUsage)
			}
			if !tc.completed && got.Dispositions[windowKey(hotKey("a.go"))].RetryAfter != got.Sequence+4 {
				t.Fatalf("failure retry: %+v", got)
			}
			var rows int
			if err := f.database().QueryRow("SELECT count(*) FROM issues WHERE number <= 0").Scan(&rows); err != nil || rows != 0 {
				t.Fatalf("the launch was kept as an issue's: %d, %v", rows, err)
			}
			f.windowStep("a.go", 5)
			f.windowPass()
			if len(h.specs) != 1 {
				t.Fatal("immediate re-review")
			}
		})
	}
}

// Reject raw failure details in a disposition or brief, byte-based truncation,
// and reasons that retain newlines or bare mentions.
func TestWindowFailureReasonBounded(t *testing.T) {
	f := windowFixture(t, &scriptedReviewer{})
	for i := range 4 {
		f.windowStep("a.go", i)
	}
	f.reserveSpread()
	ctx := context.Background()
	_, ev, err := f.s.windowController().brief(ctx, f.windowDoc())
	if err != nil {
		t.Fatal(err)
	}
	a := windowAnswer(hotKey("a.go"), "leave")
	candidate := "@someone\n" + strings.Repeat("界", 500)
	a.Candidates[0].Candidate = candidate
	if err := f.s.spreadRow().Edit(func(d *spreadDocument) {
		d.Pending.Evidence = ev
		d.Pending.Attempt = &ledger.Attempt{Role: config.RoleArchitecture, Head: d.Cursor}
		d.Pending.Raw = json.RawMessage(mustJSON(windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{a}}))
	}); err != nil {
		t.Fatal(err)
	}
	f.windowPass()
	doc := f.windowDoc()
	key := windowKey(hotKey("a.go"))
	reason := doc.Dispositions[key].Reason
	if utf8.RuneCountInString(reason) != field.LineCap || !utf8.ValidString(reason) ||
		strings.ContainsAny(reason, "\r\n") || strings.Contains(reason, "@someone") ||
		!strings.Contains(reason, "@\u200bsomeone 界") || !strings.HasSuffix(reason, "…") {
		t.Fatalf("failure reason is not a bounded, neutralised line: %q", reason)
	}
	if windowReason(reason) != reason {
		t.Fatalf("stored reason changes when rendered again: %q", reason)
	}
	if rec := doc.Summaries[doc.Cursor].Attempt; rec == nil || !rec.Refused || !strings.Contains(rec.Detail, candidate) {
		t.Fatalf("missing original refusal detail: %+v", rec)
	}

	// After a full window of fresh changes, the next brief can read a reason
	// persisted by an older version of Kindling.
	for i := range 4 {
		f.windowStep("a.go", i+4)
		if i < 3 {
			f.windowPass()
		}
	}
	f.reserveSpread()
	raw := "old @someone\n" + strings.Repeat("界", 500)
	if err := f.s.spreadRow().Edit(func(d *spreadDocument) {
		k := d.Dispositions[key]
		k.Reason = raw
		d.Dispositions[key] = k
	}); err != nil {
		t.Fatal(err)
	}
	brief, _, err := f.s.windowController().brief(ctx, f.windowDoc())
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(brief, "Previous: ")
	previous, next, _ := strings.Cut(rest, "\n")
	if !found || !strings.HasSuffix(previous, "Reason:"+windowReason(raw)+"}") || !strings.HasPrefix(next, "Evidence 1:") ||
		strings.Contains(brief, raw) || strings.Contains(previous, "@someone") {
		t.Fatalf("brief did not show a single bounded previous reason: %q", previous)
	}
}

// A match closed between validation and binding cannot become coverage.
func TestWindowClosedMatch(t *testing.T) {
	h := &scriptedReviewer{}
	f := windowFixture(t, h)
	for i := range 4 {
		f.windowStep("a.go", i)
	}
	f.reserveSpread()
	f.add(github.Issue{Number: 90, Title: "Consolidate the resolver", State: "closed"})
	a := windowAnswer(hotKey("a.go"), "issue")
	a.Correction = nil
	a.CoveredBy = new(90)
	doc := f.windowDoc()
	if err := f.s.windowController().checkpoint(ledger.Attempt{Role: config.RoleArchitecture}, []roles.SpreadAnswer{a}, nil); err != nil {
		t.Fatal(err)
	}
	f.windowPass()
	got := f.windowDoc()
	disposition := got.Dispositions[windowKey(hotKey("a.go"))]
	if len(f.created()) != 0 || len(got.Summaries[doc.Cursor].Unfiled) != 1 || disposition.Issue != 0 || disposition.Next != (spread.Level{}) {
		t.Fatalf("closed match: %+v", got)
	}
}

// A repository-source intake match is checkpointed before its duplicate
// comment. Losing the comment response cannot create a second issue.
func TestWindowIntakeMatchRecovery(t *testing.T) {
	f := newFiling(t)
	d := issue.Draft{Key: "spread-correction", Kind: issue.DraftTask, Title: "Centralize shared resolver selection", Body: "The resolver choice belongs at the shared boundary.\n\n**Done when:** Both callers use the same shared resolver."}
	f.add(github.Issue{Number: 90, Title: d.Title, Body: d.Body})
	f.edit(func(st *ghState) { st.FailAt, st.Lost = 1, true })
	ctx := context.Background()
	if _, err := f.s.fileDrafts(ctx, 0, 0, note, []issue.Draft{d}); err == nil {
		t.Fatal("expected loss of duplicate comment response")
	}
	f.reopenStore()
	stood, err := f.s.fileDrafts(ctx, 0, 0, note, []issue.Draft{d})
	if err != nil || len(stood) != 1 || stood[0].Issue.Number != 90 || len(f.created()) != 0 {
		t.Fatalf("recovered intake match = %+v, error %v, created %d", stood, err, len(f.created()))
	}
	if len(f.commentsOn(90, "repository review draft")) != 1 || f.windowDoc().Filed[d.Key] != 90 {
		t.Fatal("duplicate display or binding was lost")
	}
}

func TestWindowFirstParentEnds(t *testing.T) {
	settings := spread.Defaults()
	settings.Window, settings.Stride = 3, 2
	history := []string{"g", "f", "e", "d", "c", "b", "a"}
	doc := spreadDocument{Cursor: "c"}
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

// A malformed judgment is repaired once. A filing cap records the valid
// answer as unfiled and spends its level, without restarting the review.
func TestWindowRepairAndFilingCap(t *testing.T) {
	h := &scriptedReviewer{}
	f := windowFixture(t, h)
	f.configure(func(c *config.Config) { c.Limits.FiledDrafts = 0 })
	for i := range 4 {
		f.windowStep("a.go", i)
	}
	h.results = []string{
		mustJSON(windowResult{Status: "done"}),
		mustJSON(windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{windowAnswer(hotKey("a.go"), "issue")}}),
	}
	f.windowPass()
	doc := f.windowDoc()
	summary := doc.Summaries[doc.Cursor]
	if len(h.specs) != 2 || h.specs[1].Resume != "s1" || len(summary.Unfiled) != 1 || len(f.created()) != 0 {
		t.Fatalf("repair or refusal: specs %d, summary %+v, created %d", len(h.specs), summary, len(f.created()))
	}
	f.windowStep("a.go", 5)
	f.windowPass()
	if len(h.specs) != 2 || doc.Dispositions[windowKey(hotKey("a.go"))].Issue != 0 {
		t.Fatal("unfiled answer became coverage or retried immediately")
	}
}

// Missing pinned history leaves the reservation untouched and spends no turn.
func TestWindowMissingHistory(t *testing.T) {
	h := &scriptedReviewer{}
	f := windowFixture(t, h)
	f.windowStep("a.go", 1)
	f.windowPass()
	if f.windowDoc().Cursor != "" || len(h.specs) != 0 {
		t.Fatal("short history advanced cursor")
	}
	for i := range 3 {
		f.windowStep("a.go", i+2)
	}
	f.reserveSpread()
	if err := f.s.spreadRow().Edit(func(d *spreadDocument) { d.Pending.End = "missing" }); err != nil {
		t.Fatal(err)
	}
	if err := f.s.reconcileSpreadWindow(context.Background()); err == nil {
		t.Fatal("missing history accepted")
	}
	if p := f.windowDoc().Pending; p == nil || p.Attempt != nil || len(h.specs) != 0 {
		t.Fatalf("missing history spent a crossing: %+v", p)
	}
}

// Reject trusting a shallow mirror with enough visible commits to fill a
// window, and reporting its refusal without the shared history error.
func TestWindowShallowHistory(t *testing.T) {
	ctx := context.Background()
	h := &scriptedReviewer{}
	f := windowFixture(t, h)
	for i := range 6 {
		f.windowStep("a.go", i)
	}
	ws := f.s.ws
	if err := ws.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	mirror := ws.Mirror()
	// Four changes and their base are visible at depth five.
	if _, err := ws.Git(ctx, mirror, nil, "fetch", "--depth=5", "origin"); err != nil {
		t.Fatal(err)
	}
	shallow, err := ws.Git(ctx, mirror, nil, "rev-parse", "--is-shallow-repository")
	if err != nil || shallow != "true" {
		t.Fatalf("shallow mirror setup = %q, %v, want true", shallow, err)
	}
	if err := f.s.reconcileSpreadWindow(ctx); !errors.Is(err, gitdiff.ErrIncompleteHistory) {
		t.Fatalf("reconcileSpreadWindow = %v, want %v", err, gitdiff.ErrIncompleteHistory)
	}
	if doc := f.windowDoc(); doc.Cursor != "" || doc.Pending != nil || len(h.specs) != 0 {
		t.Fatalf("shallow history reserved work: cursor %q, pending %+v, specs %d", doc.Cursor, doc.Pending, len(h.specs))
	}
}

// Reject losing the failure count across a restart, or clearing the reservation
// without recording the failed judgment and its retry level.
func TestWindowUndispatchedEndIsSpent(t *testing.T) {
	h := &scriptedReviewer{}
	f := windowFixture(t, h)
	for i := range 4 {
		f.windowStep("a.go", i)
	}
	f.reserveSpread()
	const missing = "missing"
	// Simulate a reserved end no longer present in the mirror, keeping the
	// reservation, cursor and summary identified by the same end.
	if err := f.s.spreadRow().Edit(func(d *spreadDocument) {
		d.Summaries[missing] = d.Summaries[d.Cursor]
		delete(d.Summaries, d.Cursor)
		d.Cursor, d.Pending.End = missing, missing
	}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < windowDispatchLimit; i++ {
		err := f.s.reconcileSpreadWindow(context.Background())
		if err == nil {
			t.Fatal("missing history accepted before limit")
		}
		f.reopenStore()
		if p := f.windowDoc().Pending; p == nil || p.Attempt != nil || p.Undispatched != i || p.UndispatchedErr != err.Error() || len(h.specs) != 0 {
			t.Fatalf("failure %d: pending %+v, specs %d", i, p, len(h.specs))
		}
	}
	// A cancelled pass at the limit must leave the crossing available.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.s.reconcileSpreadWindow(ctx); err == nil {
		t.Fatal("cancelled pass accepted")
	}
	if p := f.windowDoc().Pending; p == nil || p.Attempt != nil || p.Undispatched != windowDispatchLimit-1 {
		t.Fatalf("cancellation spent a crossing: %+v", p)
	}
	f.windowPass()
	doc := f.windowDoc()
	a := doc.Summaries[missing].Attempt
	if doc.Pending != nil || a == nil || a.Outcome != ledger.OutcomeFailed || a.Head != missing || !strings.Contains(a.Detail, "not dispatched") || a.Profile != "two/c/low" || len(h.specs) != 0 {
		t.Fatalf("missing unjudged summary: pending %+v, attempt %+v, specs %d", doc.Pending, a, len(h.specs))
	}
	if got := doc.Dispositions[windowKey(hotKey("a.go"))].RetryAfter; got != doc.Sequence+doc.Settings.Window {
		t.Fatalf("retry after %d, want %d", got, doc.Sequence+doc.Settings.Window)
	}
	// The missing cursor is a history gap. The path's failure stays with its
	// unresolved name, so the later end judges the path afresh.
	end := f.windowStep("b.go", 5)
	h.results = []string{hotAnswers(map[string]string{"a.go": "leave"})}
	f.windowPass()
	if doc := f.windowDoc(); doc.Cursor != end || doc.Sequence <= doc.Summaries[missing].Sequence || len(h.specs) != 1 || !doc.Summaries[end].Gap {
		t.Fatalf("later end did not evaluate: %+v, specs %d", doc, len(h.specs))
	}
}

// A pinned broken shell remains undispatchable even when the current default
// branch has a usable shell. Reject leaving checkout failures uncounted.
func TestWindowUndispatchedShellIsSpent(t *testing.T) {
	h := &scriptedReviewer{}
	f := windowFixture(t, h)
	for i := range 3 {
		f.windowStep("a.go", i)
	}
	end := f.repo.Commit("main", map[string]string{"a.go": "var a = 3\n", "broken-shell": ""}, "broken window shell")
	f.reserveSpread()
	f.repo.Run(f.repo.Origin, "rm", "broken-shell")
	next := f.repo.Commit("main", nil, "repair shell")
	for i := 1; i < windowDispatchLimit; i++ {
		err := f.s.reconcileSpreadWindow(context.Background())
		if err == nil || !strings.Contains(err.Error(), "window shell:") {
			t.Fatalf("expected pinned shell report, got %v", err)
		}
		if p := f.windowDoc().Pending; p == nil || p.Attempt != nil || p.Undispatched != i || len(h.specs) != 0 {
			t.Fatalf("shell failure %d: pending %+v, specs %d", i, p, len(h.specs))
		}
	}
	f.windowPass()
	doc := f.windowDoc()
	a := doc.Summaries[end].Attempt
	if doc.Pending != nil || a == nil || a.Outcome != ledger.OutcomeFailed || !strings.Contains(a.Detail, "window review not dispatched: window shell:") || len(h.specs) != 0 {
		t.Fatalf("shell failure not settled: pending %+v, attempt %+v, specs %d", doc.Pending, a, len(h.specs))
	}
	f.windowPass()
	if doc := f.windowDoc(); doc.Cursor != next || len(h.specs) != 0 {
		t.Fatalf("window did not resume at repaired shell: %+v, specs %d", doc, len(h.specs))
	}
}

func TestWindowDoesNotBlockReadyMerge(t *testing.T) {
	for _, state := range []string{"failed", "busy", "missing history"} {
		t.Run(state, func(t *testing.T) {
			h := &scriptedReviewer{results: []string{"{}"}, scripts: []string{"sleep 60"}}
			f := windowFixture(t, h)
			for i := range 4 {
				f.windowStep("a.go", i)
			}
			f.reserveSpread()
			f.approvedPR(write(t, "change.md"))
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			switch state {
			case "missing history":
				if err := f.s.spreadRow().Edit(func(d *spreadDocument) { d.Pending.End = "missing" }); err != nil {
					t.Fatal(err)
				}
				if err := f.s.reconcileSpreadWindow(ctx); err == nil {
					t.Fatal("missing history accepted")
				}
			case "busy":
				f.s.startSpreadWindow(ctx)
				eventually(t, "window attempt started", func() bool {
					p := f.windowDoc().Pending
					return p != nil && p.Attempt != nil
				})
				// A window turn has a profile even though it has no issue job.
				st := f.s.snapshot()
				if len(st.SlotRows) != 1 || st.SlotRows[0].State != "held" {
					t.Fatalf("window slot rows = %+v", st.SlotRows)
				}
				j := st.SlotRows[0].Job
				if j == nil || j.Number != 0 || j.Kind != "window-review" || j.Role != config.RoleArchitecture ||
					j.Profile != "two/c/low" || j.Activity != config.RoleArchitecture+" (two/c/low)" {
					t.Fatalf("window job = %+v", j)
				}
			default:
				if err := f.s.spreadRow().Edit(func(d *spreadDocument) { d.Pending.Attempt = &ledger.Attempt{Role: config.RoleArchitecture} }); err != nil {
					t.Fatal(err)
				}
				f.windowPass()
			}
			f.must()
			if !merged(f.state()) {
				t.Fatal("window delayed ready merge")
			}
			cancel()
			f.s.jobs.Wait()
		})
	}
}

// Reject briefs that lose the commit, path, or side behind a path ID, and
// validation that counts commit-only, invented, or one-sided citations.
func TestWindowBoundaryCitations(t *testing.T) {
	f := windowFixture(t, &scriptedReviewer{})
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
	f.windowStep("unclassified", 3)
	end := f.windowStep("unclassified", 4)
	if err := f.s.ws.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	cfg := f.s.config()
	ctx := context.Background()
	w, err := f.s.measurePinnedHistory(ctx, end, cfg.Spread, cfg.Architecture)
	if err != nil {
		t.Fatal(err)
	}
	coupled := spread.Key{Measure: spread.CoupledUnits, Path: "unit", Companion: "zunit", Unit: true}
	gain := (spread.Key{Measure: spread.GainSet}).WithMembers([]spread.Name{
		{Path: "unit/a.go", Revision: end}, {Path: "unit/b.go", Revision: end}, {Path: "zunit/z.go", Revision: end},
	})
	for _, key := range []spread.Key{coupled, gain} {
		t.Run(string(key.Measure), func(t *testing.T) {
			p := &windowReview{End: end, Selected: []spread.Signal{w.Observation(key)}}
			brief, evidence, err := f.s.windowController().brief(ctx, spreadDocument{Settings: cfg.Spread, Paths: cfg.Architecture, Pending: p})
			if err != nil {
				t.Fatal(err)
			}
			excerpts, err := w.Evidence(f.s.historyGit(ctx), p.Selected)
			if err != nil {
				t.Fatal(err)
			}
			if len(evidence) != 1 {
				t.Fatalf("got %d citation values for one window candidate", len(evidence))
			}
			want := excerpts[0].Citations()
			got := evidence[0]
			if got.ID != windowKey(key) || got.Measure != key.Measure {
				t.Fatalf("window citation ID and measure: got %q %q, want %q %q", got.ID, got.Measure, windowKey(key), key.Measure)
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
			if err := json.Unmarshal([]byte(mustJSON(evidence)), &saved); err != nil {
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
						Title: "Design a route registration interface", Kind: "design",
						Change:     "Design one route owner while preserving the caller-specific handlers.",
						Acceptance: "Before, new routes require matching edits in both files. After, the design shows one registration and preserves distinct handlers.",
					}
				}
				raw := json.RawMessage(mustJSON(windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{a}}))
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
