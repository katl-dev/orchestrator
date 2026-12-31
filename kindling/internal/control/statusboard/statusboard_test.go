package statusboard

import (
	"bytes"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func TestLogsOnlyChanges(t *testing.T) {
	var out bytes.Buffer
	log := slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	b := New()
	running := 0
	ci := decide.Action{Kind: decide.ActWait, Reason: "CI running on abc"}
	o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue()}}}

	if !b.Record(o, ci) || b.Record(o, ci) {
		t.Error("Record must report the first decision as a change and a repeat as none")
	}
	if !b.Record(o, decide.Action{Kind: decide.ActReview, Reason: "head abc not reviewed"}) {
		t.Error("a new step is not reported as a change")
	}

	b.Record(o, ci)
	b.LogIdle(log, running)
	b.LogIdle(log, running)
	if got := strings.Count(out.String(), "idle"); got != 1 {
		t.Fatalf("idle logged %d times for one unchanged state:\n%s", got, &out)
	}
	if !strings.Contains(out.String(), "#7 wait: CI running on abc") {
		t.Errorf("idle log does not say what the issue waits on:\n%s", &out)
	}

	// Work in between means the next idle state is news, even if it matches.
	running = 1
	b.LogIdle(log, running)
	running = 0
	b.LogIdle(log, running)
	if got := strings.Count(out.String(), "idle"); got != 2 {
		t.Errorf("idle logged %d times; want once more after a job ran:\n%s", got, &out)
	}
}

// A merged issue stays in the session measures after it leaves the work list.
// Repeated observations of the same merged issue must count only once.
func TestStatusKeepsMergedIssueMeasures(t *testing.T) {
	b := New()
	o := observe.Observation{
		Facts: decide.Facts{
			Snapshot: issue.Snapshot{
				Issue:  decidetest.OpenIssue(),
				PR:     &github.PR{Number: 70, Merged: true},
				Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.DoneRow(config.RoleImplementer, decidetest.WithCost(4), func(a *ledger.Attempt) { a.Rounds = 1 })}},
			},
		},
	}
	for range 2 {
		b.Record(o, decide.Action{Kind: decide.ActNone})
	}
	o.Ledger.Attempts[0].Cost = 100
	delete(b.issues, o.Issue.Number)
	want := status.Measures{Merged: 1, Cost: 4, ReachedCheck: 1, PassedFirst: 1, Rounds: 1, FreshStarts: 1}
	var st status.Status
	b.Report(&st, nil, 0, func(a, b int) bool { return a < b })
	if got := st.Measures; got != want {
		t.Errorf("measures = %+v, want %+v", got, want)
	}
}

// Reject warning on every pass or suppressing a warning after its report
// changes or a new stall begins.
func TestRecordStallsLogsChanges(t *testing.T) {
	var log bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&log, nil))
	b := New()
	r := backlog.Stalls{
		Selected: 5,
		DeadEnds: []backlog.DeadEnd{{Number: 13, Holds: []int{25}, ID: 13000}},
		Cycles: []backlog.Cycle{{
			Members: []int{3, 5, 7},
			Text:    "#3 is blocked by #5; #5 is blocked by #7; #7 is blocked by #3",
			Key:     "cycle:[3000 5000 7000]",
		}},
	}
	count := func(message string, want int) {
		t.Helper()
		got := 0
		for line := range strings.Lines(log.String()) {
			if strings.Contains(line, `"level":"WARN"`) && strings.Contains(line, `"msg":"`+message+`"`) {
				got++
			}
		}
		if got != want {
			t.Errorf("%q warned %d times, want %d:\n%s", message, got, want, log.String())
		}
	}

	for range 3 {
		b.RecordStalls(logger, r, 0)
	}
	count("dead end", 1)
	count("dependency cycle", 1)
	count("selection stalled", 1)

	r.DeadEnds = slices.Clone(r.DeadEnds)
	r.DeadEnds[0].Holds = []int{25, 30}
	b.RecordStalls(logger, r, 0)
	r.Ready = true
	b.RecordStalls(logger, r, 0)
	r.Ready = false
	b.RecordStalls(logger, r, 0)
	count("dead end", 2)
	count("dependency cycle", 1)
	count("selection stalled", 2)
}
