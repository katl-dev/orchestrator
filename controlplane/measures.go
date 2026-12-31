package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/katl-dev/orchestrator/measures"
)

// MeasuresLoop recomputes measures on attempt, runner, pull request and
// issue changes, and at least every five minutes as the reporting windows move.
type MeasuresLoop struct {
	store         *Store
	exporter      *measures.Exporter
	github        func(context.Context) ([]measures.MergedPR, map[int]bool, error)
	mergeHeads    func(context.Context) ([]measures.MergeHead, error)
	reviews       func(context.Context) (measures.ReviewRecords, error)
	lastReviews   measures.ReviewRecords
	reviewTimeout time.Duration
	interval      time.Duration
	now           func() time.Time
	wake          chan struct{}
}

// NewMeasuresLoop reads GitHub facts, local merge records and review records when their sources are supplied.
func NewMeasuresLoop(store *Store, exporter *measures.Exporter, github func(context.Context) ([]measures.MergedPR, map[int]bool, error), mergeHeads func(context.Context) ([]measures.MergeHead, error), reviews func(context.Context) (measures.ReviewRecords, error)) (*MeasuresLoop, error) {
	if store == nil || exporter == nil {
		return nil, errors.New("budget measures require a store and exporter")
	}
	return &MeasuresLoop{
		store:         store,
		exporter:      exporter,
		github:        github,
		mergeHeads:    mergeHeads,
		reviews:       reviews,
		reviewTimeout: 5 * time.Second,
		interval:      5 * time.Minute,
		now:           time.Now,
		wake:          make(chan struct{}, 1),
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
		if key.Kind == Attempt || key.Kind == Runner || key.Kind == Merge ||
			m.reviews != nil && (key.Kind == Review || key.Kind == Decision) {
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
	keys, err := m.store.List(ctx, Runner)
	if err != nil {
		return err
	}
	for _, key := range keys {
		resource, err := m.store.Get(ctx, key)
		if err != nil {
			return err
		}
		if resource.Revision == 0 {
			continue
		}
		var runner runnerRecord
		if err := json.Unmarshal(resource.Data, &runner); err != nil {
			return fmt.Errorf("decode runner %q: %w", key.ID, err)
		}
		records.Runners = append(records.Runners, measures.Runner{
			Name:              key.ID,
			RemovalFailures:   len(runner.RemovalFailures),
			DiskBytes:         runner.DiskBytes,
			CredentialMatches: runner.CredentialMatches,
			DiskOrphans:       runner.DiskOrphans,
		})
	}
	if m.github != nil {
		records.MergedPRs, records.Closed, err = m.github(ctx)
		if err != nil {
			return err
		}
	}
	if m.mergeHeads != nil {
		records.MergeHeads, err = m.mergeHeads(ctx)
		if err != nil {
			return err
		}
	}
	if m.reviews != nil {
		// A tracker refresh can hold the corpus lock while paging GitHub.
		reviewCtx, cancel := context.WithTimeout(ctx, m.reviewTimeout)
		reviews, err := m.reviews(reviewCtx)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				slog.WarnContext(ctx, "read review measures", "error", err)
			}
		} else {
			m.lastReviews = reviews
		}
		records.Reviews = m.lastReviews
	}
	return m.exporter.Update(records, m.now())
}
