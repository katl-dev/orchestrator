// Package statusboard owns what kindling reports of each issue and of the
// selection as a whole: the rows the status API shows, their order, and the log
// lines that say what an idle or stalled kindling waits on. It does not own the
// wire form, which is package status, and no decision reads it. Gathering what
// the running loop holds, and guarding the board, are its caller's.
package statusboard

import (
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Board is what the loop last concluded about each issue and about the
// selection as a whole. It has no lock: its caller guards it.
type Board struct {
	issues map[int]status.IssueState // the last decision per issue
	merged map[int]ledger.Ledger     // issues observed merged during this process
	idle   string                    // the idle summary last logged, or "" while there is work

	stalls        backlog.Stalls    // the last complete dependency report
	loggedStalls  map[string]string // rendered warnings by issue or cycle identity
	stalledLogged bool
}

// New returns an empty board.
func New() Board {
	return Board{issues: map[int]status.IssueState{}, loggedStalls: map[string]string{}}
}

// Of returns what is recorded of issue n.
func (b *Board) Of(n int) (status.IssueState, bool) {
	is, ok := b.issues[n]
	return is, ok
}

// Record records an issue's next step and reports whether it differs from the
// last one recorded.
func (b *Board) Record(o observe.Observation, act decide.Action) bool {
	if o.PR != nil && o.PR.Merged {
		if b.merged == nil {
			b.merged = make(map[int]ledger.Ledger)
		}
		ledger := o.Ledger
		ledger.Attempts = slices.Clone(ledger.Attempts)
		b.merged[o.Issue.Number] = ledger
	}
	prev, seen := b.issues[o.Issue.Number]
	var last string
	var lastAt time.Time
	if rows := o.Ledger.Attempts; len(rows) > 0 {
		a := rows[len(rows)-1]
		last, lastAt = a.Role+" "+a.Outcome, a.Started
		if d, _, _ := strings.Cut(strings.TrimSpace(a.Detail), "\n"); d != "" {
			last += ": " + d
		}
	}
	changed := !seen || prev.Action != act.Kind.String() || prev.Reason != act.Reason
	var blockedBy []int
	if act.WaitOnBlockers {
		blockedBy = slices.Clone(o.BlockedBy)
	}
	b.issues[o.Issue.Number] = status.IssueState{
		Number:       o.Issue.Number,
		Title:        o.Issue.Title,
		Action:       act.Kind.String(),
		Reason:       act.Reason,
		Started:      o.PR != nil || len(o.Ledger.Attempts) > 0,
		PR:           prNumber(o.PR),
		BlockedBy:    blockedBy,
		Architecture: o.ArchitectureStats,
		Spend:        o.Ledger.TotalSpend(),
		Updated:      time.Now(),
		Last:         last,
		LastAt:       lastAt,
	}
	return changed
}

// Block records that an issue waits on its blockers, keeping what earlier
// steps showed of its work.
func (b *Board) Block(log *slog.Logger, i github.Issue, blockers []int, reason string) {
	prev := b.issues[i.Number]
	if prev.Reason != reason {
		log.Debug("blocked", "issue", i.Number, "reason", reason)
	}
	b.issues[i.Number] = status.IssueState{
		Number:    i.Number,
		Title:     i.Title,
		Action:    decide.ActWait.String(),
		Started:   prev.Started,
		PR:        prev.PR,
		Reason:    reason,
		BlockedBy: blockers,
		Spend:     prev.Spend,
		Updated:   time.Now(),
	}
}

// Finish marks every issue that working reports false for as no longer worked.
// Its status stays, so its spend still counts.
func (b *Board) Finish(working func(n int) bool) {
	for n, st := range b.issues {
		if !working(n) && (st.PR != 0 || st.Action != decide.ActNone.String() || st.Reason == decide.ReasonActionNeeded) {
			st.Action, st.Reason, st.Updated = decide.ActNone.String(), "no longer open and selected", time.Now()
			st.Started, st.PR, st.BlockedBy = false, 0, nil
			b.issues[n] = st
		}
	}
}

// LogIdle logs, once per change, that no job runs and every issue waits on
// something outside kindling, and what each waits on.
func (b *Board) LogIdle(log *slog.Logger, running int) {
	if running > 0 {
		b.idle = ""
		return
	}
	blocked := 0
	var waiting []string
	for _, n := range slices.Sorted(maps.Keys(b.issues)) {
		st := b.issues[n]
		switch {
		case st.Action == decide.ActNone.String() && st.Reason != decide.ReasonActionNeeded:
		case st.Waiting() && strings.HasPrefix(st.Reason, "blocked by"):
			blocked++
		default:
			waiting = append(waiting, fmt.Sprintf("#%d %s: %s", n, st.Action, st.Reason))
		}
	}
	summary := fmt.Sprintf("%d blocked; %s", blocked, strings.Join(waiting, "; "))
	if summary == b.idle {
		return
	}
	b.idle = summary
	msg := "idle: nothing to progress until GitHub changes"
	switch {
	case len(waiting) == 0 && blocked == 0:
		msg = "idle: no open issue is selected"
	case len(waiting) == 0:
		msg = "idle: every selected issue is blocked"
	}
	log.Info(msg, "blocked", blocked, "waiting", len(waiting))
	if len(waiting) > 0 {
		log.Debug("waiting on", "issues", strings.Join(waiting, "; "))
	}
}

// RecordStalls publishes a complete report and warns when a rendered entry
// appears or changes.
func (b *Board) RecordStalls(log *slog.Logger, r backlog.Stalls, running int) {
	b.stalls = r
	lines := make(map[string]string, len(r.DeadEnds)+len(r.Cycles))
	for _, d := range r.DeadEnds {
		key, line := fmt.Sprint("dead-end:", d.ID), d.Line()
		if b.loggedStalls[key] != line {
			log.Warn("dead end", "issue", d.Number, "reason", d.Reason, "holds", d.Holds, "action", d.Action)
		}
		lines[key] = line
	}
	for _, c := range r.Cycles {
		if b.loggedStalls[c.Key] != c.Text {
			log.Warn("dependency cycle", "cycle", c.Text)
		}
		lines[c.Key] = c.Text
	}
	b.loggedStalls = lines
	stalled := r.Stalled(running)
	if stalled && !b.stalledLogged {
		log.Warn("selection stalled", "selected", r.Selected)
	}
	b.stalledLogged = stalled
}

// Report adds to st what the board holds. epicOf names each issue's epic,
// running is the number of jobs in flight, and before is the order issues take
// slots in. st shares no memory with the board.
func (b *Board) Report(st *status.Status, epicOf map[int]int, running int, before func(a, b int) bool) {
	st.Measures = status.Measure(b.merged)
	st.Stalled = b.stalls.Stalled(running)
	st.DeadEnds = slices.Clone(b.stalls.DeadEnds)
	for i := range st.DeadEnds {
		st.DeadEnds[i].Holds = slices.Clone(st.DeadEnds[i].Holds)
	}
	st.Cycles = slices.Clone(b.stalls.Cycles)
	for i := range st.Cycles {
		st.Cycles[i].Members = slices.Clone(st.Cycles[i].Members)
	}
	for _, is := range b.issues {
		is.Epic = epicOf[is.Number]
		is.BlockedBy = slices.Clone(is.BlockedBy)
		st.Issues = append(st.Issues, is)
		st.Architecture.ScoutRuns += is.Architecture.ScoutRuns
		st.Architecture.EmptyScoutRuns += is.Architecture.EmptyScoutRuns
		st.Architecture.ScoutedPRs += is.Architecture.ScoutedPRs
		st.Architecture.More += is.Architecture.More
	}
	// Issues with a step to take come first, in the order they take slots; the
	// rest follow by number.
	sort.Slice(st.Issues, func(i, j int) bool {
		a, b := st.Issues[i], st.Issues[j]
		if idle(a) || idle(b) {
			return !idle(a) || (idle(b) && a.Number < b.Number)
		}
		return before(a.Number, b.Number)
	})
}

// CriticalPath resolves a target listed in g against the recorded rows. An issue
// with no row is given one, and unworked says why it is not worked, if it is not.
func (b *Board) CriticalPath(g *backlog.Graph, target int64, unworked func(i github.Issue, listed bool) (backlog.Unworked, bool)) status.CriticalPath {
	chain, cycles := g.Chain(target)
	result := status.CriticalPath{Cycles: cycles}
	for _, node := range chain {
		i, listed := node.Issue, node.Listed
		row := status.IssueState{Number: i.Number, Action: decide.ActNone.String(), Reason: "not looked at yet"}
		if listed {
			if observed, ok := b.Of(i.Number); ok {
				result.Path = append(result.Path, observed)
				continue
			}
			row.Title = i.Title
		}
		if why, out := unworked(i, listed); out {
			row.Reason = "not worked: " + why.Reason()
		}
		result.Path = append(result.Path, row)
	}
	return result
}

// DescribeActivity says what a job with activity a and scheduler slot st is doing.
func DescribeActivity(a attempt.Activity, st sched.Slot) string {
	switch {
	case st.Claims:
		if !st.Held && st.Yields != "" {
			return "waiting for a slot after " + st.Yields
		}
		return "waiting for a slot"
	case a.Role != "":
		return status.RoleActivity(a.Role, a.Profile)
	case a.Step != "":
		return a.Step
	default:
		return "preparing the job"
	}
}

// idle reports whether the issue's last pass found no step to take.
func idle(is status.IssueState) bool {
	return is.Action == decide.ActNone.String() || is.Waiting()
}

func prNumber(pr *github.PR) int {
	if pr == nil {
		return 0
	}
	return pr.Number
}
