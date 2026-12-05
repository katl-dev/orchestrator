package measures_test

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/measures"
)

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
	if err := exporter.Update(exampleRecords(), examplePrices(), now); err != nil {
		t.Fatal(err)
	}
	samples := scrape(t, exporter)

	type labels = map[string]string
	pr := func(role string) labels { return labels{"pr": "510", "issue": "500", "lane": "b", "role": role} }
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
		{"merged_prs", week("lane", "b"), 1},
		{"merged_pr_dollars", week("lane", "b"), 3.8340},
		{"spend_dollars", week(), 4.0645},
		{"spend_dollars", week("class", "failed"), 0.3050},
		{"charged_dollars", week("lane", "b", "charge", "merged"), 3.8340},
		{"charged_dollars", week("lane", "b", "charge", "open"), 0.2305},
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
		if err := exporter.Update(records, examplePrices(), now); err != nil {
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
	bad.Lines[0].Shares = 0
	if err := exporter.Update(bad, examplePrices(), now); err == nil {
		t.Error("update accepted a line shared between no issues")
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
	if err := exporter.Update(exampleRecords(), examplePrices(), now); err != nil {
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
			byRole = byRole || strings.Contains(target.Expr, "sum by (pr, issue, lane, role) (katl_orchestrator_pr_dollars)")
			total = total || strings.Contains(target.Expr, `label_replace(sum by (pr, issue, lane) (katl_orchestrator_pr_dollars), "role", "total", "", "")`)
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

func TestMergedPRWithoutLinesShowsZeroDollars(t *testing.T) {
	exporter := measures.NewExporter()
	records := measures.Records{MergedPRs: []measures.MergedPR{{Number: 7, Issue: 6, Merged: at(10, 0, 0)}}}
	if err := exporter.Update(records, examplePrices(), now); err != nil {
		t.Fatal(err)
	}
	samples := scrape(t, exporter)
	for gauge, labels := range map[string]map[string]string{
		"pr_dollars":        {"pr": "7", "issue": "6", "lane": measures.LaneNone, "role": ""},
		"merged_pr_dollars": {"window": "7d", "lane": measures.LaneNone, "role": ""},
	} {
		if got, count := sum(t, samples, gauge, labels); count != 1 || got != 0 {
			t.Errorf("%s = %v over %d series, want one zero", gauge, got, count)
		}
	}
}
