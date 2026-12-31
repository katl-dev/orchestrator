package target

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/field"
)

// MaxGateReportBytes bounds gate documents sent as structured results.
const MaxGateReportBytes = 512 << 10

// MaxCommandDocumentBytes bounds the raw stdout document the runner reads
// from a build, check or requested gate.
const MaxCommandDocumentBytes = 8 << 20

// MaxCheckFailures is the number of failures a check report keeps.
const MaxCheckFailures = 50

// MaxCheckMessageLines bounds the diagnostic for each failure.
const MaxCheckMessageLines = 10

const (
	reportLines = 40
	// Bound each rendered line after Markdown neutralisation. Forty lines
	// plus upload framing then fit comfortably in the round-file RPC.
	renderLineBytes = 8 << 10
)

type Failure struct {
	Name       string
	location   field.Location
	message    field.Prose
	rawMessage string
}

type CheckReport struct {
	Passed     bool
	Failures   []Failure
	Omitted    int
	summary    field.Line
	rawSummary string
}

type FailingSet struct {
	names   [MaxCheckFailures]string
	omitted int
}

// CheckFailure is a failure observed by the control plane in a CI check.
type CheckFailure struct {
	Name, Message, Path string
	Line                int
}

// NewFailedCheckReport bounds text read from CI to the report's field limits.
func NewFailedCheckReport(summary string, failures []CheckFailure) CheckReport {
	raw := clipCheckText(summary, field.LineCap, 1)
	line, _ := field.NewLine(raw, field.LineCap)
	failures = slices.Clone(failures)
	for i := range failures {
		failures[i].Name = clipCheckText(failures[i].Name, field.LineCap, 1)
		if failures[i].Name == "" {
			failures[i].Name = "Unnamed check"
		}
	}
	failures, omitted := limitFailures(failures, func(f CheckFailure) string { return f.Name })
	report := CheckReport{summary: line, rawSummary: raw, Omitted: omitted}
	for _, f := range failures {
		raw := clipCheckText(f.Message, field.ProseCap, MaxCheckMessageLines)
		message, _ := field.NewProse(raw, field.ProseCap)
		report.Failures = append(report.Failures, newFailure(f.Name, raw, message, f.Path, f.Line, uncheckedLineCount))
	}
	return report
}

func clipCheckText(text string, limit, lines int) string {
	multiline := lines > 1
	var clean strings.Builder
	for _, r := range text {
		if r == '\n' && multiline {
			if lines == 1 {
				break
			}
			lines--
		} else if unicode.IsControl(r) && (r != '\t' || !multiline) {
			continue
		}
		clean.WriteRune(r)
		limit--
		if limit == 0 {
			break
		}
	}
	return clean.String()
}

func uncheckedLineCount(string) (int, bool) { return math.MaxInt, true }

func newFailure(name, raw string, message field.Prose, path string, line int, count func(string) (int, bool)) Failure {
	var location field.Location
	if !strings.ContainsFunc(path, unicode.IsControl) {
		location, _ = field.NewLocation(path, line, count)
	}
	return Failure{Name: name, location: location, message: message, rawMessage: raw}
}

func limitFailures[T any](failures []T, name func(T) string) ([]T, int) {
	slices.SortStableFunc(failures, func(a, b T) int { return cmp.Compare(name(a), name(b)) })
	kept := min(len(failures), MaxCheckFailures)
	return failures[:kept], len(failures) - kept
}

// ParseCheckReport checks the output against the command's exit status.
// When available, lineCounts supplies the source bounds for locations.
func ParseCheckReport(stdout []byte, exit int, lineCounts ...func(string) (int, bool)) (CheckReport, error) {
	if exit != 0 && exit != 1 {
		return CheckReport{}, fmt.Errorf("check exited with status %d", exit)
	}
	type wireFailure struct {
		Name       string
		Message    *string
		Path, Line json.RawMessage
		parsed     field.Prose
	}
	var doc struct {
		Status   string
		Summary  *string
		Failures []wireFailure
		Omitted  int
	}
	if !utf8.Valid(stdout) {
		return CheckReport{}, fmt.Errorf("check report is not UTF-8")
	}
	if err := json.Unmarshal(stdout, &doc); err != nil {
		return CheckReport{}, err
	}
	if doc.Status != []string{"pass", "fail"}[exit] {
		return CheckReport{}, fmt.Errorf("check status %q disagrees with exit status %d", doc.Status, exit)
	}
	if doc.Summary == nil {
		return CheckReport{}, fmt.Errorf("check report has no summary")
	}
	summary, err := field.NewLine(*doc.Summary, field.LineCap)
	if err != nil {
		return CheckReport{}, fmt.Errorf("check summary: %w", err)
	}
	excess := max(0, len(doc.Failures)-MaxCheckFailures)
	if doc.Omitted < 0 || doc.Omitted > math.MaxInt-excess {
		return CheckReport{}, fmt.Errorf("invalid omitted failure count")
	}
	for i := range doc.Failures {
		failure := &doc.Failures[i]
		if failure.Name == "" || strings.ContainsFunc(failure.Name, unicode.IsControl) {
			return CheckReport{}, fmt.Errorf("invalid check failure name")
		}
		if failure.Message == nil {
			return CheckReport{}, fmt.Errorf("check failure %q has no message", failure.Name)
		}
		if strings.Count(*failure.Message, "\n") >= MaxCheckMessageLines {
			return CheckReport{}, fmt.Errorf("check failure %q exceeds %d message lines", failure.Name, MaxCheckMessageLines)
		}
		failure.parsed, err = field.NewProse(*failure.Message, field.ProseCap)
		if err != nil {
			return CheckReport{}, fmt.Errorf("check failure %q: %w", failure.Name, err)
		}
	}
	kept, _ := limitFailures(doc.Failures, func(f wireFailure) string { return f.Name })
	report := CheckReport{Passed: exit == 0, summary: summary, rawSummary: *doc.Summary, Omitted: doc.Omitted + excess}
	count := uncheckedLineCount
	if len(lineCounts) != 0 {
		count = lineCounts[0]
	}
	for _, failure := range kept {
		var path string
		var line int
		if json.Unmarshal(failure.Path, &path) != nil || json.Unmarshal(failure.Line, &line) != nil {
			path = ""
		}
		report.Failures = append(report.Failures, newFailure(failure.Name, *failure.Message, failure.parsed, path, line, count))
	}
	return report, nil
}

// MarshalJSON writes the normalised report. Text stays in its source form
// so each consumer applies Markdown neutralisation only when rendering.
func (r CheckReport) MarshalJSON() ([]byte, error) {
	type wireFailure struct {
		Name    string `json:"name"`
		Path    string `json:"path,omitempty"`
		Line    int    `json:"line,omitempty"`
		Message string `json:"message"`
	}
	doc := struct {
		Status   string        `json:"status"`
		Summary  string        `json:"summary"`
		Failures []wireFailure `json:"failures"`
		Omitted  int           `json:"omitted"`
	}{Status: "fail", Summary: r.rawSummary, Failures: make([]wireFailure, 0, len(r.Failures)), Omitted: r.Omitted}
	if r.Passed {
		doc.Status = "pass"
	}
	for _, failure := range r.Failures {
		doc.Failures = append(doc.Failures, wireFailure{
			Name:    failure.Name,
			Path:    failure.location.Path(),
			Line:    failure.location.Line(),
			Message: failure.rawMessage,
		})
	}
	data, err := json.Marshal(doc)
	if len(data) > MaxGateReportBytes {
		return nil, fmt.Errorf("normalised check report exceeds %d bytes", MaxGateReportBytes)
	}
	return data, err
}

func (r CheckReport) Failing() FailingSet {
	set := FailingSet{omitted: r.Omitted}
	var n int
	for _, failure := range r.Failures {
		if n == 0 || set.names[n-1] != failure.Name {
			set.names[n] = failure.Name
			n++
		}
	}
	return set
}

func (r CheckReport) Render(logPaths ...string) string {
	lines := []string{r.summary.Markdown()}
	for _, failure := range r.Failures {
		name := field.Neutralise(failure.Name)
		if path := failure.location.Path(); path != "" {
			name += fmt.Sprintf(" (%s:%d)", field.Neutralise(path), failure.location.Line())
		}
		lines = append(lines, boundedReportLine(name))
		if message := failure.message.Markdown(); message != "" {
			for line := range strings.SplitSeq(message, "\n") {
				lines = append(lines, boundedReportLine(line))
			}
		}
	}
	if r.Omitted > 0 {
		lines = append(lines, fmt.Sprintf("%d failures omitted", r.Omitted))
	}
	if logPath := strings.Join(logPaths, ", "); logPath != "" {
		lines = append(lines[:min(len(lines), reportLines-1)], boundedReportLine("Full log: "+logPath))
	}
	return strings.Join(lines[:min(len(lines), reportLines)], "\n") + "\n"
}

func boundedReportLine(line string) string {
	if len(line) <= renderLineBytes {
		return line
	}
	end := renderLineBytes - len("…")
	for !utf8.RuneStart(line[end]) {
		end--
	}
	return line[:end] + "…"
}

// WithRerun drops requested failures shown to have passed and retains all
// other observations, including new failures if the command ignored only.
func (r CheckReport) WithRerun(rerun CheckReport, only []string) CheckReport {
	complete := rerun.Passed || rerun.Omitted == 0 && len(rerun.Failures) != 0
	seen := make(map[string]bool)
	for _, failure := range rerun.Failures {
		seen[failure.Name] = true
	}
	var failures []Failure
	for _, failure := range r.Failures {
		if !complete || !slices.Contains(only, failure.Name) || seen[failure.Name] {
			failures = append(failures, failure)
		}
	}
	for _, failure := range failures {
		delete(seen, failure.Name)
	}
	for _, failure := range rerun.Failures {
		if seen[failure.Name] {
			failures = append(failures, failure)
			delete(seen, failure.Name)
		}
	}
	if len(failures) == 0 && r.Omitted == 0 && rerun.Passed {
		return rerun
	}
	kept, excess := limitFailures(failures, func(f Failure) string { return f.Name })
	r.Omitted = min(math.MaxInt-excess, max(r.Omitted, rerun.Omitted)) + excess
	r.Failures = kept
	return r
}

// RenderError renders an operation that could not give a check result.
func RenderError(operation, logTail string) string {
	lines := strings.Split(strings.TrimRight(logTail, "\n"), "\n")
	lines = lines[max(0, len(lines)-reportLines):]
	var report strings.Builder
	fmt.Fprintf(&report, "%s could not run.\n", operation)
	for _, line := range lines {
		if line != "" {
			fmt.Fprintf(&report, "> %s\n", boundedReportLine(field.Neutralise(strings.ToValidUTF8(line, "�"))))
		}
	}
	return report.String()
}

type ContextFile struct {
	Path, Reason string
}

const contextEntries = 50

// ParseContextFiles keeps files in relevance order. When supplied, inTree
// determines membership before the cap is applied.
func ParseContextFiles(stdout []byte, inTree ...func(string) bool) ([]ContextFile, error) {
	if !utf8.Valid(stdout) {
		return nil, fmt.Errorf("context files are not UTF-8")
	}
	var doc struct{ Files []ContextFile }
	if err := json.Unmarshal(stdout, &doc); err != nil {
		return nil, err
	}
	var files []ContextFile
	for _, file := range doc.Files {
		if file.Path == "." || !fs.ValidPath(file.Path) || strings.ContainsFunc(file.Path, unicode.IsControl) ||
			(file.Reason != "dependency" && file.Reason != "test") ||
			(len(inTree) != 0 && !inTree[0](file.Path)) {
			continue
		}
		files = append(files, file)
		if len(files) == contextEntries {
			break
		}
	}
	return files, nil
}
