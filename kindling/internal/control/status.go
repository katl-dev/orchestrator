package control

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
	"github.com/katl-dev/orchestrator/kindling/internal/control/window"
)

// idle reports whether the issue's last pass found no step to take.
func idle(is status.IssueState) bool {
	return is.Action == decide.ActNone.String() || is.Waiting()
}

// setStatus records an issue's next step and reports whether it differs from
// the last one recorded, which is when it is worth logging.
func (s *Kindling) setStatus(o Observation, act decide.Action) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o.PR != nil && o.PR.Merged {
		if s.merged == nil {
			s.merged = make(map[int]ledger.Ledger)
		}
		ledger := o.Ledger
		ledger.Attempts = slices.Clone(ledger.Attempts)
		s.merged[o.Issue.Number] = ledger
	}
	prev, seen := s.status[o.Issue.Number]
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
	s.status[o.Issue.Number] = status.IssueState{
		Number: o.Issue.Number, Title: o.Issue.Title, Action: act.Kind.String(), Reason: act.Reason,
		Started: o.PR != nil || len(o.Ledger.Attempts) > 0, PR: prNumber(o.PR), BlockedBy: blockedBy,
		Architecture: o.ArchitectureStats, Spend: o.Ledger.TotalSpend(), Updated: time.Now(), Last: last, LastAt: lastAt,
	}
	return changed
}

// logIfIdle logs, once per change, that no job runs and every issue waits on
// something outside kindling, and what each waits on.
func (s *Kindling) logIfIdle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.running) > 0 {
		s.idle = ""
		return
	}
	blocked := 0
	var waiting []string
	for _, n := range slices.Sorted(maps.Keys(s.status)) {
		st := s.status[n]
		switch {
		case st.Action == decide.ActNone.String() && st.Reason != decide.ReasonActionNeeded:
		case st.Waiting() && strings.HasPrefix(st.Reason, "blocked by"):
			blocked++
		default:
			waiting = append(waiting, fmt.Sprintf("#%d %s: %s", n, st.Action, st.Reason))
		}
	}
	summary := fmt.Sprintf("%d blocked; %s", blocked, strings.Join(waiting, "; "))
	if summary == s.idle {
		return
	}
	s.idle = summary
	msg := "idle: nothing to progress until GitHub changes"
	switch {
	case len(waiting) == 0 && blocked == 0:
		msg = "idle: no open issue is selected"
	case len(waiting) == 0:
		msg = "idle: every selected issue is blocked"
	}
	s.log.Info(msg, "blocked", blocked, "waiting", len(waiting))
	if len(waiting) > 0 {
		s.log.Debug("waiting on", "issues", strings.Join(waiting, "; "))
	}
}

func describeActivity(a attempt.Activity, st sched.Slot) string {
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

func (s *Kindling) jobStateLocked(n int, j *attempt.Job, st sched.Slot) status.JobState {
	var a attempt.Activity
	if j != nil {
		a = j.Activity()
	}
	row := status.JobState{Activity: describeActivity(a, st)}
	if n != windowJob {
		is := s.status[n]
		row.Number, row.Spend, row.Last, row.LastAt = n, is.Spend, is.Last, is.LastAt
	}
	if j != nil {
		row.Kind, row.Role, row.Profile, row.Started = j.Kind, a.Role, a.Profile, j.Started
	}
	return row
}

// jobOrder sorts issue jobs by number before the window review.
func jobOrder(a, b int) int {
	if a == windowJob && b != windowJob {
		return 1
	}
	if b == windowJob && a != windowJob {
		return -1
	}
	return cmp.Compare(a, b)
}

func (s *Kindling) spreadStatus() *window.Status {
	if s.store == nil {
		return nil
	}
	return window.ReadStatus(s.spreadRow())
}

func architectureStats(doc issue.Document) status.ArchitectureStats {
	var stats status.ArchitectureStats
	more := map[string]bool{}
	for _, a := range doc.Ledger.Attempts {
		if a.Role == config.RoleArchitecture && a.Outcome == ledger.OutcomeMore {
			more[ledger.TimeKey(a.Started)] = true
		}
	}
	for _, pr := range doc.PullRequests {
		if len(pr.Scouts) == 0 {
			continue
		}
		stats.ScoutedPRs++
		stats.ScoutRuns += len(pr.Scouts)
		for _, r := range pr.Scouts {
			if len(r.Value.Candidates) == 0 {
				stats.EmptyScoutRuns++
			}
		}
		for _, r := range pr.Architectures {
			if more[ledger.TimeKey(r.Value)] {
				stats.More++
			}
		}
	}
	return stats
}

func (s *Kindling) snapshot() status.Status {
	spread := s.spreadStatus()
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.config()
	st := status.Status{Repo: cfg.Repo, Warnings: cfg.Warnings, Slots: cfg.Slots, Draining: s.draining, Synced: s.synced, Spread: spread}
	identity, behind := s.updates.Status()
	st.Behind = behind
	if len(cfg.Self.Sources) != 0 {
		st.Build = identity
	}
	// A job starts and ends in running and in the scheduler under one hold of
	// mu, so every held slot below has its job.
	slots := s.sched.Snapshot().Slots
	st.SlotRows = make([]status.SlotState, 0, cfg.Slots)
	for _, n := range slices.SortedFunc(maps.Keys(slots), jobOrder) {
		slot := slots[n]
		if !slot.Held {
			continue
		}
		st.SlotsUsed++
		state := "held"
		if slot.Yields != "" {
			state = slot.Yields
		}
		j := s.jobStateLocked(n, s.statusJobLocked(n), slot)
		st.SlotRows = append(st.SlotRows, status.SlotState{State: state, Job: &j})
	}
	for len(st.SlotRows) < cfg.Slots {
		st.SlotRows = append(st.SlotRows, status.SlotState{State: "free"})
	}
	st.SlotlessJobs = []status.JobState{}
	for _, n := range append(slices.Sorted(maps.Keys(s.running)), windowJob) {
		j, slot := s.statusJobLocked(n), slots[n]
		if j != nil && !slot.Held {
			st.SlotlessJobs = append(st.SlotlessJobs, s.jobStateLocked(n, j, slot))
		}
	}
	st.Measures = status.Measure(s.merged)
	st.Epics, st.Reports = slices.Clone(s.epics), slices.Clone(s.reports)
	st.Stalled = s.stalls.Stalled(len(s.running))
	st.DeadEnds = slices.Clone(s.stalls.DeadEnds)
	for i := range st.DeadEnds {
		st.DeadEnds[i].Holds = slices.Clone(st.DeadEnds[i].Holds)
	}
	st.Cycles = slices.Clone(s.stalls.Cycles)
	for i := range st.Cycles {
		st.Cycles[i].Members = slices.Clone(st.Cycles[i].Members)
	}
	for _, is := range s.status {
		is.Epic = s.epicOf[is.Number]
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
		return s.ranks.Before(a.Number, b.Number)
	})
	return st
}

func (s *Kindling) serveStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = status.Encode(w, s.snapshot())
}

// serve answers the API on a Unix socket that only kindling's user can reach.
func (s *Kindling) serve() (*http.Server, error) {
	path := status.SocketPath(s.config().StateDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// The flock in Run proves no other kindling owns this socket.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", s.serveStatus)
	mux.HandleFunc("GET /critical-path/{issue}", s.serveCriticalPath)
	mux.HandleFunc("POST /resync", func(w http.ResponseWriter, r *http.Request) {
		// Asked for by the maintainer, so every ready issue is looked at.
		s.mu.Lock()
		s.swept = time.Time{}
		s.mu.Unlock()
		go s.resync(context.WithoutCancel(r.Context()))
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("POST /reload", func(w http.ResponseWriter, r *http.Request) {
		if err := s.Reload(); err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		go s.resync(context.WithoutCancel(r.Context()))
		w.WriteHeader(http.StatusNoContent)
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Error("api", "err", err)
		}
	}()
	return srv, nil
}
