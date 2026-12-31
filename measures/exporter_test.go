package measures_test

import (
	"encoding/json"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/measures"
)

// Dropped gauges or swapped labels must break parity with the metrics listener.
func TestWindowed(t *testing.T) {
	exporter := measures.NewExporter()
	if _, ready := exporter.Windowed(); ready {
		t.Fatal("figures are ready before Update")
	}
	bad := measures.Records{Attempts: []measures.Attempt{{ID: "invalid"}}}
	if err := exporter.Update(bad, now); err == nil {
		t.Fatal("invalid input was accepted")
	}
	if _, ready := exporter.Windowed(); ready {
		t.Fatal("failed first Update made figures ready")
	}

	records := exampleRecords()
	records.MergeHeads = []measures.MergeHead{{
		Number:   510,
		Ready:    now.Add(-2 * time.Hour),
		Merged:   now.Add(-time.Hour),
		Enqueues: 1,
		Removals: []measures.QueueRemoval{{At: now.Add(-2 * time.Hour), Reason: "failed_checks", Verdict: "flake"}},
	}}
	if err := exporter.Update(records, now); err != nil {
		t.Fatal(err)
	}
	view, ready := exporter.Windowed()
	if !ready || len(view) == 0 {
		t.Fatal("successful Update did not publish figures")
	}
	scraped := scrape(t, exporter)
	scraped = slices.DeleteFunc(scraped, func(s sample) bool { return s.labels["window"] == "" })
	assertMatchesScrape := func(view []measures.Sample) {
		t.Helper()
		if len(view) != len(scraped) {
			t.Fatalf("got %d windowed samples, want %d from metrics", len(view), len(scraped))
		}
		for _, s := range scraped {
			name := strings.TrimPrefix(s.name, "katl_orchestrator_")
			value, err := strconv.ParseFloat(s.value, 64)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(view, func(row measures.Sample) bool {
				return row.Name == name && maps.Equal(row.Labels, s.labels) && row.Value == value
			}) {
				t.Errorf("windowed samples are missing %s %v = %g", name, s.labels, value)
			}
		}
	}
	assertMatchesScrape(view)
	if err := exporter.Update(bad, now); err == nil {
		t.Fatal("invalid replacement was accepted")
	}
	unchanged, ready := exporter.Windowed()
	if !ready {
		t.Fatal("failed Update discarded the successful computation")
	}
	if !reflect.DeepEqual(view, unchanged) {
		t.Fatal("failed Update changed the samples or their order")
	}
	unchanged[0].Labels["window"] = "modified"
	unmodified, _ := exporter.Windowed()
	assertMatchesScrape(unmodified)

	if err := exporter.Update(measures.Records{}, now); err != nil {
		t.Fatal(err)
	}
	assertMatchesScrape(view)
}

// Rejects counting enqueues from unmerged heads and putting removals in the
// window of the merge instead of the window in which they were observed.
func TestMergeQueueMeasures(t *testing.T) {
	exporter := measures.NewExporter()
	merged := now.Add(-time.Hour)
	recent := now.Add(-2 * time.Hour)
	older := now.Add(-8 * 24 * time.Hour)
	err := exporter.Update(measures.Records{MergeHeads: []measures.MergeHead{
		{
			Number:   1,
			Ready:    merged.Add(-time.Minute),
			Merged:   merged,
			Enqueues: 2,
			Removals: []measures.QueueRemoval{
				{At: recent, Reason: "failed_checks", Verdict: "flake"},
				{At: older, Reason: "failed_checks", Verdict: "flake"},
			},
		},
		{Number: 2, Ready: older.Add(-2 * time.Minute), Merged: older, Enqueues: 1},
		{
			Number:   3,
			Ready:    recent,
			Enqueues: 4,
			Removals: []measures.QueueRemoval{
				{At: recent, Reason: "checks_timed_out"},
				{At: recent, Reason: "failed_checks", Verdict: "real"},
			},
		},
	}}, now)
	if err != nil {
		t.Fatal(err)
	}
	samples := scrape(t, exporter)
	for _, tc := range []struct {
		metric, window, reason, verdict string
		want                            float64
	}{
		{"merged_heads", "7d", "", "", 1},
		{"merged_heads", "28d", "", "", 2},
		{"merge_ready_to_merged_seconds", "7d", "", "", 60},
		{"merge_ready_to_merged_seconds", "28d", "", "", 180},
		{"merge_enqueues", "7d", "", "", 2},
		{"merge_enqueues", "28d", "", "", 3},
		{"merge_queue_removals", "7d", "failed_checks", "flake", 1},
		{"merge_queue_removals", "28d", "failed_checks", "flake", 2},
		{"merge_queue_removals", "7d", "failed_checks", "real", 1},
		{"merge_queue_removals", "7d", "checks_timed_out", "", 1},
	} {
		labels := map[string]string{"window": tc.window}
		if tc.reason != "" {
			labels["reason"], labels["verdict"] = tc.reason, tc.verdict
		}
		if got, count := sum(t, samples, tc.metric, labels); got != tc.want || count != 1 {
			t.Errorf("%s %v = %g across %d samples, want %g across one", tc.metric, labels, got, count, tc.want)
		}
	}
}

type sample struct {
	name   string
	labels map[string]string
	value  string
}

func get(t *testing.T, e *measures.Exporter, path string) (int, string, string) {
	t.Helper()
	recorder := httptest.NewRecorder()
	e.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	return recorder.Code, recorder.Header().Get("Content-Type"), recorder.Body.String()
}

var (
	sampleLine = regexp.MustCompile(`^(\w+)\{(.*)\} (\S+)$`)
	labelPair  = regexp.MustCompile(`(\w+)="([^"]*)"`)
)

func scrape(t *testing.T, e *measures.Exporter) []sample {
	t.Helper()
	status, _, body := get(t, e, "/metrics")
	if status != http.StatusOK {
		t.Fatalf("scrape status %d: %s", status, body)
	}
	var samples []sample
	for _, line := range strings.Split(body, "\n") {
		if match := sampleLine.FindStringSubmatch(line); match != nil {
			s := sample{name: match[1], labels: map[string]string{}, value: match[3]}
			for _, pair := range labelPair.FindAllStringSubmatch(match[2], -1) {
				s.labels[pair[1]] = pair[2]
			}
			samples = append(samples, s)
		}
	}
	return samples
}

// sum adds the series of a gauge that have the given labels, and counts them.
func sum(t *testing.T, samples []sample, gauge string, labels map[string]string) (float64, int) {
	t.Helper()
	var total float64
	var count int
next:
	for _, s := range samples {
		if s.name != "katl_orchestrator_"+gauge {
			continue
		}
		for name, value := range labels {
			if s.labels[name] != value {
				continue next
			}
		}
		var value float64
		if err := json.Unmarshal([]byte(s.value), &value); err != nil {
			t.Fatal(err)
		}
		total += value
		count++
	}
	return total, count
}

func TestWorkedExample(t *testing.T) {
	exporter := measures.NewExporter()
	if err := exporter.Update(exampleRecords(), now); err != nil {
		t.Fatal(err)
	}
	samples := scrape(t, exporter)

	type labels = map[string]string
	pr := func(role string) labels { return labels{"pr": "510", "issue": "500", "role": role} }
	week := func(more ...string) labels {
		l := labels{"window": "7d"}
		for i := 0; i < len(more); i += 2 {
			l[more[i]] = more[i+1]
		}
		return l
	}
	for _, tc := range []struct {
		gauge  string
		labels labels
		want   float64
	}{
		{"pr_dollars", pr("planner"), 0.4050},
		{"pr_dollars", pr("implementer"), 3.3050},
		{"pr_dollars", pr("triager"), 0.0085},
		{"pr_dollars", pr("reviewer"), 0.1155},
		{"pr_dollars", labels{"pr": "510"}, 3.8340},
		{"merged_prs", week(), 1},
		{"merged_pr_dollars", week(), 3.8340},
		{"spend_dollars", week(), 4.0645},
		{"spend_dollars", week("class", "failed"), 0.3050},
		{"charged_dollars", week("charge", "merged"), 3.8340},
		{"charged_dollars", week("charge", "open"), 0.2305},
		{"charged_dollars", week(), 4.0645},
		{"cache_read_tokens", week("role", "implementer"), 2200000},
		{"cache_write_tokens", week("role", "implementer"), 230000},
		{"compactions", week("role", "implementer"), 2},
		{"compaction_observed_attempts", week("role", "implementer"), 3},
		{"compaction_observed_attempts", week("role", "reviewer"), 0},
		{"attempts", week("role", "triager"), 1},
		{"startup_dollars", week(), 0.3978},
		{"startup_cohort_dollars", week(), 3.9150},
		{"reload_dollars", week("kind", "compaction"), 0.4200},
		{"reload_dollars", week("kind", "resume"), 0.0660},
		{"reload_cohort_dollars", week(), 3.9150},
		{"inexact_attempts", labels{}, 0},
	} {
		got, count := sum(t, samples, tc.gauge, tc.labels)
		if count == 0 || math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("%s%v = %v over %d series, want %v", tc.gauge, tc.labels, got, count, tc.want)
		}
	}
	// Four reasons for each of three windowed figures in two windows and for
	// the one PR.
	if _, count := sum(t, samples, "inexact_attempts", labels{}); count != 4*(3*2+1) {
		t.Errorf("inexact series = %d, want %d", count, 4*(3*2+1))
	}
}

func TestUpdateReplacesSeries(t *testing.T) {
	exporter := measures.NewExporter()
	records := exampleRecords()
	render := func() string {
		t.Helper()
		if err := exporter.Update(records, now); err != nil {
			t.Fatal(err)
		}
		_, _, body := get(t, exporter, "/metrics")
		return body
	}
	first := render()
	if second := render(); second != first {
		t.Errorf("repeated update changed the gauges:\n%s\nwant:\n%s", second, first)
	}

	bad := exampleRecords()
	bad.Attempts[0].State = "invalid"
	if err := exporter.Update(bad, now); err == nil {
		t.Error("update accepted an attempt in an unknown state")
	}
	if _, _, body := get(t, exporter, "/metrics"); body != first {
		t.Error("a failed update changed the gauges")
	}

	records.MergedPRs = nil
	render()
	if _, count := sum(t, scrape(t, exporter), "pr_dollars", nil); count != 0 {
		t.Errorf("%d pr_dollars series remain without a merged PR", count)
	}
}

func TestDashboard(t *testing.T) {
	exporter := measures.NewExporter()
	records := exampleRecords()
	profiles := measures.ReviewProfiles{Finder: "fixture/finder/high", Checker: "fixture/checker/low"}
	records.Reviews = measures.ReviewRecords{
		Sequences: []measures.ReviewSequence{{
			Issue: 7,
			PR:    8,
			End:   measures.ReviewMerged,
			Rounds: []measures.ReviewRound{{
				Generation:     2,
				Role:           "risky-reviewer",
				ReviewProfiles: profiles,
				Findings:       []measures.ReviewFinding{{Holds: true}},
			}},
		}},
		RiskyMerges: []measures.RiskyMerge{{PR: 8, Merged: now.AddDate(0, 0, -90), ReviewProfiles: profiles}},
	}
	if err := exporter.Update(records, now); err != nil {
		t.Fatal(err)
	}
	status, contentType, body := get(t, exporter, "/grafana/measures.json")
	if status != http.StatusOK || contentType != "application/json" {
		t.Fatalf("status %d, content type %q", status, contentType)
	}
	var dashboard struct {
		Panels []struct {
			Title   string
			Targets []struct{ Expr string }
		}
	}
	if err := json.Unmarshal([]byte(body), &dashboard); err != nil {
		t.Fatal(err)
	}

	emitted := map[string]bool{}
	for _, s := range scrape(t, exporter) {
		emitted[s.name] = true
	}
	named := map[string]bool{}
	for _, name := range regexp.MustCompile(`katl_orchestrator_\w+`).FindAllString(body, -1) {
		named[name] = true
	}
	for name := range named {
		if !emitted[name] {
			t.Errorf("dashboard names %s, which the exporter does not emit", name)
		}
	}

	var byRole, total bool
	for _, panel := range dashboard.Panels {
		if panel.Title != "Merged PRs" {
			continue
		}
		for _, target := range panel.Targets {
			byRole = byRole || strings.Contains(target.Expr, "sum by (pr, issue, role) (katl_orchestrator_pr_dollars)")
			total = total || strings.Contains(target.Expr, `label_replace(sum by (pr, issue) (katl_orchestrator_pr_dollars), "role", "total", "", "")`)
		}
	}
	if !byRole || !total {
		t.Errorf("Merged PRs table: pr_dollars by role %v, total across roles %v, want both", byRole, total)
	}

	for _, path := range []string{"/", "/grafana/", "/metrics/x"} {
		if status, _, _ := get(t, exporter, path); status != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", path, status)
		}
	}
}

func TestMergedPRWithoutAttemptsShowsZeroDollars(t *testing.T) {
	exporter := measures.NewExporter()
	records := measures.Records{MergedPRs: []measures.MergedPR{{Number: 7, Issue: 6, Merged: at(10, 0, 0)}}}
	if err := exporter.Update(records, now); err != nil {
		t.Fatal(err)
	}
	samples := scrape(t, exporter)
	for gauge, labels := range map[string]map[string]string{
		"pr_dollars":        {"pr": "7", "issue": "6", "role": ""},
		"merged_pr_dollars": {"window": "7d", "role": ""},
	} {
		if got, count := sum(t, samples, gauge, labels); count != 1 || got != 0 {
			t.Errorf("%s = %v over %d series, want one zero", gauge, got, count)
		}
	}
}

// The gauges that replaced the lane figures carry exactly the labels the
// design lists: a constant label value would still pass a subset match.
func TestGaugeLabelSets(t *testing.T) {
	exporter := measures.NewExporter()
	if err := exporter.Update(exampleRecords(), now); err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"pr_dollars":        {"issue", "pr", "role"},
		"merged_prs":        {"window"},
		"merged_pr_dollars": {"role", "window"},
		"charged_dollars":   {"charge", "window"},
	}
	seen := map[string]bool{}
	for _, s := range scrape(t, exporter) {
		gauge := strings.TrimPrefix(s.name, "katl_orchestrator_")
		if _, ok := s.labels["lane"]; ok {
			t.Errorf("%s has a lane label", gauge)
		}
		keys, ok := want[gauge]
		if !ok {
			continue
		}
		seen[gauge] = true
		var got []string
		for k := range s.labels {
			got = append(got, k)
		}
		slices.Sort(got)
		if !slices.Equal(got, keys) {
			t.Errorf("%s labels = %v, want %v", gauge, got, keys)
		}
	}
	for gauge := range want {
		if !seen[gauge] {
			t.Errorf("no %s series", gauge)
		}
	}
}

// The dashboard queries and legends name no lane.
func TestDashboardNamesNoLane(t *testing.T) {
	exporter := measures.NewExporter()
	if err := exporter.Update(exampleRecords(), now); err != nil {
		t.Fatal(err)
	}
	_, _, body := get(t, exporter, "/grafana/measures.json")
	var dashboard struct {
		Panels []struct {
			Targets []struct{ Expr, LegendFormat string }
		}
	}
	if err := json.Unmarshal([]byte(body), &dashboard); err != nil {
		t.Fatal(err)
	}
	word := regexp.MustCompile(`(?i)\blane\b`)
	targets := 0
	for _, panel := range dashboard.Panels {
		for _, target := range panel.Targets {
			targets++
			if word.MatchString(target.Expr) || word.MatchString(target.LegendFormat) {
				t.Errorf("target %q (legend %q) names a lane", target.Expr, target.LegendFormat)
			}
		}
	}
	if targets == 0 {
		t.Error("dashboard has no targets")
	}
}
