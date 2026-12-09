package runner

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestRunnerReportsCapacityAndRetainsStoppedResult(t *testing.T) {
	gate, release := gateDecode(t, buildHarness(t))
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", gate))
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{{
		AttemptId: "attempt", Generation: 1, WorkItem: "1", Role: "author", Profile: testProfile,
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
	uploadOnce(t, r)
	if slots := r.request().GetFreeSlots(); slots["agent"] != 1 {
		t.Fatalf("slots after exit = %v, want agent:1", slots)
	}
	receiveOnce(t, r, &apiv1.SyncResponse{Stop: []string{"attempt"}})
	if report := onlyReport(t, r); report.GetResult().GetOutcome() != string(measures.OutcomeDone) {
		t.Fatalf("stop changed or discarded the ended result: %v", report)
	}
	receiveOnce(t, r, &apiv1.SyncResponse{Acknowledged: []string{"attempt"}})
	if reports := r.request().GetAttempts(); len(reports) != 0 {
		t.Fatalf("runner retained acknowledged reports: %v", reports)
	}
}

func TestRunnerReservesRoomForHeartbeatsAndRotatesResults(t *testing.T) {
	r := testRunner(t, Config{Root: t.TempDir()})
	r.attempts["running"] = &attempt{lease: &apiv1.Lease{Generation: 1}}
	for id, size := range map[string]int{"oversized": apitransport.MaxMessageSize, "first": 600 << 10, "second": 600 << 10} {
		r.attempts[id] = &attempt{
			phase:  ended,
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
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", harness))
	r.runtimeLimit = 200 * time.Millisecond
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{{
		AttemptId: "attempt", Generation: 1, WorkItem: "1", Role: "author", Profile: testProfile,
		Slots: map[string]int32{"agent": 1},
	}}})

	waitForAttempts(t, r)
	uploadOnce(t, r)
	if report := onlyReport(t, r).GetResult(); report.GetOutcome() != "stopped" || report.GetUsageFinal() {
		t.Fatalf("runtime-limited attempt result = %v, want stopped with incomplete usage", report)
	}
	if slots := r.request().GetFreeSlots(); slots["agent"] != 1 {
		t.Fatalf("slots after deadline = %v, want agent:1", slots)
	}
}

type uploadClient struct {
	apiv1.APIClient
	unavailable    bool
	logUnavailable bool
}

func (c *uploadClient) Upload(_ context.Context, req *apiv1.UploadRequest, _ ...grpc.CallOption) (*apiv1.UploadResponse, error) {
	if c.unavailable {
		return nil, status.Error(codes.Unavailable, "test upload unavailable")
	}
	events := req.GetEvents().GetEvents()
	if len(events) != 0 {
		return &apiv1.UploadResponse{EventsEnd: events[len(events)-1].GetSequence()}, nil
	}
	if log := req.GetLog(); log != nil {
		if c.logUnavailable {
			return nil, status.Error(codes.Unavailable, "test log upload unavailable")
		}
		return &apiv1.UploadResponse{LogEnd: log.GetOffset() + int64(len(log.GetData()))}, nil
	}
	return &apiv1.UploadResponse{UsageSequence: req.GetUsage().GetSequence()}, nil
}

func receiveOnce(t *testing.T, r *Runner, answer *apiv1.SyncResponse) {
	t.Helper()
	if err := r.receive(t.Context(), answer); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerGatesResultOnUploads(t *testing.T) {
	client := &uploadClient{unavailable: true, logUnavailable: true}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	harness := stderrHarness{Harness: buildHarness(t), bash: bash}
	r := testRunner(t, runnerConfig(t, client, "a-token", harness))
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{{
		AttemptId: "attempt", Generation: 1, WorkItem: "1", Role: "author", Profile: testProfile,
		Slots: map[string]int32{"agent": 1},
	}}})
	waitForAttempts(t, r)
	if err := r.upload(t.Context()); status.Code(err) != codes.Unavailable {
		t.Fatalf("upload returned %v, want Unavailable", err)
	}
	if report := onlyReport(t, r); report.GetResult() != nil {
		t.Fatalf("result was eligible while uploads were unavailable: %v", report)
	}
	client.unavailable = false
	if err := r.upload(t.Context()); status.Code(err) != codes.Unavailable {
		t.Fatalf("log upload returned %v, want Unavailable", err)
	}
	if report := onlyReport(t, r); report.GetResult() != nil {
		t.Fatalf("result was eligible before stderr was acknowledged: %v", report)
	}
	client.logUnavailable = false
	uploadOnce(t, r)
	if report := onlyReport(t, r); report.GetResult().GetOutcome() != "done" {
		t.Fatalf("result after uploads = %v, want done", report)
	}
}
