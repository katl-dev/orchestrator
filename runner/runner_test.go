package runner

import (
	"testing"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/measures"
)

func TestRunnerReportsCapacityAndRetainsStoppedResult(t *testing.T) {
	gate, release := gateDecode(t, buildHarness(t))
	r := New(runnerConfig(t, nil, "a-token", gate))
	r.receive(t.Context(), &apiv1.SyncResponse{Granted: []*apiv1.Lease{{
		AttemptId: "attempt", Generation: 1, Role: "author", Profile: testProfile,
		Slots: map[string]int32{"agent": 1},
	}}})
	t.Cleanup(func() {
		release()
		waitForAttempts(t, r)
	})
	waitFor(t, gate.started)

	if slots := r.request().GetFreeSlots(); slots["agent"] != 0 {
		t.Fatalf("slots during attempt = %v, want agent:0", slots)
	}
	if report := onlyReport(t, r); report.GetResult() != nil {
		t.Fatalf("running attempt reported a result: %v", report)
	}

	release()
	waitForAttempts(t, r)
	if slots := r.request().GetFreeSlots(); slots["agent"] != 1 {
		t.Fatalf("slots after exit = %v, want agent:1", slots)
	}
	r.receive(t.Context(), &apiv1.SyncResponse{Stop: []string{"attempt"}})
	if report := onlyReport(t, r); report.GetResult().GetOutcome() != string(measures.OutcomeDone) {
		t.Fatalf("stop changed or discarded the ended result: %v", report)
	}
	r.receive(t.Context(), &apiv1.SyncResponse{Acknowledged: []string{"attempt"}})
	if reports := r.request().GetAttempts(); len(reports) != 0 {
		t.Fatalf("runner retained acknowledged reports: %v", reports)
	}
}
