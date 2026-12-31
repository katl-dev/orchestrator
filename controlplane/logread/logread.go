// Package logread builds log-reader jobs and validates their excerpts.
package logread

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/sandboxlayout"
	"github.com/katl-dev/orchestrator/target"
)

const Role = "log-reader"

const logFile = "log.txt"

var ansiSequence = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|[\]PX^_][^\x07\x1b]*(?:\x07|\x1b\\)|[ -/]*[@-_])`)

// Job prepares one numbered log for a read-only attempt.
func Job(pacing *budget.Budget, owner string, charged []int, startHead string, generation int64, name string, log []byte) (controlplane.Job, bool) {
	if pacing == nil {
		return controlplane.Job{}, false
	}
	profile, ok := pacing.Choose(Role, 0, nil, "")
	if !ok {
		return controlplane.Job{}, false
	}
	files, _ := numberedLog(cleanLines(log))
	return controlplane.Job{
		Grant: controlplane.Grant{
			WorkItem:  owner,
			Charged:   charged,
			Role:      Role,
			StartHead: startHead,
			Profile:   profile.String(),
			Rates:     pacing.Rates(profile),
		},
		Generation: generation,
		Slots:      map[string]int{"agent": 1},
		Files:      files,
		Brief:      fmt.Sprintf("Job %q. Read the numbered log at %s/%s.", name, sandboxlayout.OutDir, logFile),
	}, true
}

func numberedLog(lines []string) (map[string][]byte, int) {
	var numbered bytes.Buffer
	for i, line := range lines {
		fmt.Fprintf(&numbered, "%d: %s\n", i+1, shorten(line))
	}
	full := numbered.Bytes()
	files := map[string][]byte{logFile: full}
	apitransport.FitLeaseFiles(files, nil)
	kept := files[logFile]
	start := len(full) - len(kept)
	if start > 0 && full[start-1] != '\n' {
		start += bytes.IndexByte(kept, '\n') + 1
		files[logFile] = full[start:]
	}
	return files, bytes.Count(full[:start], []byte("\n")) + 1
}

type Excerpt struct {
	Lines    []string
	Fallback bool
}

// Cut returns selected log lines in the result's order, or the log tail when
// the attempt gives no valid selection.
func Cut(attempt controlplane.AttemptRecord, log []byte) Excerpt {
	if attempt.Outcome == measures.OutcomeDone && attempt.EnvironmentError == "" {
		if lines, ok := selection(attempt.Result, log); ok {
			return Excerpt{Lines: lines}
		}
	}
	return Excerpt{Lines: Tail(log), Fallback: true}
}

func selection(result, log []byte) ([]string, bool) {
	template, err := roles.Load(Role)
	if err != nil || template.ValidateStored(result) != nil {
		return nil, false
	}
	var answer struct{ Lines []string }
	if json.Unmarshal(result, &answer) != nil {
		return nil, false
	}
	lines := cleanLines(log)
	_, first := numberedLog(lines)
	selected := make([]string, 0, len(answer.Lines))
	seen := make(map[int]bool, len(answer.Lines))
	for _, decimal := range answer.Lines {
		n, err := strconv.Atoi(decimal)
		if err != nil || n < first || n > len(lines) || seen[n] || strings.TrimLeft(decimal, "0") != strconv.Itoa(n) {
			return nil, false
		}
		seen[n] = true
		selected = append(selected, shorten(lines[n-1]))
	}
	return selected, true
}

func cleanLines(log []byte) []string {
	clean := strings.TrimRight(ansiSequence.ReplaceAllString(string(log), ""), "\r\n")
	if clean == "" {
		return nil
	}
	lines := strings.Split(clean, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// Tail returns at most ten cleaned lines, each bounded to 1,000 bytes.
func Tail(log []byte) []string {
	lines := cleanLines(log)
	tail := lines[max(0, len(lines)-target.MaxCheckMessageLines):]
	for i, line := range tail {
		tail[i] = shorten(line)
	}
	return tail
}

func shorten(line string) string {
	end := min(len(line), 1000)
	for end > 0 && end < len(line) && !utf8.RuneStart(line[end]) {
		end--
	}
	return line[:end]
}
