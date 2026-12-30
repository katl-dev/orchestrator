package issue

import (
	"strings"
	"unicode"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// The bounds of the end of a job log.
const (
	logLines = 80
	logBytes = 8000
)

// SummariseCI reduces a head's Actions jobs to one state. A cancelled or skipped
// job counts as neither passing nor failing.
func SummariseCI(runs []github.Job) (CIState, []github.Job) {
	if len(runs) == 0 {
		return CINone, nil
	}
	var failed []github.Job
	pending := false
	for _, r := range runs {
		switch {
		case r.Status != "completed":
			pending = true
		case r.Conclusion == "failure" || r.Conclusion == "timed_out" || r.Conclusion == "action_required":
			failed = append(failed, r)
		}
	}
	switch {
	case len(failed) > 0:
		return CIFailure, failed
	case pending:
		return CIPending, nil
	}
	return CISuccess, nil
}

// Deliberate duplication: commandLogTail in runner/delivery.go also bounds
// failure logs. Share the tailing code if both callers can use the same
// streaming input and size limits while rendering for their own audiences.
//
// LogTail returns the end of a job log, cut at a line, without its control
// characters or anything that would close the code fence it is shown in.
func LogTail(log string) string {
	log = strings.ToValidUTF8(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, log), "")
	lines := strings.Split(strings.TrimRight(log, "\n"), "\n")
	tail := strings.Join(lines[max(0, len(lines)-logLines):], "\n")
	if len(tail) > logBytes {
		tail = tail[len(tail)-logBytes:]
		if _, rest, ok := strings.Cut(tail, "\n"); ok {
			tail = rest
		}
	}
	return strings.ReplaceAll(tail, "```", "'''")
}
