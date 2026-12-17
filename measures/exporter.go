package measures

import (
	"maps"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/katl-dev/orchestrator/deploy/grafana"
)

func desc(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc("katl_orchestrator_"+name, help, labels, nil)
}

var (
	mergedHeadsDesc          = desc("merged_heads", "Heads merged in the window.", "window")
	readyToMergedDesc        = desc("merge_ready_to_merged_seconds", "Total seconds from readiness to merge for heads merged in the window.", "window")
	mergeEnqueuesDesc        = desc("merge_enqueues", "Enqueues of heads merged in the window.", "window")
	mergeRemovalsDesc        = desc("merge_queue_removals", "Queue removals observed in the window.", "window", "reason", "verdict")
	prDollarsDesc            = desc("pr_dollars", "Dollars of a PR merged in 28 days, by role.", "pr", "issue", "role")
	mergedPRsDesc            = desc("merged_prs", "PRs merged in the window.", "window")
	mergedPRDollarsDesc      = desc("merged_pr_dollars", "Dollars of the PRs merged in the window.", "window", "role")
	spendDollarsDesc         = desc("spend_dollars", "Spend of the attempts that ended in the window.", "window", "role", "class")
	attemptsDesc             = desc("attempts", "Attempts that ended in the window.", "window", "role", "profile", "class")
	chargedDollarsDesc       = desc("charged_dollars", "Spend in the window by what it was spent toward.", "window", "charge")
	cacheReadDesc            = desc("cache_read_tokens", "Cache-read tokens.", "window", "role", "profile")
	cacheWriteDesc           = desc("cache_write_tokens", "Cache-write tokens of every retention.", "window", "role", "profile")
	compactionsDesc          = desc("compactions", "Compactions of attempts whose compactions were observed.", "window", "role", "profile")
	compactionObservedDesc   = desc("compaction_observed_attempts", "Attempts whose compactions were observed.", "window", "role", "profile")
	startupDollarsDesc       = desc("startup_dollars", "Startup dollars of the startup cohort.", "window", "role")
	startupCohortDollarsDesc = desc("startup_cohort_dollars", "Spend of the startup cohort.", "window", "role")
	reloadDollarsDesc        = desc("reload_dollars", "Reload dollars of the reload cohort.", "window", "role", "kind")
	reloadCohortDollarsDesc  = desc("reload_cohort_dollars", "Spend of the reload cohort.", "window", "role")
	inexactDesc              = desc("inexact_attempts", "Inexact attempts among those the figure summed.", "figure", "window", "pr", "reason")

	runnerRemovalFailuresDesc   = desc("runner_removal_failures", "Trees the runner could not remove.", "runner")
	runnerDiskBytesDesc         = desc("runner_disk_bytes", "Allocated bytes reported by the runner, by owner kind.", "runner", "owner")
	runnerDiskOrphansDesc       = desc("runner_disk_orphans", "Orphaned directories claimed by the runner, by owner kind.", "runner", "owner")
	runnerCredentialMatchesDesc = desc("runner_credential_matches", "Model sign-in matches reported by the runner, by boundary.", "runner", "where")

	descs = []*prometheus.Desc{
		mergedHeadsDesc, readyToMergedDesc, mergeEnqueuesDesc, mergeRemovalsDesc,
		prDollarsDesc, mergedPRsDesc, mergedPRDollarsDesc, spendDollarsDesc, attemptsDesc,
		chargedDollarsDesc, cacheReadDesc, cacheWriteDesc, compactionsDesc, compactionObservedDesc,
		startupDollarsDesc, startupCohortDollarsDesc, reloadDollarsDesc, reloadCohortDollarsDesc, inexactDesc,
		runnerRemovalFailuresDesc, runnerDiskBytesDesc, runnerDiskOrphansDesc, runnerCredentialMatchesDesc,
	}
)

// Exporter serves the last computed figures. A series that is no
// longer computed disappears.
type Exporter struct {
	registry *prometheus.Registry

	mu      sync.Mutex
	figures Figures
	runners []Runner
}

// NewExporter returns an exporter that has no series until its first Update.
func NewExporter() *Exporter {
	e := &Exporter{registry: prometheus.NewRegistry()}
	e.registry.MustRegister(e)
	return e
}

// Update recomputes the figures. On an error the previous figures stay.
func (e *Exporter) Update(r Records, now time.Time) error {
	figures, err := Compute(r, now)
	if err != nil {
		return err
	}
	runners := make([]Runner, 0, len(r.Runners))
	for _, runner := range r.Runners {
		runner.DiskBytes = maps.Clone(runner.DiskBytes)
		runner.DiskOrphans = maps.Clone(runner.DiskOrphans)
		runner.CredentialMatches = maps.Clone(runner.CredentialMatches)
		runners = append(runners, runner)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.figures = figures
	e.runners = runners
	return nil
}

// Handler serves the metrics and the dashboard written against them, for a
// listener of their own.
func (e *Exporter) Handler() http.Handler {
	metrics := promhttp.HandlerFor(e.registry, promhttp.HandlerOpts{})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/metrics":
			metrics.ServeHTTP(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/grafana/measures.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(grafana.Measures()) // a failed write is the client's loss
		default:
			http.NotFound(w, r)
		}
	})
}

// Describe implements prometheus.Collector.
func (e *Exporter) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range descs {
		ch <- d
	}
}

// Collect implements prometheus.Collector.
func (e *Exporter) Collect(ch chan<- prometheus.Metric) {
	e.mu.Lock()
	f, runners := e.figures, e.runners // Update replaces these snapshots.
	e.mu.Unlock()

	gauge := func(d *prometheus.Desc, value float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, value, labels...)
	}
	for _, runner := range runners {
		gauge(runnerRemovalFailuresDesc, float64(runner.RemovalFailures), runner.Name)
		for owner, bytes := range runner.DiskBytes {
			gauge(runnerDiskBytesDesc, float64(bytes), runner.Name, owner)
		}
		for owner, count := range runner.DiskOrphans {
			ch <- prometheus.MustNewConstMetric(runnerDiskOrphansDesc, prometheus.CounterValue, float64(count), runner.Name, owner)
		}
		for where, count := range runner.CredentialMatches {
			ch <- prometheus.MustNewConstMetric(runnerCredentialMatchesDesc, prometheus.CounterValue, float64(count), runner.Name, where)
		}
	}
	for k, v := range f.PRDollars {
		gauge(prDollarsDesc, v, strconv.Itoa(k.PR), strconv.Itoa(k.Issue), k.Role)
	}
	for window, figure := range f.MergeHeads {
		gauge(mergedHeadsDesc, float64(figure.Heads), string(window))
		gauge(readyToMergedDesc, figure.ReadySeconds, string(window))
		gauge(mergeEnqueuesDesc, float64(figure.Enqueues), string(window))
	}
	for key, count := range f.QueueRemovals {
		gauge(mergeRemovalsDesc, float64(count), string(key.Window), key.Reason, key.Verdict)
	}
	for k, v := range f.MergedPRs {
		gauge(mergedPRsDesc, float64(v), string(k))
	}
	for k, v := range f.MergedPRDollars {
		gauge(mergedPRDollarsDesc, v, string(k.Window), k.Role)
	}
	for k, v := range f.SpendDollars {
		gauge(spendDollarsDesc, v, string(k.Window), k.Role, string(k.Class))
	}
	for k, v := range f.Attempts {
		gauge(attemptsDesc, float64(v), string(k.Window), k.Role, k.Profile, string(k.Class))
	}
	for k, v := range f.ChargedDollars {
		gauge(chargedDollarsDesc, v, string(k.Window), string(k.Charge))
	}
	for k, v := range f.CacheReadTokens {
		gauge(cacheReadDesc, float64(v), string(k.Window), k.Role, k.Profile)
	}
	for k, v := range f.CacheWriteTokens {
		gauge(cacheWriteDesc, float64(v), string(k.Window), k.Role, k.Profile)
	}
	for k, v := range f.Compactions {
		gauge(compactionsDesc, float64(v), string(k.Window), k.Role, k.Profile)
	}
	for k, v := range f.CompactionObserved {
		gauge(compactionObservedDesc, float64(v), string(k.Window), k.Role, k.Profile)
	}
	for k, v := range f.StartupDollars {
		gauge(startupDollarsDesc, v, string(k.Window), k.Role)
	}
	for k, v := range f.StartupCohortDollars {
		gauge(startupCohortDollarsDesc, v, string(k.Window), k.Role)
	}
	for k, v := range f.ReloadDollars {
		gauge(reloadDollarsDesc, v, string(k.Window), k.Role, string(k.Kind))
	}
	for k, v := range f.ReloadCohortDollars {
		gauge(reloadCohortDollarsDesc, v, string(k.Window), k.Role)
	}
	for k, v := range f.Inexact {
		pr := ""
		if k.Figure == FigurePRDollars {
			pr = strconv.Itoa(k.PR)
		}
		gauge(inexactDesc, float64(v), string(k.Figure), string(k.Window), pr, string(k.Reason))
	}
}
