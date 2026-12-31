package attempt_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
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

// Reject binding a resumed attempt that was granted before deliveries were
// recorded. Its checkpoint has no binding, so the resumed launch would be
// refused as a replay and its work lost.
func TestResumeKeepsAnUnboundAttempt(t *testing.T) {
	started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	j := &attempt.Job{
		Issue: 7,
		Kind:  "review",
		Delivery: &issues.SpendStep{
			Sequence: issues.SpendSequence{Route: issues.FirstReview, Anchor: "author"},
			Member:   issues.SpendMember{Stage: issues.SpendReviewer, Member: config.RoleReviewer},
		},
	}
	old := issue.SuspendedJob{
		Kind: "review",
		Work: "w",
		Attempts: []issue.SuspendedAttempt{
			{Attempt: ledger.Attempt{Role: config.RoleReviewer, Started: started}},
		},
	}
	if !j.Continues(&old) {
		t.Fatal("the suspended review was not continued")
	}
	j.Adopt(&old)

	resumed := old.Attempts[0].Attempt
	j.StampPurpose(&resumed)
	if resumed.DeliveryGrant != nil {
		t.Fatalf("resumed attempt was bound to %+v", resumed.DeliveryGrant)
	}
	checker := ledger.Attempt{Role: config.RoleChecker, Started: started.Add(time.Minute), ChecksReview: started}
	j.StampPurpose(&checker)
	if g := checker.DeliveryGrant; g == nil || g.Member.Stage != issues.SpendChecker || g.Predecessor != ledger.TimeKey(started) {
		t.Fatalf("new checker grant = %+v", g)
	}
}
