package control

import (
	"context"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/control/window"
	"github.com/katl-dev/orchestrator/review/spread"
)

// windowJob is a repository slot claimant, never an issue number or queue item.
const windowJob = gitws.RepositoryDir

func (s *Kindling) startSpreadWindow(ctx context.Context) {
	if len(s.config().Roles[config.RoleArchitecture].Profiles) == 0 {
		return
	}
	s.mu.Lock()
	if !s.life.admits() || s.windowBusy || ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.windowBusy = true
	s.inflight.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.inflight.Done()
		defer func() {
			s.mu.Lock()
			s.windowBusy = false
			s.mu.Unlock()
		}()
		if err := s.windowController().Reconcile(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("reconcile spread window", "err", err)
		}
	}()
}

// spreadRow is the stored spread document.
func (s *Kindling) spreadRow() store.SpreadRow[window.Document] {
	return store.Spread(s.store, window.NewDocument)
}

func (s *Kindling) windowController() *window.Controller {
	return window.New(window.Deps{
		Config:  s.config,
		Base:    s.id.defaultRef,
		Branch:  func() string { return s.id.defaultBranch },
		Repo:    s.gh.Repo,
		Log:     s.log,
		Mirror:  s.ws,
		Store:   s.spreadRow(),
		Records: s.store,
		Tracker: s.gh,
		Trusts:  s.id.trusts,
		Filing:  s.filer,
		Borrow:  s.lendWindow,
	})
}

func (s *Kindling) lendWindow() (jobs.Context, func(string) func(), func()) {
	j := &attempt.Job{Issue: windowJob, Kind: "window-review", Started: time.Now(), Record: window.Launches{Store: s.spreadRow()}}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.window = j
	return s.attempts.Context(j), j.ShowStep, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.window = nil
	}
}

// unitRows reads the latest window's rows for the architectural review.
func (s *Kindling) unitRows() (string, []spread.Signal, func(spread.Key) int, bool, error) {
	doc, err := s.spreadRow().Load()
	if err != nil {
		return "", nil, nil, false, err
	}
	units, issueOf, found := doc.UnitRows(s.config().Architecture)
	return doc.Cursor, units, issueOf, found, nil
}
