package attempt_test

import (
	"encoding/json"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// Reject losing the brief of a job suspended before state was keyed, which
// would hand its agent one rebuilt from whatever CI shows now.
func TestResumeReadsAnOlderSuspendedBrief(t *testing.T) {
	var old issue.SuspendedJob
	if err := json.Unmarshal([]byte(`{"kind":"fix","work":"w","head":"h","brief":"original","attempts":[]}`), &old); err != nil {
		t.Fatal(err)
	}
	j := &attempt.Job{Issue: 7}
	j.Adopt(&old)

	var brief string
	if !(&attempt.Runner{}).Context(j).Resume(issue.BriefState, &brief) || brief != "original" {
		t.Fatalf("resumed brief = %q, want the suspended record's", brief)
	}
}
