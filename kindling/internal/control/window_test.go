package control

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/control/spend"
	"github.com/katl-dev/orchestrator/kindling/internal/control/window"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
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
	if err := spend.For(f.s.store, 7).Grant(ledger.Attempt{Started: time.Now(), Role: config.RoleChecker}, f.s.config().Limits, jobs.GrantFacts{}); !errors.Is(err, jobs.ErrSpendCap) {
		t.Fatalf("ordinary issue grant at zero cap = %v, want %v", err, jobs.ErrSpendCap)
	}
}

// Reject losing a completed result on shutdown, accepting a truncated stream
// with no end event, or relaunching after shutdown with no recorded result.
func TestWindowStartedRecovery(t *testing.T) {
	for _, tc := range []struct {
		name      string
		completed bool
	}{
		{name: "shutdown without end"},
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
			wantOutcome, wantRaw := ledger.OutcomeFailed, ""
			if tc.completed {
				wantOutcome, wantRaw = ledger.OutcomeStructured, result
			}
			cancel()
			<-done
			if !errors.Is(turnErr, context.Canceled) {
				t.Fatalf("turn error = %v, want context canceled", turnErr)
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
			if !tc.completed {
				if a.Refused || a.Detail != "window review started and left no recorded result" {
					t.Fatalf("no-result recovery was not recorded: %+v", a)
				}
				if retry := got.Dispositions[window.ID(hotKey("a.go"))].RetryAfter; retry != got.Sequence+4 {
					t.Fatalf("failure retry = %d, want %d", retry, got.Sequence+4)
				}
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

// Reject reporting the interruption correctly while failing the reserved key,
// or recovering a repair as a completed judgment or a continuation of its session.
func TestWindowRelaunchesAfterP0Interruption(t *testing.T) {
	for _, tc := range []struct {
		name        string
		interruptAt int
		wantBefore  float64
		wantTotal   float64
	}{
		{name: "first turn", interruptAt: 0, wantBefore: 3, wantTotal: 8},
		{name: "repair turn", interruptAt: 1, wantBefore: 5, wantTotal: 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := hotKey("a.go")
			result := jobstest.JSON(windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{windowAnswer(key, "leave")}})
			h := &scriptedReviewer{
				results:    []string{"", result},
				scripts:    make([]string, tc.interruptAt+1),
				unfinished: []int{tc.interruptAt},
			}
			if tc.interruptAt == 1 {
				h.results = []string{"{}", "", result}
			}
			h.scripts[tc.interruptAt] = holdChild
			f := windowFixture(t, h)
			f.s.config().Models["two/c"] = config.Model{ID: "review", Family: "independent", Price: agent.Price{Input: 1e6}}
			for i := range 4 {
				f.windowStep(key.Path, i)
			}
			f.reserveSpread()
			before := f.windowDoc()
			id := window.ID(key)

			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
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
			interruptForP0(t, f.s, 8)
			<-done
			if !errors.Is(turnErr, sched.ErrSlotInterrupted) {
				t.Fatalf("turn error = %v, want %v", turnErr, sched.ErrSlotInterrupted)
			}
			f.reopenStore()
			doc := f.windowDoc()
			p := doc.Pending
			if p == nil || p.End != before.Cursor || p.Attempt != nil || len(p.Raw) != 0 || p.Interruptions != 1 || p.Interrupted == nil {
				t.Fatalf("interruption did not leave the same review pending: %+v", p)
			}
			if got, want := doc.Dispositions[id].Disposition, before.Dispositions[id].Disposition; got != want {
				t.Fatalf("interruption changed disposition from %+v to %+v", want, got)
			}
			if a := p.Interrupted; a.Cost != tc.wantBefore || !a.CostIncomplete || !strings.Contains(a.Detail, sched.ErrSlotInterrupted.Error()) {
				t.Fatalf("interrupted attempt = %+v, want its cause and cost %g", a, tc.wantBefore)
			}

			f.s.rankBy(map[int]backlog.Key{8: {Number: 8, Priority: backlog.P1}})
			if err := f.s.windowController().Reconcile(ctx); err != nil {
				t.Fatal(err)
			}
			doc = f.windowDoc()
			summary := doc.Summaries[before.Cursor]
			if doc.Pending != nil || doc.Cursor != before.Cursor || len(summary.Answers) != 1 || summary.Answers[0].Decision != "leave" || doc.Dispositions[id].RetryAfter != 0 {
				t.Fatalf("relaunch did not record leave for the reserved end: %+v", doc)
			}
			launches := tc.interruptAt + 2
			if len(h.specs) != launches || h.specs[launches-1].Resume != "" || tc.interruptAt == 1 && h.specs[1].Resume != "s1" {
				t.Fatalf("expected %d launches with a fresh final turn, got %+v", launches, h.specs)
			}
			a := summary.Attempt
			if a == nil || a.Outcome != ledger.OutcomeStructured || !a.Started.Equal(p.Interrupted.Started) ||
				a.Cost != tc.wantTotal || !a.CostIncomplete || len(a.Turns) != launches || len(a.Usage) != 1 || a.Usage[0].Tokens.Input != int64(tc.wantTotal) {
				t.Fatalf("settled attempt = %+v, want all %d turns and total cost %g", a, launches, tc.wantTotal)
			}
		})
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
