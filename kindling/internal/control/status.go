package control

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
	"github.com/katl-dev/orchestrator/kindling/internal/control/window"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// idle reports whether the issue's last pass found no step to take.
func idle(is status.IssueState) bool {
	return is.Action == decide.ActNone.String() || is.Waiting()
}

// setStatus records an issue's next step and reports whether it differs from
// the last one recorded, which is when it is worth logging.
func (s *Kindling) setStatus(o observe.Observation, act decide.Action) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statuses.record(o, act)
}

// logIfIdle logs, once per change, what an idle kindling waits on.
func (s *Kindling) logIfIdle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statuses.logIdle(s.log, len(s.running))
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
		is, _ := s.statuses.of(n)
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

func (s *Kindling) snapshot() status.Status {
	spread := s.spreadStatus()
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.config()
	st := status.Status{Repo: cfg.Repo, Warnings: cfg.Warnings, Slots: cfg.Slots, Draining: s.life.draining, Synced: s.synced, Spread: spread}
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
	st.Epics, st.Reports = slices.Clone(s.poll.epics), slices.Clone(s.poll.reports)
	s.statuses.report(&st, s.poll.epicOf, len(s.running), s.ranks.Before)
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

func prNumber(pr *github.PR) int {
	if pr == nil {
		return 0
	}
	return pr.Number
}
