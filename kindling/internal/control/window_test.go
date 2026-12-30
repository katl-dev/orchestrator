package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/window"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"

	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/control/spend"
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

func (f *fixture) windowDoc() window.Document {
	f.t.Helper()
	doc, err := f.s.spreadRow().Load()
	if err != nil {
		f.t.Fatal(err)
	}
	return doc
}

func (f *fixture) windowPass() {
	f.t.Helper()
	if err := f.s.windowController().Reconcile(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) reserveSpread() {
	f.t.Helper()
	if err := f.s.windowController().Reserve(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

// windowResult is the answer a window reviewer returns.
type windowResult struct {
	Status        string               `json:"status"`
	SpreadAnswers []roles.SpreadAnswer `json:"spread_answers"`
}

func windowAnswer(key spread.Key, decision string) roles.SpreadAnswer {
	a := jobstest.SpreadAnswer(spread.Candidate{ID: window.ID(key)}, decision)
	if decision == "issue" {
		a.Correction = &roles.SpreadCorrection{Title: "Centralize the resolver", Kind: "task", Change: "Move the resolver selection to its callers' shared boundary.", Acceptance: "Both affected callers use the same resolver.", Planning: "plan"}
	}
	return a
}

func hotKey(path string) spread.Key { return spread.Key{Measure: spread.Hot, Path: path} }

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

	h.results = append(h.results, jobstest.JSON(windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{windowAnswer(hotKey("a.go"), "leave"), windowAnswer(hotKey("b.go"), "leave")}}))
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
	h.results = append(h.results, jobstest.JSON(windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{windowAnswer(hotKey("a.go"), "leave"), windowAnswer(hotKey("b.go"), "leave")}}))
	f.windowPass()
	if len(h.specs) != 1 {
		t.Fatalf("window launched %d specs, want 1", len(h.specs))
	}
	doc := f.windowDoc()
	if doc.Pending != nil {
		t.Fatalf("window did not settle: %+v", doc.Pending)
	}
	for _, path := range []string{"a.go", "b.go"} {
		d := doc.Dispositions[window.ID(hotKey(path))]
		if d.Judged.Count != 2 || d.RetryAfter != 0 {
			t.Fatalf("%s disposition = %+v, want a successful judgment at count 2", path, d)
		}
	}
	if err := spend.For(f.s.store, 7).Grant(ledger.Attempt{Started: time.Now(), Role: config.RoleChecker}, f.s.config().Limits, false); !errors.Is(err, jobs.ErrSpendCap) {
		t.Fatalf("ordinary issue grant at zero cap = %v, want %v", err, jobs.ErrSpendCap)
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
	h.results = []string{jobstest.JSON(windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{windowAnswer(hotKey("a.go"), "issue")}})}
	f.edit(func(st *githubtest.State) { st.FailAt, st.Lost = 1, true })
	if err := f.s.windowController().Reconcile(context.Background()); err == nil {
		t.Fatal("expected lost create response")
	}
	if p := f.windowDoc().Pending; p == nil || !p.Validated {
		t.Fatalf("no validated checkpoint: %+v", p)
	}
	f.reopenStore()
	f.windowPass()
	doc := f.windowDoc()
	if len(h.specs) != 1 || len(f.created()) != 1 || doc.Pending != nil || doc.Dispositions[window.ID(hotKey("a.go"))].Issue == 0 {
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
			result := jobstest.JSON(windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{windowAnswer(hotKey("a.go"), "leave")}})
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
				turnErr = f.s.windowController().Reconcile(ctx)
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
			if !tc.completed && got.Dispositions[window.ID(hotKey("a.go"))].RetryAfter != got.Sequence+4 {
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

// A repository-source intake match is checkpointed before its duplicate
// comment. Losing the comment response cannot create a second issue.
func TestWindowIntakeMatchRecovery(t *testing.T) {
	f := newFiling(t)
	d := issue.Draft{Key: "spread-correction", Kind: issue.DraftTask, Title: "Centralize shared resolver selection", Body: "The resolver choice belongs at the shared boundary.\n\n**Done when:** Both callers use the same shared resolver."}
	f.add(github.Issue{Number: 90, Title: d.Title, Body: d.Body})
	f.edit(func(st *githubtest.State) { st.FailAt, st.Lost = 1, true })
	ctx := context.Background()
	if _, err := f.s.filer.File(ctx, 0, 0, note, []issue.Draft{d}); err == nil {
		t.Fatal("expected loss of duplicate comment response")
	}
	f.reopenStore()
	stood, err := f.s.filer.File(ctx, 0, 0, note, []issue.Draft{d})
	if err != nil || len(stood) != 1 || stood[0].Issue.Number != 90 || len(f.created()) != 0 {
		t.Fatalf("recovered intake match = %+v, error %v, created %d", stood, err, len(f.created()))
	}
	if len(f.commentsOn(90, "repository review draft")) != 1 || f.windowDoc().Filed[d.Key] != 90 {
		t.Fatal("duplicate display or binding was lost")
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
		jobstest.JSON(windowResult{Status: "done"}),
		jobstest.JSON(windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{windowAnswer(hotKey("a.go"), "issue")}}),
	}
	f.windowPass()
	doc := f.windowDoc()
	summary := doc.Summaries[doc.Cursor]
	if len(h.specs) != 2 || h.specs[1].Resume != "s1" || len(summary.Unfiled) != 1 || len(f.created()) != 0 {
		t.Fatalf("repair or refusal: specs %d, summary %+v, created %d", len(h.specs), summary, len(f.created()))
	}
	f.windowStep("a.go", 5)
	f.windowPass()
	if len(h.specs) != 2 || doc.Dispositions[window.ID(hotKey("a.go"))].Issue != 0 {
		t.Fatal("unfiled answer became coverage or retried immediately")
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
				if err := f.s.spreadRow().Edit(func(d *window.Document) { d.Pending.End = "missing" }); err != nil {
					t.Fatal(err)
				}
				if err := f.s.windowController().Reconcile(ctx); err == nil {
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
				if err := f.s.spreadRow().Edit(func(d *window.Document) { d.Pending.Attempt = &ledger.Attempt{Role: config.RoleArchitecture} }); err != nil {
					t.Fatal(err)
				}
				f.windowPass()
			}
			f.must()
			if !githubtest.MergeRequested(f.state()) {
				t.Fatal("window delayed ready merge")
			}
			cancel()
			f.s.inflight.Wait()
		})
	}
}
