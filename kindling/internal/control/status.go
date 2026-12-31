package control

import (
	"cmp"
	"context"
	"maps"
	"slices"

	"github.com/katl-dev/orchestrator/kindling/internal/control/api"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
	"github.com/katl-dev/orchestrator/kindling/internal/control/statusboard"
	"github.com/katl-dev/orchestrator/kindling/internal/control/window"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// setStatus records an issue's next step and reports whether it differs from
// the last one recorded, which is when it is worth logging.
func (s *Kindling) setStatus(o observe.Observation, act decide.Action) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statuses.Record(o, act)
}

// logIfIdle logs, once per change, what an idle kindling waits on.
func (s *Kindling) logIfIdle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statuses.LogIdle(s.log, len(s.running))
}

func (s *Kindling) jobStateLocked(n int, j *attempt.Job, st sched.Slot) status.JobState {
	var a attempt.Activity
	if j != nil {
		a = j.Activity()
	}
	row := status.JobState{Activity: statusboard.DescribeActivity(a, st)}
	if n != windowJob {
		is, _ := s.statuses.Of(n)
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
	st := status.Status{Repo: cfg.Repo, Warnings: slices.Clone(cfg.Warnings), Slots: cfg.Slots, Draining: s.life.draining, Synced: s.revisit.Synced(), Spread: spread}
	if s.display != nil {
		st.Warnings = append(st.Warnings, s.display.PullRequestWarnings(func(n int) bool {
			row, _ := s.statuses.Of(n)
			return row.PR != 0
		})...)
	}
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
	s.statuses.Report(&st, s.poll.epicOf, len(s.running), s.ranks.Before)
	return st
}

// criticalPath answers for issue n. ready is false before a resync has
// published a wait graph, and listed is false when that graph lacks n.
func (s *Kindling) criticalPath(n int) (result status.CriticalPath, listed, ready bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.poll.waitGraph
	if g == nil {
		return result, false, false
	}
	id, listed := g.ID(n)
	if listed {
		result = s.statuses.CriticalPath(g, id, s.unworkedLocked)
	}
	return result, listed, true
}

// unworkedLocked classifies an issue on a critical path. The caller holds mu.
func (s *Kindling) unworkedLocked(i github.Issue, listed bool) (backlog.Unworked, bool) {
	onHold := listed && issue.Held(i, s.board.Listed(i.Number))
	return s.works.Classify(i, listed, listed && s.poll.selected[i.Number], false, onHold)
}

// requestResync starts a resync that the maintainer asked for, without waiting
// for it.
func (s *Kindling) requestResync(ctx context.Context) {
	// Asked for by the maintainer, so every ready issue is looked at.
	s.mu.Lock()
	s.revisit.SweepNext()
	s.mu.Unlock()
	go s.resync(context.WithoutCancel(ctx))
}

// requestReload reloads the configuration and, once it is in force, starts a
// resync under it.
func (s *Kindling) requestReload(ctx context.Context) error {
	if err := s.Reload(); err != nil {
		return err
	}
	go s.resync(context.WithoutCancel(ctx))
	return nil
}

func (s *Kindling) apiBackend() api.Backend {
	return api.Backend{
		Repo:         s.gh.Repo,
		Snapshot:     s.snapshot,
		CriticalPath: s.criticalPath,
		Issue:        s.gh.Issue,
		Resync:       s.requestResync,
		Reload:       s.requestReload,
		Log:          s.log,
	}
}
