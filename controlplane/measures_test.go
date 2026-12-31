package controlplane

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/measures"
)

func runMeasures(t *testing.T, loop *MeasuresLoop) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		loop.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

func settleMeasuredAttempt(t *testing.T, store *Store) AttemptRecord {
	t.Helper()
	ctx := t.Context()
	grant := grantAttempt(t, store, Grant{
		WorkItem: "A",
		Role:     "implementer",
		Profile:  "fixture/model/medium",
		Charged:  []int{7},
	})
	record, apply, err := store.EndAttempt(ctx, grant.ID, AttemptResult{Outcome: measures.OutcomeDone})
	if err != nil || !apply {
		t.Fatalf("end attempt = (%t, %v), want result to apply", apply, err)
	}
	if changed, err := store.SettleApplied(ctx, grant.ID); err != nil || !changed {
		t.Fatalf("settle attempt = (%t, %v), want change", changed, err)
	}
	return record
}

func waitForMeasures(t *testing.T, handler http.Handler, present, absent string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, httptest.NewRequestWithContext(ctx, http.MethodGet, "/metrics", nil))
		if res.Code != http.StatusOK {
			t.Fatalf("scrape = %d: %s", res.Code, res.Body)
		}
		body := res.Body.String()
		if strings.Contains(body, present) && (absent == "" || !strings.Contains(body, absent)) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("scrape never showed %q with %q absent:\n%s", present, absent, body)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

const (
	useful7dSeries = "katl_orchestrator_attempts{class=\"useful\",profile=\"fixture/model/medium\",role=\"implementer\",window=\"7d\"}"
	useful7d       = useful7dSeries + " 1\n"
	useful28d      = "katl_orchestrator_attempts{class=\"useful\",profile=\"fixture/model/medium\",role=\"implementer\",window=\"28d\"} 1\n"
)

func TestMeasuresRecomputeOnChanges(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "orchestrator.db"))
	exporter := measures.NewExporter()
	var merged atomic.Pointer[measures.MergedPR]
	loop, err := NewMeasuresLoop(store, exporter, func(context.Context) ([]measures.MergedPR, map[int]bool, error) {
		if pr := merged.Load(); pr != nil {
			return []measures.MergedPR{*pr}, map[int]bool{7: true}, nil
		}
		return nil, nil, nil
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The timer cannot account for either update within the scrape deadline.
	loop.interval = time.Hour
	runMeasures(t, loop)
	handler := exporter.Handler()
	waitForMeasures(t, handler, "# TYPE katl_orchestrator_inexact_attempts gauge", useful7d)

	settleMeasuredAttempt(t, store)
	const merged7d = "katl_orchestrator_merged_prs{window=\"7d\"} 1\n"
	waitForMeasures(t, handler, useful7d, merged7d)

	merged.Store(&measures.MergedPR{Number: 8, Issue: 7, Merged: time.Now()})
	loop.Changed()
	waitForMeasures(t, handler, merged7d, "")
}

// Reject dropping the last review series or freezing the budget while the
// review source waits for the tracker lock.
func TestMeasuresKeepReviewsOnSourceFailure(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "orchestrator.db"))
	exporter := measures.NewExporter()
	var unavailable atomic.Bool
	loop, err := NewMeasuresLoop(store, exporter, nil, nil, func(ctx context.Context) (measures.ReviewRecords, error) {
		if unavailable.Load() {
			<-ctx.Done()
			return measures.ReviewRecords{}, ctx.Err()
		}
		return measures.ReviewRecords{Sequences: []measures.ReviewSequence{{
			Issue:  7,
			PR:     8,
			End:    measures.ReviewMerged,
			Rounds: []measures.ReviewRound{{Generation: 2, Role: "reviewer", ReviewProfiles: measures.ReviewProfiles{Finder: "fixture/finder/high"}}},
		}}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	loop.interval = time.Hour
	loop.reviewTimeout = 25 * time.Millisecond
	runMeasures(t, loop)
	handler := exporter.Handler()
	const mergedReviews = `katl_orchestrator_review_sequences{by="finder",end="merged",profile="fixture/finder/high",role="reviewer"} 1` + "\n"
	waitForMeasures(t, handler, mergedReviews, useful7d)

	unavailable.Store(true)
	settleMeasuredAttempt(t, store)
	waitForMeasures(t, handler, useful7d, "")
	waitForMeasures(t, handler, mergedReviews, "")
}

func TestMeasuresTickAgesAnAttemptOutOfTheShortWindow(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "orchestrator.db"))
	record := settleMeasuredAttempt(t, store)
	exporter := measures.NewExporter()
	loop, err := NewMeasuresLoop(store, exporter, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	loop.interval = 25 * time.Millisecond
	var clock atomic.Int64
	first := record.Ended.Add(time.Second)
	clock.Store(first.UnixNano())
	loop.now = func() time.Time { return time.Unix(0, clock.Load()) }
	runMeasures(t, loop)
	handler := exporter.Handler()
	waitForMeasures(t, handler, useful7d, "")

	// With no store write or explicit notification, only a tick can age it out.
	clock.Store(first.Add(8 * 24 * time.Hour).UnixNano())
	waitForMeasures(t, handler, useful28d, useful7dSeries)
}

// Runner measurements update on sync, including after a runner restart
// resets its cumulative count and a later sync clears its disk status.
func TestMeasuresRecomputeRunnerMetrics(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "orchestrator.db"))
	exporter := measures.NewExporter()
	loop, err := NewMeasuresLoop(store, exporter, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	loop.interval = time.Hour
	runMeasures(t, loop)
	handler := exporter.Handler()
	leases := NewLeases(store, LeaseConfig{})

	const failures = "katl_orchestrator_runner_removal_failures{runner=\"a\"}"
	const trash = "katl_orchestrator_runner_disk_bytes{owner=\"trash\",runner=\"a\"}"
	const orphans = "katl_orchestrator_runner_disk_orphans{owner=\"work_item\",runner=\"a\"}"
	const matches = "katl_orchestrator_runner_credential_matches{runner=\"a\",where=\"result\"}"
	syncRunner(t, leases, "a", SyncReport{})
	waitForMeasures(t, handler, failures+" 0\n", "")

	syncRunner(t, leases, "a", SyncReport{
		RemovalFailures:   []RemovalFailure{{Path: "/runner/trash/work-123", Reason: "permission denied"}},
		DiskBytes:         map[string]int64{"trash": 4096},
		DiskOrphans:       map[string]int64{"work_item": 3},
		CredentialMatches: map[string]int64{"result": 2},
	})
	waitForMeasures(t, handler, failures+" 1\n", "")
	waitForMeasures(t, handler, trash+" 4096\n", "")
	waitForMeasures(t, handler, orphans+" 3\n", "")
	waitForMeasures(t, handler, "# TYPE katl_orchestrator_runner_disk_orphans counter\n", "")
	waitForMeasures(t, handler, matches+" 2\n", "")
	waitForMeasures(t, handler, "# TYPE katl_orchestrator_runner_credential_matches counter\n", "")

	syncRunner(t, leases, "a", SyncReport{
		CredentialMatches: map[string]int64{"result": 0},
		DiskOrphans:       map[string]int64{"work_item": 0},
	})
	waitForMeasures(t, handler, matches+" 0\n", "")
	waitForMeasures(t, handler, orphans+" 0\n", "")

	syncRunner(t, leases, "a", SyncReport{})
	waitForMeasures(t, handler, failures+" 0\n", trash)
}
