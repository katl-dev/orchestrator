package measures

import (
	"cmp"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/katl-dev/orchestrator/deploy/grafana"
)

type descriptor struct {
	*prometheus.Desc
	name   string
	labels []string
}

func desc(name, help string, labels ...string) *descriptor {
	return &descriptor{
		Desc:   prometheus.NewDesc("katl_orchestrator_"+name, help, labels, nil),
		name:   name,
		labels: labels,
	}
}

// InexactAttemptsGauge counts attempts by figure and reason.
const InexactAttemptsGauge = "inexact_attempts"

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
	inexactDesc              = desc(InexactAttemptsGauge, "Inexact attempts among those the figure summed.", "figure", "window", "pr", "reason")

	runnerRemovalFailuresDesc   = desc("runner_removal_failures", "Trees the runner could not remove.", "runner")
	runnerDiskBytesDesc         = desc("runner_disk_bytes", "Allocated bytes reported by the runner, by owner kind.", "runner", "owner")
	runnerDiskOrphansDesc       = desc("runner_disk_orphans", "Orphaned directories claimed by the runner, by owner kind.", "runner", "owner")
	runnerCredentialMatchesDesc = desc("runner_credential_matches", "Model sign-in matches reported by the runner, by boundary.", "runner", "where")

	descs = []*descriptor{
		mergedHeadsDesc,
		readyToMergedDesc,
		mergeEnqueuesDesc,
		mergeRemovalsDesc,
		prDollarsDesc,
		mergedPRsDesc,
		mergedPRDollarsDesc,
		spendDollarsDesc,
		attemptsDesc,
		chargedDollarsDesc,
		cacheReadDesc,
		cacheWriteDesc,
		compactionsDesc,
		compactionObservedDesc,
		startupDollarsDesc,
		startupCohortDollarsDesc,
		reloadDollarsDesc,
		reloadCohortDollarsDesc,
		inexactDesc,
		runnerRemovalFailuresDesc,
		runnerDiskBytesDesc,
		runnerDiskOrphansDesc,
		runnerCredentialMatchesDesc,
	}
)

// Exporter serves the last computed figures. A series that is no
// longer computed disappears.
type Exporter struct {
	registry *prometheus.Registry

	mu      sync.Mutex
	figures Figures
	runners []Runner
	ready   bool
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
	e.ready = true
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
		ch <- d.Desc
	}
	for _, d := range reviewDescs {
		ch <- d.Desc
	}
}

// Collect implements prometheus.Collector.
func (e *Exporter) Collect(ch chan<- prometheus.Metric) {
	e.mu.Lock()
	f, runners := e.figures, e.runners // Update replaces these snapshots.
	e.mu.Unlock()

	gauge := func(d *descriptor, value float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d.Desc, prometheus.GaugeValue, value, labels...)
	}
	collectReviews(f.Reviews, gauge)
	for _, runner := range runners {
		gauge(runnerRemovalFailuresDesc, float64(runner.RemovalFailures), runner.Name)
		for owner, bytes := range runner.DiskBytes {
			gauge(runnerDiskBytesDesc, float64(bytes), runner.Name, owner)
		}
		for owner, count := range runner.DiskOrphans {
			ch <- prometheus.MustNewConstMetric(runnerDiskOrphansDesc.Desc, prometheus.CounterValue, float64(count), runner.Name, owner)
		}
		for where, count := range runner.CredentialMatches {
			ch <- prometheus.MustNewConstMetric(runnerCredentialMatchesDesc.Desc, prometheus.CounterValue, float64(count), runner.Name, where)
		}
	}
	for k, v := range f.PRDollars {
		gauge(prDollarsDesc, v, strconv.Itoa(k.PR), strconv.Itoa(k.Issue), k.Role)
	}
	for k, v := range f.Inexact {
		if k.Figure == FigurePRDollars {
			gauge(inexactDesc, float64(v), string(k.Figure), string(k.Window), strconv.Itoa(k.PR), string(k.Reason))
		}
	}
	f.windowed(gauge)
}

// Sample is a windowed gauge with its unprefixed name and labels.
type Sample struct {
	Name   string
	Labels map[string]string
	Value  float64
}

// Windowed returns the last computed windowed figures, if any, in window,
// gauge and label order. The returned samples belong to the caller.
func (e *Exporter) Windowed() ([]Sample, bool) {
	e.mu.Lock()
	f, ready := e.figures, e.ready // Update replaces the snapshot.
	e.mu.Unlock()
	if !ready {
		return nil, false
	}

	type group struct {
		window Window
		gauge  *descriptor
	}
	groups := make(map[group][]Sample)
	f.windowed(func(d *descriptor, value float64, labels ...string) {
		sample := Sample{Name: d.name, Labels: make(map[string]string, len(labels)), Value: value}
		for i, name := range d.labels {
			sample.Labels[name] = labels[i]
		}
		key := group{Window(sample.Labels["window"]), d}
		groups[key] = append(groups[key], sample)
	})

	var samples []Sample
	for _, window := range windows {
		for _, gauge := range descs {
			rows := groups[group{window.name, gauge}]
			slices.SortFunc(rows, func(a, b Sample) int {
				for _, label := range gauge.labels {
					if order := cmp.Compare(a.Labels[label], b.Labels[label]); order != 0 {
						return order
					}
				}
				return 0
			})
			samples = append(samples, rows...)
		}
	}
	return samples, true
}

func (f Figures) windowed(gauge func(*descriptor, float64, ...string)) {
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
		if k.Figure != FigurePRDollars {
			gauge(inexactDesc, float64(v), string(k.Figure), string(k.Window), "", string(k.Reason))
		}
	}
}
