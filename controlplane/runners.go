package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/internal/buildidentity"
)

const (
	runnerHealthy = "healthy"
	runnerLost    = "lost"
)

type runnerRecord struct {
	Name                       string         `json:"name"`
	Build                      string         `json:"build"`
	Labels                     []string       `json:"labels"`
	FreeSlots                  map[string]int `json:"free_slots"`
	TotalSlots                 map[string]int `json:"total_slots,omitempty"`
	BuildQueued                bool           `json:"build_queued"`
	LastSync                   time.Time      `json:"last_sync"`
	SupportsScreenedWorldCalls bool           `json:"supports_screened_world_calls,omitempty"`
	// EnvironmentError is the runner's report that its default-branch shell
	// does not realise. While it is set, no runner of the same system is leased work.
	EnvironmentError string `json:"environment_error,omitempty"`
	// Present while the runner reports the removal-failed condition.
	RemovalFailures   []RemovalFailure `json:"removal_failures,omitempty"`
	DiskBytes         map[string]int64 `json:"disk_bytes,omitempty"`
	DiskOrphans       map[string]int64 `json:"disk_orphans,omitempty"`
	CredentialMatches map[string]int64 `json:"credential_matches,omitempty"`
}

// RunnerBuild is the latest sync observation, including whether the runner
// is still considered healthy. It does not identify any past lease.
type RunnerBuild struct {
	Name     string
	Build    string
	Labels   []string
	LastSync time.Time
	Healthy  bool
}

// RunnerBuilds reads current runner registrations. A replacement grant must
// still use the build reported on the sync that receives the lease.
func (s *Store) RunnerBuilds(ctx context.Context) ([]RunnerBuild, error) {
	keys, err := s.List(ctx, Runner)
	if err != nil {
		return nil, err
	}
	var builds []RunnerBuild
	for _, key := range keys {
		resource, err := s.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		if resource.Revision == 0 {
			continue
		}
		var record runnerRecord
		if err := json.Unmarshal(resource.Data, &record); err != nil {
			return nil, fmt.Errorf("decode runner %q: %w", key.ID, err)
		}
		builds = append(builds, RunnerBuild{
			Name:     key.ID,
			Build:    buildidentity.Normalize(record.Build),
			Labels:   record.Labels,
			LastSync: record.LastSync,
			Healthy:  resource.Phase == runnerHealthy,
		})
	}
	return builds, nil
}

// RemovalFailure describes a tree the runner has not been able to remove.
type RemovalFailure struct {
	Path      string   `json:"path"`
	Reason    string   `json:"reason"`
	Leftovers []string `json:"leftovers,omitempty"`
}

func (l *Leases) register(ctx context.Context, record runnerRecord) error {
	key := Key{Kind: Runner, ID: record.Name}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	for range 3 {
		resource, err := l.store.Get(ctx, key)
		if err != nil {
			return err
		}
		change := Change{ExpectedRevision: resource.Revision, Phase: runnerHealthy, Data: data, Cause: "sync"}
		if resource.Revision == 0 {
			change.Cause = "registered"
		}
		// Store.Write skips identical snapshots and fences a stale revision.
		if _, err := l.store.Write(ctx, key, change); !errors.Is(err, ErrConflict) {
			return err
		}
	}
	return ErrConflict
}

func (l *Leases) deadline(record AttemptRecord) time.Time {
	return latestTime(l.start, latestTime(record.Granted, record.Renewed)).Add(record.Grace)
}

func latestTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// NewRunnerController reconciles runner health and their open leases.
func NewRunnerController(store *Store, leases *Leases) (*Controller, error) {
	return NewController(store, Runner, 30*time.Second, leases.ReconcileRunner)
}

// ReconcileRunner marks an absent runner lost and expires attempts at their own deadlines.
func (l *Leases) ReconcileRunner(ctx context.Context, key Key) (time.Duration, error) {
	// The snapshot and expiry must be ordered against Sync's renewals.
	l.mu.Lock()
	defer l.mu.Unlock()

	resource, err := l.store.Get(ctx, key)
	if err != nil || resource.Revision == 0 {
		return 0, err
	}
	var record runnerRecord
	if err := json.Unmarshal(resource.Data, &record); err != nil {
		return 0, fmt.Errorf("decode runner %q: %w", key.ID, err)
	}
	now := l.cfg.Now()
	var after time.Duration
	if resource.Phase == runnerHealthy {
		after = latestTime(l.start, record.LastSync).Add(l.cfg.LostAfter).Sub(now)
		if after <= 0 {
			// A repeated reconcile sees the lost phase and skips the write.
			if _, err := l.store.Write(ctx, key, Change{
				ExpectedRevision: resource.Revision,
				Phase:            runnerLost,
				Data:             resource.Data,
				Cause:            fmt.Sprintf("no sync within %s", l.cfg.LostAfter),
			}); err != nil {
				return 0, err
			}
			after = 0
		}
	}

	attempts, err := l.store.openAttempts(ctx, key.ID)
	if err != nil {
		return 0, err
	}
	for _, attempt := range attempts {
		left := l.deadline(attempt).Sub(now)
		if left <= 0 {
			if _, err := l.store.ExpireAttempt(ctx, attempt.ID); err != nil {
				return 0, err
			}
		} else if after == 0 || left < after {
			after = left
		}
	}
	return after, nil
}

// systemLabelPrefix starts the label by which a runner advertises its Nix system.
const systemLabelPrefix = "system/"

func (l *Leases) healthyRunners(ctx context.Context) ([]runnerRecord, error) {
	keys, err := l.store.List(ctx, Runner)
	if err != nil {
		return nil, err
	}
	var runners []runnerRecord
	for _, key := range keys {
		resource, err := l.store.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		if resource.Phase != runnerHealthy {
			continue
		}
		var record runnerRecord
		if err := json.Unmarshal(resource.Data, &record); err != nil {
			return nil, fmt.Errorf("decode runner %q: %w", key.ID, err)
		}
		runners = append(runners, record)
	}
	return runners, nil
}

// environmentHeld reports whether a healthy runner reports that its
// default-branch shell does not realise, for a system among labels. A runner
// that is lost or reports no error lifts its hold.
func environmentHeld(runners []runnerRecord, labels []string) bool {
	for _, record := range runners {
		if record.EnvironmentError != "" && slices.ContainsFunc(labels, func(label string) bool {
			return strings.HasPrefix(label, systemLabelPrefix) && slices.Contains(record.Labels, label)
		}) {
			return true
		}
	}
	return false
}

// hasAlternativeRunner prefers a healthy, capable runner even when it is busy.
func hasAlternativeRunner(runners []runnerRecord, job Job) bool {
	for _, record := range runners {
		if !slices.Contains(job.AvoidRunners, record.Name) &&
			job.fits(record.Labels, record.TotalSlots, false, record.SupportsScreenedWorldCalls) &&
			record.EnvironmentError == "" && !environmentHeld(runners, record.Labels) {
			return true
		}
	}
	return false
}
