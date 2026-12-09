package runner

import (
	"strings"
	"testing"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"google.golang.org/protobuf/proto"
)

func TestRunnerReportsCapacityAndRetainsStoppedResult(t *testing.T) {
	gate, release := gateDecode(t, buildHarness(t))
	r := testRunner(runnerConfig(t, nil, "a-token", gate))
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

func TestRunnerReservesRoomForHeartbeatsAndRotatesResults(t *testing.T) {
	r := New(Config{})
	r.attempts["running"] = &attempt{lease: &apiv1.Lease{Generation: 1}}
	for id, size := range map[string]int{"oversized": apitransport.MaxMessageSize, "first": 600 << 10, "second": 600 << 10} {
		r.attempts[id] = &attempt{
			lease:  &apiv1.Lease{Generation: 1},
			result: &apiv1.AttemptResult{Outcome: "done", Body: []byte(`"` + strings.Repeat("x", size) + `"`)},
		}
	}
	sent := make(map[string]bool)
	for range 3 {
		req := r.request()
		if size := proto.Size(req); size > apitransport.MaxMessageSize {
			t.Fatalf("sync request is %d bytes", size)
		}
		if reports := req.GetAttempts(); len(reports) != 4 {
			t.Fatalf("sync carried %d lease reports, want 4", len(reports))
		}
		for _, report := range req.GetAttempts() {
			if report.GetResult() != nil {
				sent[report.GetAttemptId()] = true
			}
		}
	}
	if len(sent) != 2 || !sent["first"] || !sent["second"] {
		t.Fatalf("results sent across syncs = %v, want both results that fit individually", sent)
	}
}

func TestRunnerBoundsTemporaryExecution(t *testing.T) {
	harness := stallWithInheritedStdout(t)
	r := testRunner(runnerConfig(t, nil, "a-token", harness))
	r.runtimeLimit = 250 * time.Millisecond
	r.receive(t.Context(), &apiv1.SyncResponse{Granted: []*apiv1.Lease{{
		AttemptId: "attempt", Generation: 1, Role: "author", Profile: testProfile,
		Slots: map[string]int32{"agent": 1},
	}}})

	waitForAttempts(t, r)
	if report := onlyReport(t, r).GetResult(); report.GetOutcome() != "stopped" || report.GetUsageFinal() {
		t.Fatalf("runtime-limited attempt result = %v, want stopped with incomplete usage", report)
	}
	if slots := r.request().GetFreeSlots(); slots["agent"] != 1 {
		t.Fatalf("slots after deadline = %v, want agent:1", slots)
	}
}
