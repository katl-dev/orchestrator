package controlplane

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/katl-dev/orchestrator/measures"
)

// MeasuresLoop recomputes budget measures on attempt, pull request and issue
// changes, and at least every five minutes as the reporting windows move.
type MeasuresLoop struct {
	store    *Store
	exporter *measures.Exporter
	github   func(context.Context) ([]measures.MergedPR, map[int]bool, error)
	interval time.Duration
	now      func() time.Time
	wake     chan struct{}
}

// NewMeasuresLoop uses github to read merged PRs and closed issues, if supplied.
func NewMeasuresLoop(store *Store, exporter *measures.Exporter, github func(context.Context) ([]measures.MergedPR, map[int]bool, error)) (*MeasuresLoop, error) {
	if store == nil || exporter == nil {
		return nil, errors.New("budget measures require a store and exporter")
	}
	return &MeasuresLoop{
		store: store, exporter: exporter, github: github,
		interval: 5 * time.Minute, now: time.Now, wake: make(chan struct{}, 1),
	}, nil
}

// Changed schedules a recompute after a pull request or issue change.
func (m *MeasuresLoop) Changed() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Run updates the exporter until ctx is canceled. Run one loop per exporter.
func (m *MeasuresLoop) Run(ctx context.Context) {
	unsubscribe := m.store.Subscribe(func(key Key) {
		if key.Kind == Attempt {
			m.Changed()
		}
	})
	defer unsubscribe()

	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		// The first read covers commits made before the subscription.
		if err := m.recompute(ctx); err != nil && ctx.Err() == nil {
			slog.Error("recompute budget measures", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
		case <-ticker.C:
		}
	}
}

func (m *MeasuresLoop) recompute(ctx context.Context) error {
	attempts, err := m.store.measureAttempts(ctx)
	if err != nil {
		return err
	}
	records := measures.Records{Attempts: attempts}
	if m.github != nil {
		records.MergedPRs, records.Closed, err = m.github(ctx)
		if err != nil {
			return err
		}
	}
	return m.exporter.Update(records, m.now())
}
