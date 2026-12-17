package logread

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/measures"
)

// Rejects accepting invented, duplicate or excessive line selections.
func TestCutValidatesLogSelection(t *testing.T) {
	var lines []string
	for i := 1; i <= 12; i++ {
		lines = append(lines, fmt.Sprintf("log line %d", i))
	}
	log := []byte("\x1b[31m" + strings.Join(lines, "\x1b[0m\r\n") + "\r\n")
	for _, tc := range []struct {
		name, result string
		outcome      measures.Outcome
		want         []string
	}{
		{"selected", `{"lines":["12","1"]}`, measures.OutcomeDone, []string{lines[11], lines[0]}},
		{"too many", `{"lines":["1","2","3","4","5","6","7","8","9","10","11"]}`, measures.OutcomeDone, nil},
		{"outside log", `{"lines":["13"]}`, measures.OutcomeDone, nil},
		{"duplicate", `{"lines":["2","2"]}`, measures.OutcomeDone, nil},
		{"failed", `{"lines":["1"]}`, measures.OutcomeFailed, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, fallback := tc.want, tc.want == nil
			if fallback {
				want = lines[2:]
			}
			attempt := controlplane.AttemptRecord{Outcome: tc.outcome, Result: []byte(tc.result)}
			got := Cut(attempt, log)
			if got.Fallback != fallback || !slices.Equal(got.Lines, want) {
				t.Fatalf("excerpt = %+v, want %v (fallback %t)", got, want, fallback)
			}
		})
	}
}

// A lease with a bounded log must expose only whole numbered lines, and a
// guessed number for a line that was cut from the lease must fall back.
func TestCutRejectsLinesOutsideLease(t *testing.T) {
	log := []byte(strings.Repeat(strings.Repeat("x", 1000)+"\n", 600))
	files, first := numberedLog(cleanLines(log))
	if first <= 1 || !strings.HasPrefix(string(files[logFile]), fmt.Sprintf("%d: ", first)) {
		t.Fatalf("lease log does not start on a retained line, first line = %d", first)
	}
	attempt := controlplane.AttemptRecord{Outcome: measures.OutcomeDone, Result: []byte(`{"lines":["1"]}`)}
	if got := Cut(attempt, log); !got.Fallback || len(got.Lines) != 10 {
		t.Fatalf("fallback = %t, lines = %d", got.Fallback, len(got.Lines))
	}
}
