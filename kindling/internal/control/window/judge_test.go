package window

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

// Reject recording scope measurements only for keys selected for judgment.
func TestWindowScopeRowsSurviveWithoutAReview(t *testing.T) {
	h := &scripted{}
	f := judged(t, h)
	f.configure(func(c *config.Config) {
		c.Architecture = config.Architecture{Code: []string{"**/*.go"}}
		c.Spread.HotPercent = 75
	})
	f.step("unclassified", 1)
	f.step("unclassified", 2)
	for _, content := range []string{"base\n", "base\naddition\n"} {
		f.repo.Commit("main", map[string]string{
			"unit/a.go": "a\n" + content,
			"unit/b.go": "b\n" + content,
			"unit/c.go": "c\n" + content,
		}, "grow the unit")
	}
	f.reserve()
	doc := f.doc()
	var answers []roles.SpreadAnswer
	for _, signal := range doc.Pending.Selected {
		answers = append(answers, windowAnswer(signal.Key, "leave"))
	}
	h.results = []string{mustJSON(t, windowResult{Status: "done", SpreadAnswers: answers})}
	f.pass()
	end := f.step("unclassified", 3)
	f.reserve()
	status := ReadStatus(f.store)
	if status.End != end || status.Review != "no findings" || len(status.Measurements) != 2 {
		t.Fatalf("scope status depended on a review: %+v", status)
	}
	for _, measure := range []spread.Measure{spread.UnitShare, spread.GainSet} {
		if !slices.ContainsFunc(status.Measurements, func(row Measurement) bool {
			return row.Signal.Key.Measure == measure && row.Support == 2 && row.Cost.Support.Dollars.Total == 2
		}) {
			t.Fatalf("missing persisted %s support and coverage: %+v", measure, status.Measurements)
		}
	}
}

// Reject a separate call per candidate, a call below the floor, forgetting
// a judged level between windows, or ignoring open recorded coverage.
func TestWindowCrossingsAndRestart(t *testing.T) {
	h := &scripted{}
	f := judged(t, h)
	f.step("unclassified", 1)
	f.step("unclassified", 2)
	f.step("a.go", 3)
	f.step("b.go", 4)
	f.pass()
	if len(h.Turns) != 0 || f.doc().Cursor == "" {
		t.Fatalf("below threshold: %d calls, %+v", len(h.Turns), f.doc())
	}
	// Both keys cross together after the window slides.
	f.repo.Commit("main", map[string]string{"a.go": "var a = 5\n", "b.go": "var b = 5\n"}, "both crossing")
	f.reserve()
	p := f.doc().Pending
	if p == nil || len(p.Selected) != 2 {
		t.Fatalf("expected both hot crossings, got %+v", p)
	}
	h.results = append(h.results, mustJSON(t, windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{windowAnswer(hotKey("a.go"), "leave"), windowAnswer(hotKey("b.go"), "leave")}}))
	f.pass()
	if len(h.Turns) != 1 || h.Turns[0].Instructions.Web || !strings.Contains(h.Turns[0].Instructions.Text, "window of first-parent changes") {
		t.Fatalf("window specs %+v", h.Turns)
	}
	f.pass()
	if len(h.Turns) != 1 {
		t.Fatal("rejudged unchanged end")
	}
	f.step("a.go", 6)
	h.results = append(h.results, mustJSON(t, windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{windowAnswer(hotKey("a.go"), "leave")}}))
	f.pass()
	if len(h.Turns) != 2 || f.doc().Dispositions[ID(hotKey("a.go"))].Judged.Count != 3 {
		t.Fatal("higher level did not cross")
	}
}

// Reject persisting only selected keys, losing the deferred key's age across
// a reopen, or dropping the deferred count from the summary or review brief.
func TestWindowDeferredOverflowAcrossReopen(t *testing.T) {
	h := &scripted{}
	f := judged(t, h)
	f.configure(func(c *config.Config) { c.Spread.Stride = 2 })
	f.step("unclassified", 1)
	f.step("unclassified", 2)
	paths := []string{"a.go", "b.go", "c.go", "d.go", "e.go", "f.go"}
	for i := range 2 {
		files := map[string]string{}
		for _, path := range paths {
			files[path] = fmt.Sprintf("var a = %d\n", i)
		}
		f.repo.Commit("main", files, "initial crossings")
	}
	f.reserve()
	doc := f.doc()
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
	deferredKey := ID(hotKey("f.go"))
	first := doc.Dispositions[deferredKey].EligibleSince
	if doc.Summaries[doc.Cursor].Deferred != 1 || first == 0 || first != doc.Sequence {
		t.Fatalf("initial overflow: deferred %d, eligible since %d, sequence %d", doc.Summaries[doc.Cursor].Deferred, first, doc.Sequence)
	}
	h.results = append(h.results, mustJSON(t, windowResult{Status: "done", SpreadAnswers: answers}))
	f.pass()
	if len(h.Turns) != 1 || !strings.Contains(h.Turns[0].Text, "1 deferred candidates") {
		t.Fatalf("first window specs: %+v", h.Turns)
	}
	doc = f.doc()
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
	f.reserve()
	doc = f.doc()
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
	h.results = append(h.results, mustJSON(t, windowResult{Status: "done", SpreadAnswers: answers}))
	f.pass()
	if len(h.Turns) != 2 || !strings.Contains(h.Turns[1].Text, "1 deferred candidates") {
		t.Fatalf("second window specs: %+v", h.Turns)
	}
	doc = f.doc()
	if summary := doc.Summaries[doc.Cursor]; doc.Pending != nil || summary.Attempt == nil || summary.Attempt.Outcome != ledger.OutcomeStructured {
		t.Fatalf("second judgment did not complete: %+v", doc)
	}
}

// Missing pinned history leaves the reservation untouched and spends no turn.
func TestWindowMissingHistory(t *testing.T) {
	h := &scripted{}
	f := judged(t, h)
	f.step("a.go", 1)
	f.pass()
	if f.doc().Cursor != "" || len(h.Turns) != 0 {
		t.Fatal("short history advanced cursor")
	}
	for i := range 3 {
		f.step("a.go", i+2)
	}
	f.reserve()
	if err := f.store.Edit(func(d *Document) { d.Pending.End = "missing" }); err != nil {
		t.Fatal(err)
	}
	if err := f.controller().Reconcile(context.Background()); err == nil {
		t.Fatal("missing history accepted")
	}
	if p := f.doc().Pending; p == nil || p.Attempt != nil || len(h.Turns) != 0 {
		t.Fatalf("missing history spent a crossing: %+v", p)
	}
}

// Reject trusting a shallow mirror with enough visible commits to fill a
// window, and reporting its refusal without the shared history error.
func TestWindowShallowHistory(t *testing.T) {
	ctx := context.Background()
	h := &scripted{}
	f := judged(t, h)
	for i := range 6 {
		f.step("a.go", i)
	}
	mirror := filepath.Join(t.TempDir(), "mirror")
	// Four changes and their base are visible at depth five.
	f.repo.Run(f.repo.Origin, "clone", "-q", "--bare", "--depth=5", "file://"+f.repo.Origin, mirror)
	if shallow := f.repo.Run(mirror, "rev-parse", "--is-shallow-repository"); shallow != "true" {
		t.Fatalf("shallow mirror setup = %q, want true", shallow)
	}
	f.mirror = originMirror{mirror}
	if err := f.controller().Reconcile(ctx); !errors.Is(err, gitdiff.ErrIncompleteHistory) {
		t.Fatalf("Reconcile = %v, want %v", err, gitdiff.ErrIncompleteHistory)
	}
	if doc := f.doc(); doc.Cursor != "" || doc.Pending != nil || len(h.Turns) != 0 {
		t.Fatalf("shallow history reserved work: cursor %q, pending %+v, specs %d", doc.Cursor, doc.Pending, len(h.Turns))
	}
}

// Reject losing the failure count across a restart, or clearing the reservation
// without recording the failed judgment and its retry level.
func TestWindowUndispatchedEndIsSpent(t *testing.T) {
	h := &scripted{}
	f := judged(t, h)
	for i := range 4 {
		f.step("a.go", i)
	}
	f.reserve()
	const missing = "missing"
	// Simulate a reserved end no longer present in the mirror, keeping the
	// reservation, cursor and summary identified by the same end.
	if err := f.store.Edit(func(d *Document) {
		d.Summaries[missing] = d.Summaries[d.Cursor]
		delete(d.Summaries, d.Cursor)
		d.Cursor, d.Pending.End = missing, missing
	}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < windowDispatchLimit; i++ {
		err := f.controller().Reconcile(context.Background())
		if err == nil {
			t.Fatal("missing history accepted before limit")
		}
		if p := f.doc().Pending; p == nil || p.Attempt != nil || p.Undispatched != i || p.UndispatchedErr != err.Error() || len(h.Turns) != 0 {
			t.Fatalf("failure %d: pending %+v, specs %d", i, p, len(h.Turns))
		}
	}
	// A cancelled pass at the limit must leave the crossing available.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.controller().Reconcile(ctx); err == nil {
		t.Fatal("cancelled pass accepted")
	}
	if p := f.doc().Pending; p == nil || p.Attempt != nil || p.Undispatched != windowDispatchLimit-1 {
		t.Fatalf("cancellation spent a crossing: %+v", p)
	}
	f.pass()
	doc := f.doc()
	a := doc.Summaries[missing].Attempt
	if doc.Pending != nil || a == nil || a.Outcome != ledger.OutcomeFailed || a.Head != missing || !strings.Contains(a.Detail, "not dispatched") || a.Profile != "two/c/low" || len(h.Turns) != 0 {
		t.Fatalf("missing unjudged summary: pending %+v, attempt %+v, specs %d", doc.Pending, a, len(h.Turns))
	}
	if got := doc.Dispositions[ID(hotKey("a.go"))].RetryAfter; got != doc.Sequence+doc.Settings.Window {
		t.Fatalf("retry after %d, want %d", got, doc.Sequence+doc.Settings.Window)
	}
	// The missing cursor is a history gap. The path's failure stays with its
	// unresolved name, so the later end judges the path afresh.
	end := f.step("b.go", 5)
	h.results = []string{hotAnswers(t, map[string]string{"a.go": "leave"})}
	f.pass()
	if doc := f.doc(); doc.Cursor != end || doc.Sequence <= doc.Summaries[missing].Sequence || len(h.Turns) != 1 || !doc.Summaries[end].Gap {
		t.Fatalf("later end did not evaluate: %+v, specs %d", doc, len(h.Turns))
	}
}

// The reserved end's shell does not load, though the default branch's does.
// Reject leaving checkout failures uncounted, or checking out anything but the
// reserved end.
func TestWindowUndispatchedShellIsSpent(t *testing.T) {
	h := &scripted{}
	f := judged(t, h)
	for i := range 3 {
		f.step("a.go", i)
	}
	end := f.step("a.go", 3)
	h.broken = end
	f.reserve()
	next := f.step("unclassified", 4)
	for i := 1; i < windowDispatchLimit; i++ {
		err := f.controller().Reconcile(context.Background())
		if err == nil || !strings.Contains(err.Error(), "window shell:") {
			t.Fatalf("expected pinned shell report, got %v", err)
		}
		if p := f.doc().Pending; p == nil || p.Attempt != nil || p.Undispatched != i || len(h.Turns) != 0 {
			t.Fatalf("shell failure %d: pending %+v, specs %d", i, p, len(h.Turns))
		}
	}
	f.pass()
	doc := f.doc()
	a := doc.Summaries[end].Attempt
	if doc.Pending != nil || a == nil || a.Outcome != ledger.OutcomeFailed || !strings.Contains(a.Detail, "window review not dispatched: window shell:") || len(h.Turns) != 0 {
		t.Fatalf("shell failure not settled: pending %+v, attempt %+v, specs %d", doc.Pending, a, len(h.Turns))
	}
	f.pass()
	if doc := f.doc(); doc.Cursor != next || len(h.Turns) != 0 {
		t.Fatalf("window did not resume at repaired shell: %+v, specs %d", doc, len(h.Turns))
	}
}

// Reject relaunching indefinitely or giving interrupted keys a failure delay.
func TestWindowInterruptionLimitReleasesKeys(t *testing.T) {
	h := &scripted{}
	f := judged(t, h)
	key := hotKey("a.go")
	for i := range 4 {
		f.step(key.Path, i)
	}
	f.reserve()
	id := ID(key)
	if err := f.store.Edit(func(d *Document) {
		k := d.Dispositions[id]
		k.RetryAfter = d.Sequence // a prior retry delay has already expired
		d.Dispositions[id] = k
	}); err != nil {
		t.Fatal(err)
	}
	before := f.doc()
	end := before.Cursor
	want := before.Dispositions[id].Disposition
	if want.EligibleSince == 0 {
		t.Fatal("fixture did not reserve an eligible key")
	}
	launches := Launches{Store: f.store}
	h.Answer = func(rec *ledger.Attempt, _ jobs.Turn) (jobs.Reply, error) {
		rec.Cost += 2
		if err := launches.Grant(*rec, f.cfg.Limits, jobs.GrantFacts{}); err != nil {
			t.Fatal(err)
		}
		return jobs.Reply{}, sched.ErrSlotInterrupted
	}
	for i := 1; i <= 3; i++ {
		if err := f.controller().Reconcile(t.Context()); !errors.Is(err, sched.ErrSlotInterrupted) {
			t.Fatalf("interruption %d = %v", i, err)
		}
		doc := f.doc()
		if doc.Cursor != end || doc.Dispositions[id].Disposition != want || len(h.Turns) != i {
			t.Fatalf("interruption %d changed the reservation or disposition: %+v, %d turns", i, doc, len(h.Turns))
		}
		if i < 3 && (doc.Pending == nil || doc.Pending.Interruptions != i || doc.Pending.Attempt != nil) {
			t.Fatalf("interruption %d did not stay pending: %+v", i, doc.Pending)
		}
	}
	doc := f.doc()
	a := doc.Summaries[end].Attempt
	if doc.Pending != nil || a == nil || a.Outcome != ledger.OutcomeFailed || a.Refused || a.Cost != 6 ||
		a.Detail != "window review interrupted 3 times (slot needed by a p0 issue). Candidates are eligible at the next window" {
		t.Fatalf("interruption limit did not settle the review: pending %+v, attempt %+v", doc.Pending, a)
	}
	f.pass()
	if f.doc().Pending != nil || len(h.Turns) != 3 {
		t.Fatal("started a fourth review for the old end")
	}
	next := f.step(key.Path, 4)
	f.reserve()
	doc = f.doc()
	if p := doc.Pending; p == nil || p.End != next || len(p.Selected) != 1 || p.Selected[0].Key != key || doc.Dispositions[id].Disposition != want {
		t.Fatalf("next end did not reserve the key with its original eligibility: %+v", doc)
	}
}

// Reject repeating or failing the first review when a drain refuses its repair
// during launch preparation or after a grant is saved.
func TestWindowDrainBeforeRepair(t *testing.T) {
	h := &scripted{}
	f := judged(t, h)
	key := hotKey("a.go")
	for i := range 4 {
		f.step(key.Path, i)
	}
	f.reserve()
	before := f.doc()
	launches := Launches{Store: f.store}
	raw := json.RawMessage(`{}`)
	const session = "s1"
	const drains = 3
	preparationErr := errors.New("git rev-parse HEAD: signal: terminated")
	var drain context.CancelFunc
	h.Answer = func(rec *ledger.Attempt, turn jobs.Turn) (jobs.Reply, error) {
		switch len(h.Turns) {
		case 1:
			rec.Cost, rec.Session = 2, session
			rec.Turns = []ledger.ExecutionEvidence{{}}
			if err := launches.Save(*rec, raw); err != nil {
				t.Fatal(err)
			}
			return jobs.Reply{Result: raw, Session: session}, nil
		case drains + 2:
			if turn.Session != session || !strings.Contains(turn.Text, "Your result was refused") || rec.Cost != 2 {
				t.Fatalf("expected the pending repair with the original review's spend, got %+v, spend %v", turn, rec.Cost)
			}
			rec.Cost += 3
			return jobs.Reply{Result: []byte(hotAnswers(t, map[string]string{key.Path: "leave"}))}, nil
		default:
			if turn.Session != session {
				t.Fatalf("expected a repair of the first answer, got %+v", turn)
			}
			if len(h.Turns) == 3 {
				if err := launches.Grant(*rec, f.cfg.Limits, jobs.GrantFacts{}); err != nil {
					t.Fatal(err)
				}
				if err := launches.Save(*rec, nil); err != nil {
					t.Fatal(err)
				}
			}
			drain()
			if len(h.Turns) == 2 {
				// A command terminated during launch preparation can return a
				// process error without wrapping context.Canceled.
				return jobs.Reply{}, preparationErr
			}
			return jobs.Reply{}, context.Canceled
		}
	}
	for i := 1; i <= drains; i++ {
		ctx, stop := jobs.WorkContext(t.Context())
		drain = stop
		err := f.controller().Reconcile(ctx)
		stop()
		wantErr := error(context.Canceled)
		if i == 1 {
			wantErr = preparationErr
		}
		if !errors.Is(err, wantErr) {
			t.Fatalf("drain %d error = %v, want %v", i, err, wantErr)
		}
		doc := f.doc()
		p := doc.Pending
		if p == nil || p.End != before.Cursor || p.Attempt == nil || p.Attempt.Cost != 2 || string(p.Raw) != "{}" ||
			p.RepairSession != session || p.Interruptions != 0 || p.Interrupted != nil {
			t.Fatalf("drain %d lost the pending repair: %+v", i, p)
		}
		if got := doc.Dispositions[ID(key)].Disposition; got != before.Dispositions[ID(key)].Disposition {
			t.Fatalf("drain %d changed the disposition: %+v", i, got)
		}
	}
	f.pass()
	doc := f.doc()
	summary := doc.Summaries[before.Cursor]
	if doc.Pending != nil || len(h.Turns) != drains+2 || len(summary.Answers) != 1 || summary.Answers[0].Decision != "leave" ||
		summary.Attempt == nil || summary.Attempt.Outcome != ledger.OutcomeStructured || summary.Attempt.Cost != 5 {
		t.Fatalf("repair after drain did not record the answer and both turns' spend: %+v", doc)
	}
}

// Reject relaunching after an unknown outcome just because an earlier launch
// was interrupted, and treating older JSON null checkpoints as answers.
func TestWindowUnknownLaunchRecovery(t *testing.T) {
	for _, tc := range []struct {
		name      string
		interrupt bool
		raw       json.RawMessage
	}{
		{name: "after a prior interruption", interrupt: true},
		{name: "legacy null result", raw: json.RawMessage(`null`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &scripted{}
			f := judged(t, h)
			key := hotKey("a.go")
			for i := range 4 {
				f.step(key.Path, i)
			}
			f.reserve()
			launches := Launches{Store: f.store}
			wantTurns := 0
			if tc.interrupt {
				h.Answer = func(rec *ledger.Attempt, _ jobs.Turn) (jobs.Reply, error) {
					if err := launches.Grant(*rec, f.cfg.Limits, jobs.GrantFacts{}); err != nil {
						t.Fatal(err)
					}
					return jobs.Reply{}, sched.ErrSlotInterrupted
				}
				if err := f.controller().Reconcile(t.Context()); !errors.Is(err, sched.ErrSlotInterrupted) {
					t.Fatalf("interrupt error = %v", err)
				}
				wantTurns = 1
			}
			end := f.doc().Cursor
			started := ledger.Attempt{Head: end, Started: time.Now()}
			record := func() error { return launches.Grant(started, f.cfg.Limits, jobs.GrantFacts{}) }
			if tc.raw != nil {
				record = func() error { return launches.Save(started, tc.raw) }
			}
			if err := record(); err != nil {
				t.Fatal(err)
			}
			h.Answer = func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
				t.Fatal("review relaunched with an unknown outcome")
				return jobs.Reply{}, nil
			}
			f.pass()
			doc := f.doc()
			a := doc.Summaries[end].Attempt
			if doc.Pending != nil || len(h.Turns) != wantTurns || a == nil || a.Outcome != ledger.OutcomeFailed || a.Refused ||
				a.Detail != "window review started and left no recorded result" || doc.Dispositions[ID(key)].RetryAfter != doc.Sequence+4 {
				t.Fatalf("unknown launch did not settle with a failure delay: pending %+v, attempt %+v, disposition %+v", doc.Pending, a, doc.Dispositions[ID(key)])
			}
		})
	}
}

// Reject dropping pending spend between launches or counting the same spend
// again when a relaunch carries it forward.
func TestWindowInterruptedStatus(t *testing.T) {
	row := &memory{}
	const end = "end"
	if err := row.Edit(func(d *Document) {
		d.Cursor = end
		d.Pending = &Review{
			End:           end,
			Interruptions: 1,
			Interrupted: &ledger.Attempt{
				Started:        time.Now(),
				Cost:           2,
				CostIncomplete: true,
				Detail:         "window review interrupted: slot needed by a p0 issue",
			},
		}
	}); err != nil {
		t.Fatal(err)
	}
	status := ReadStatus(row)
	if status.Review != "pending review" || status.Detail != "window review interrupted: slot needed by a p0 issue" ||
		status.Reviews != 1 || status.ReviewSpend != 2 || status.InexactReviews != 1 {
		t.Fatalf("interrupted review status = %+v", status)
	}
	if err := (Launches{Store: row}).Grant(ledger.Attempt{Started: time.Now(), Cost: 3}, config.Limits{}, jobs.GrantFacts{}); err != nil {
		t.Fatal(err)
	}
	status = ReadStatus(row)
	if status.Reviews != 1 || status.ReviewSpend != 3 || status.Detail != "" {
		t.Fatalf("relaunched review status = %+v", status)
	}
}

// Reject keeping dispositions under the old spelling, translating over the
// overlapping window instead of the steps since the cursor, and rekeying a
// filing when its delayed answer arrives after a rename.
func TestWindowDispositionsFollowMoves(t *testing.T) {
	h := &scripted{}
	f := judged(t, h)
	both := func(a, b string, i int) {
		f.repo.Commit("main", map[string]string{a: fmt.Sprintf("left %d\n", i), b: fmt.Sprintf("right %d\n", i)}, "both")
	}
	f.step("unclassified", 1)
	f.step("unclassified", 2)
	both("a.go", "b.go", 1)
	both("a.go", "b.go", 2)
	f.reserve()
	end := f.doc().Cursor

	// The rename lands while the reservation has not been judged.
	f.repo.Run(f.repo.Origin, "mv", "a.go", "m.go")
	f.repo.Run(f.repo.Origin, "mv", "b.go", "n.go")
	f.repo.Commit("main", nil, "rename both")
	h.results = []string{hotAnswers(t, map[string]string{"a.go": "leave", "b.go": "issue"})}
	f.pass()
	doc := f.doc()
	filing := issue.SpreadReviewKey(windowAnswer(hotKey("b.go"), "issue"), end)
	number := doc.Filed[filing]
	if doc.Cursor != end || doc.Pending != nil || number == 0 || doc.Dispositions[ID(hotKey("b.go"))].Issue != number {
		t.Fatalf("delayed result did not settle at its own end: %+v", doc)
	}

	check := func() {
		t.Helper()
		f.pass()
		doc := f.doc()
		left, right := doc.Dispositions[ID(hotKey("m.go"))], doc.Dispositions[ID(hotKey("n.go"))]
		if left.Judged != (spread.Level{Count: 2, Denominator: 4}) || left.Reason == "" || right.Issue != number {
			t.Fatalf("dispositions lost at %s: %+v", doc.Cursor, doc.Dispositions)
		}
		if _, stale := doc.Dispositions[ID(hotKey("a.go"))]; stale || doc.Filed[filing] != number {
			t.Fatalf("old key kept or filing rekeyed: %+v", doc)
		}
		if len(h.Turns) != 1 || f.filing.drafts != 1 {
			t.Fatalf("rename caused %d reviews and %d filings", len(h.Turns), f.filing.drafts)
		}
	}
	check()
	f.step("unclassified", 3)
	check()
	both("m.go", "n.go", 3)
	check()
	f.step("unclassified", 4)
	check()
	// The rename has left the window and the leave's level is reached again.
	both("m.go", "n.go", 4)
	check()
	doc = f.doc()
	cfg := f.cfg
	changes, err := spread.ReadWindow(func(args ...string) ([]byte, error) {
		return f.mirror.GitOutput(t.Context(), f.mirror.Mirror(), "", nil, args...)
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
	h.results = append(h.results, hotAnswers(t, map[string]string{"m.go": "leave"}))
	both("m.go", "n.go", 5)
	f.pass()
	if len(h.Turns) != 2 || f.filing.drafts != 1 {
		t.Fatalf("higher level: %d reviews, %d filings", len(h.Turns), f.filing.drafts)
	}
}

// Reject selecting with ages under the old names, dropping the original age
// when saving a renamed disposition, and repeatedly postponing a key by
// restarting its age at each rename.
func TestWindowDeferredOverflowFollowsMoves(t *testing.T) {
	h := &scripted{}
	f := judged(t, h)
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
	reserve := func(deferred int, paths ...string) Document {
		t.Helper()
		f.reserve()
		doc := f.doc()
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
	settle := func(doc Document) {
		t.Helper()
		answers := map[string]string{}
		for _, signal := range doc.Pending.Selected {
			answers[signal.Key.Path] = "leave"
		}
		h.results = append(h.results, hotAnswers(t, answers))
		f.pass()
		doc = f.doc()
		if attempt := doc.Summaries[doc.Cursor].Attempt; doc.Pending != nil || attempt == nil || attempt.Outcome != ledger.OutcomeStructured {
			t.Fatalf("window %d did not settle the leave answers", doc.Sequence)
		}
	}

	// Ten equally hot rivals put x.go in overflow for two ends. At most six
	// files are edited per step, below the width floors.
	f.repo.Commit("main", groupEdits(1, "a"), "step 1")
	f.repo.Commit("main", groupEdits(2, "a", "x.go"), "step 2")
	f.repo.Commit("main", groupEdits(3, "b", "x.go"), "step 3")
	f.repo.Commit("main", groupEdits(4, "b"), "step 4")
	doc := reserve(6, "a0.go", "a1.go", "a2.go", "a3.go", "a4.go")
	x := ID(hotKey("x.go"))
	first := doc.Dispositions[x].EligibleSince
	if first == 0 || first != doc.Sequence {
		t.Fatalf("x.go eligible since %d, want first window sequence %d", first, doc.Sequence)
	}
	settle(doc)

	// Move the one-line file without editing it so the exact move adds no support.
	f.step("x.go", 5)
	f.repo.Run(f.repo.Origin, "mv", "x.go", "y.go")
	f.repo.Commit("main", nil, "step 6")
	doc = reserve(1, "b0.go", "b1.go", "b2.go", "b3.go", "b4.go")
	y := ID(hotKey("y.go"))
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
	if got := doc.Dispositions[ID(hotKey("z.go"))].EligibleSince; got != first {
		t.Fatalf("z.go eligible since %d, want %d", got, first)
	}
	if got := doc.Dispositions[ID(hotKey("n4.go"))].EligibleSince; got != doc.Sequence {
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
			h := &scripted{}
			f := judged(t, h)
			write := func(files map[string]string) { f.repo.Commit("main", files, "step") }
			f.step("unclassified", 1)
			f.step("unclassified", 2)
			write(map[string]string{"s.go": part + "kept 1\n"})
			write(map[string]string{"s.go": part + "kept 2\n"})
			first := "leave"
			if split {
				first = "issue"
			}
			h.results = []string{hotAnswers(t, map[string]string{"s.go": first})}
			f.pass()
			number := f.doc().Dispositions[ID(hotKey("s.go"))].Issue

			if split {
				write(map[string]string{"s.go": "kept 2\n", "p.go": part})
			} else {
				f.repo.Run(f.repo.Origin, "rm", "-q", "s.go")
				f.repo.Commit("main", nil, "remove")
			}
			f.pass()
			doc := f.doc()
			var ended Tracked
			for _, d := range doc.Dispositions {
				if d.Key.Path == "s.go" && !d.Key.Active() {
					ended = d
				}
			}
			if ended.Judged.Count != 2 || ended.Issue != number || len(h.Turns) != 1 {
				t.Fatalf("ended record = %+v, %d reviews", ended, len(h.Turns))
			}
			if split && (len(ended.Related) != 2 || ended.Related[0].Path != "p.go" || ended.Related[1].Path != "s.go") {
				t.Fatalf("split parts = %+v", ended.Related)
			}

			write(map[string]string{"s.go": "fresh 1\n"})
			f.pass()
			answer := windowAnswer(hotKey("s.go"), "leave")
			if split {
				answer.Decision, answer.CoveredBy = "issue", new(number)
			}
			h.results = append(h.results, mustJSON(t, windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{answer}}))
			write(map[string]string{"s.go": "fresh 2\n"})
			f.pass()
			if len(h.Turns) != 2 || !strings.Contains(h.Turns[1].Text, "Previous: {Judged:{Count:0 ") {
				t.Fatalf("ended name was not judged afresh: %d reviews", len(h.Turns))
			}
			if split {
				if !strings.Contains(h.Turns[1].Text, fmt.Sprintf("Possible coverage #%d:", number)) || f.filing.drafts != 1 ||
					f.doc().Dispositions[ID(hotKey("s.go"))].Issue != number {
					t.Fatalf("split source's issue was not offered as a match: %+v", f.doc().Dispositions)
				}
			}
		})
	}
}
