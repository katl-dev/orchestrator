package issue

import (
	"fmt"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func TestSummariseCI(t *testing.T) {
	run := func(status, conclusion string) github.Job {
		return github.Job{Status: status, Conclusion: conclusion}
	}
	tests := []struct {
		name string
		runs []github.Job
		want CIState
	}{
		{"no runs", nil, CINone},
		{"all passed or skipped", []github.Job{run("completed", "success"), run("completed", "skipped")}, CISuccess},
		{"one still running", []github.Job{run("completed", "success"), run("in_progress", "")}, CIPending},
		// A known failure is acted on without waiting for the rest.
		{"failure while another runs", []github.Job{run("completed", "failure"), run("queued", "")}, CIFailure},
		{"cancelled is not a failure", []github.Job{run("completed", "cancelled"), run("completed", "success")}, CISuccess},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, _ := SummariseCI(tt.runs); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLogTailKeepsTheEndWithinTheLimits(t *testing.T) {
	var lines []string
	for i := range 500 {
		lines = append(lines, fmt.Sprintf("line %d %s", i, strings.Repeat("x", 100)))
	}
	got := LogTail(strings.Join(lines, "\n"))
	if len(got) > logBytes || !strings.HasSuffix(got, "line 499 "+strings.Repeat("x", 100)) {
		t.Fatalf("tail is %d bytes and ends %q", len(got), got[max(0, len(got)-20):])
	}
	if strings.HasPrefix(got, "line 4") && !strings.HasPrefix(got, "line 4") || strings.Contains(got, "\x00") {
		t.Fatal("bad tail")
	}
}
