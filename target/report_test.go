package target

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// Taking the cap before sorting would keep the wrong failures.
func TestCheckReportSortsAndCaps(t *testing.T) {
	var failures []map[string]any
	for i := 54; i >= 0; i-- {
		failures = append(failures, map[string]any{
			"name":    fmt.Sprintf("test%02d", i),
			"message": strings.Repeat("diagnostic\n", 9) + "last line",
		})
	}
	makeReport := func(omitted int) CheckReport {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"status":   "fail",
			"summary":  "some tests failed",
			"failures": failures,
			"omitted":  omitted,
		})
		if err != nil {
			t.Fatal(err)
		}
		report, err := ParseCheckReport(data, 1)
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	report := makeReport(2)
	if report.Passed || report.Omitted != 7 || len(report.Failures) != 50 {
		t.Fatalf("pass = %t, kept = %d, omitted = %d", report.Passed, len(report.Failures), report.Omitted)
	}
	for i, failure := range report.Failures {
		if want := fmt.Sprintf("test%02d", i); failure.Name != want {
			t.Errorf("failure %d = %s, want %s", i, failure.Name, want)
		}
	}
	if report.Failing() == makeReport(3).Failing() {
		t.Error("failing set ignored the omitted count")
	}
	rendered := report.Render("/out/check-1.log")
	if lines := strings.Count(rendered, "\n"); lines > 40 || !strings.HasSuffix(rendered, "Full log: /out/check-1.log\n") {
		t.Errorf("report has %d lines and must end with the log path:\n%s", lines, rendered)
	}
}

func TestCheckReportRefusesInvalidEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, report string
		exit         int
	}{
		{"disagree", `{"status":"pass","summary":"ok"}`, 1},
		{"error exit", `{"status":"fail","summary":"fail"}`, 2},
		{"summary", `{"status":"pass","summary":"first\nsecond"}`, 0},
		{"missing summary", `{"status":"pass"}`, 0},
		{"message", `{"status":"fail","summary":"fail","failures":[{"name":"a","message":"bad\rtext"}]}`, 1},
		{"long message", `{"status":"fail","summary":"fail","failures":[{"name":"a","message":"1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11"}]}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseCheckReport([]byte(tc.report), tc.exit); err == nil {
				t.Fatal("accepted a report that could not give evidence")
			}
		})
	}
}

// Rendering a full name would overflow the round-file upload even on one
// line. Truncating the stored identity would hide progress at its suffix.
func TestCheckReportBoundsDisplayButKeepsFailureIdentity(t *testing.T) {
	long := strings.Repeat("界", 360000)
	parse := func(name string) CheckReport {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"status":   "fail",
			"summary":  "red",
			"failures": []map[string]string{{"name": name, "message": "failed"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		report, err := ParseCheckReport(data, 1)
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	first, second := parse(long+"A"), parse(long+"B")
	display := first.Render("/out/check.log")
	if !utf8.ValidString(display) || len(display) >= 1<<20 || !strings.Contains(display, "…\n") {
		t.Fatalf("rendered failure consumed %d bytes or cut a UTF-8 character", len(display))
	}
	if first.Failing() == second.Failing() || first.Failures[0].Name != long+"A" {
		t.Fatal("rendering cap changed a failure identity")
	}
}

// A rerun may ignore only. Its new failure matters for no-progress and a
// selective report is still insufficient to clear the original real failure.
func TestCheckReportMergesFailuresOutsideRequestedRerun(t *testing.T) {
	original := CheckReport{Failures: []Failure{{Name: "flake"}, {Name: "real"}}}
	rerun := CheckReport{Failures: []Failure{{Name: "new"}, {Name: "real"}}}
	merged := original.WithRerun(rerun, []string{"flake"})
	want := CheckReport{Failures: []Failure{{Name: "new"}, {Name: "real"}}}
	if merged.Passed || merged.Failing() != want.Failing() {
		t.Fatalf("merged failures = %+v, want new and real", merged.Failures)
	}
	merged = original.WithRerun(CheckReport{Failures: []Failure{{Name: "new"}}, Omitted: 1}, []string{"flake"})
	want = CheckReport{Failures: []Failure{{Name: "flake"}, {Name: "new"}, {Name: "real"}}, Omitted: 1}
	if merged.Failing() != want.Failing() {
		t.Fatalf("incomplete rerun changed evidence: %+v", merged)
	}
}

// Optional broken locations are discarded while the failures still stand.
func TestCheckReportValidatesLocations(t *testing.T) {
	doc := `{"status":"fail","summary":"red","failures":[
		{"name":"good","path":"src.go","line":1,"message":"first error"},
		{"name":"wrong line","path":"src.go","line":2,"message":""},
		{"name":"escape","path":"../other.go","line":1,"message":""},
		{"name":"noninteger","path":"src.go","line":0.5,"message":""}
	]}`
	report, err := ParseCheckReport([]byte(doc), 1, func(path string) (int, bool) { return 1, path == "src.go" })
	if err != nil {
		t.Fatal(err)
	}
	out := report.Render("")
	if !strings.Contains(out, "good (src.go:1)") || strings.Count(out, "src.go") != 1 || strings.Contains(out, "../other.go") {
		t.Errorf("rendered locations = %q", out)
	}
}

func TestRenderErrorKeepsLastFortyLogLines(t *testing.T) {
	var log strings.Builder
	for i := 1; i <= 45; i++ {
		fmt.Fprintf(&log, "line %d\n", i)
	}
	report := RenderError("refresh", log.String())
	if strings.Count(report, "\n> ") != 40 || !strings.Contains(report, "refresh could not run.\n> line 6\n") ||
		!strings.HasSuffix(report, "\n> line 45\n") {
		t.Errorf("mechanical report = %q", report)
	}
}

// Filtering after the cap would let missing paths exhaust the context pack.
func TestContextFilesFiltersBeforeCapping(t *testing.T) {
	files := []ContextFile{
		{Path: "missing", Reason: "dependency"},
		{Path: "src/../invalid", Reason: "dependency"},
		{Path: "./invalid", Reason: "test"},
		{Path: "/absolute", Reason: "test"},
		{Path: "with\ncontrol", Reason: "test"},
	}
	for i := 55; i >= 1; i-- {
		files = append(files, ContextFile{Path: fmt.Sprintf("file%d", i), Reason: "test"})
	}
	data, err := json.Marshal(map[string]any{"files": files})
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseContextFiles(data, func(path string) bool { return path != "missing" })
	if want := files[5:55]; err != nil || !slices.Equal(got, want) {
		t.Fatalf("selected files = %+v, %v, want %+v", got, err, want)
	}
}

// A persisted report must carry the capped failures and accepted locations,
// and preserve the source text so rendering does not escape it twice.
func TestCheckReportJSONRoundTrip(t *testing.T) {
	failures := []map[string]any{
		{"name": "a", "path": "present.go", "line": 1, "message": "*failed* <detail>"},
		{"name": "b", "path": "missing.go", "line": 10, "message": "missing"},
	}
	for i := range 52 {
		failures = append(failures, map[string]any{"name": fmt.Sprintf("z%02d", i), "message": ""})
	}
	raw, err := json.Marshal(map[string]any{"status": "fail", "summary": "*failure*", "failures": failures, "omitted": 1})
	if err != nil {
		t.Fatal(err)
	}
	report, err := ParseCheckReport(raw, 1, func(path string) (int, bool) { return 1, path == "present.go" })
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := ParseCheckReport(data, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(restored.Failures) != 50 || restored.Omitted != 5 || restored.Failures[0].location.Path() != "present.go" ||
		restored.Failures[1].location.Path() != "" || report.Render("") != restored.Render("") {
		t.Fatalf("restored report differs from the normalised report: %s", data)
	}
}

func TestCheckReportRejectsOversizedJSONEncoding(t *testing.T) {
	data := fmt.Sprintf(`{"status":"fail","summary":"failure","failures":[{"name":%q,"message":""}]}`,
		strings.Repeat("a", MaxGateReportBytes))
	report, err := ParseCheckReport([]byte(data), 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := json.Marshal(report); err == nil {
		t.Fatal("encoded a report too large to send")
	}
}

// Rejects refusing CI text that exceeds field caps or rendering so many
// failure lines that the links to the job logs are lost.
func TestFailedCheckReportBoundsTextAndKeepsEveryLogPath(t *testing.T) {
	var failures []CheckFailure
	var logs []string
	for i := MaxCheckFailures; i >= 0; i-- {
		failures = append(failures, CheckFailure{
			Name:    fmt.Sprintf("job %02d\x00 %s", i, strings.Repeat("é", 150)),
			Message: strings.Repeat("diagnostic\tline\n", 9) + "tenth line\nOmit this line",
			Path:    "src.go",
			Line:    4,
		})
		if i < MaxCheckFailures {
			logs = append(logs, fmt.Sprintf("/out/ci-%d-job.log", i))
		}
	}
	report := NewFailedCheckReport("Summary\x00\n "+strings.Repeat("é", 150), failures)
	if report.Passed || report.Omitted != 1 || len(report.Failures) != MaxCheckFailures || !strings.HasPrefix(report.Failures[0].Name, "job 00 ") {
		t.Fatalf("report did not keep the first %d sorted failures", MaxCheckFailures)
	}
	rendered := report.Render(logs...)
	if strings.Count(rendered, "\n") != 40 || !strings.HasSuffix(rendered, "\nFull log: "+strings.Join(logs, ", ")+"\n") {
		t.Fatalf("rendered report did not reserve its last line: %s", rendered)
	}
	if strings.ContainsAny(rendered, "\x00") || !strings.Contains(rendered, "(src.go:4)") || strings.Contains(rendered, "Omit this line") {
		t.Fatalf("report had invalid text, location or message length: %s", rendered)
	}
	wire, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseCheckReport(wire, 1); err != nil {
		t.Fatalf("CI report cannot pass strict parsing: %v", err)
	}
}
