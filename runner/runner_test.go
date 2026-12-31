package runner

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
)

func TestRunnerReportsCapacityAndRetainsStoppedResult(t *testing.T) {
	gate, release := gateDecode(t, buildHarness(t))
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", gate))
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{testLease("attempt", testRepo(t).main)}})
	t.Cleanup(func() {
		release()
		waitForAttempts(t, r)
	})
	waitFor(t, gate.started)

	if got := r.units.(*processUnits).spec(unitPrefix + "attempt").Runtime; got != 30*time.Minute {
		t.Errorf("checker unit runtime = %s, want 30m", got)
	}
	if r.pauseTurn("attempt") != nil {
		t.Fatal("pause granted for a checker with no request budget")
	}
	if slots := requestOnce(t, r).GetFreeSlots(); slots["agent"] != 0 {
		t.Fatalf("slots during attempt = %v, want agent:0", slots)
	}
	if report := onlyReport(t, r); report.GetResult() != nil {
		t.Fatalf("running attempt reported a result: %v", report)
	}

	release()
	waitForAttempts(t, r)
	uploadOnce(t, r)
	if slots := requestOnce(t, r).GetFreeSlots(); slots["agent"] != 1 {
		t.Fatalf("slots after exit = %v, want agent:1", slots)
	}
	receiveOnce(t, r, &apiv1.SyncResponse{Stop: []string{"attempt"}})
	if report := onlyReport(t, r); report.GetResult().GetOutcome() != string(measures.OutcomeDone) {
		t.Fatalf("stop changed or discarded the ended result: %v", report)
	}
	receiveOnce(t, r, &apiv1.SyncResponse{Acknowledged: []string{"attempt"}})
	if reports := requestOnce(t, r).GetAttempts(); len(reports) != 0 {
		t.Fatalf("runner retained acknowledged reports: %v", reports)
	}
	if items := requestOnce(t, r).GetWorkItems(); !slices.Equal(items, []string{"1"}) {
		t.Fatalf("work items after acknowledgement = %v, want [1]", items)
	}
}

func TestRunnerReservesRoomForHeartbeatsAndRotatesResults(t *testing.T) {
	r := testRunner(t, Config{Root: t.TempDir()})
	r.attempts["running"] = &attempt{lease: &apiv1.Lease{Kind: apitransport.KindRole, Generation: 1}}
	for id, size := range map[string]int{"oversized": apitransport.MaxMessageSize, "first": 600 << 10, "second": 600 << 10} {
		r.attempts[id] = &attempt{
			phase:  ended,
			lease:  &apiv1.Lease{Kind: apitransport.KindRole, Generation: 1},
			result: &apiv1.AttemptResult{Kind: apitransport.KindRole, Outcome: "done", Body: []byte(`"` + strings.Repeat("x", size) + `"`)},
		}
	}
	sent := make(map[string]bool)
	for range 3 {
		req := requestOnce(t, r)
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
	// Reject a one-shot stop and a result that depends on the backstop firing.
	const runtime, request = 400 * time.Millisecond, 5 * time.Second
	harness := stallWithInheritedStdout(t)
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", harness))
	r.loadRole = roleWithTurnLimits(runtime, request)
	u := &turnUnitProbe{processUnits: r.units.(*processUnits)}
	stops := 0
	u.stopAttempt = func(ctx context.Context, name string) error {
		stops++
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > hostManagerTimeout {
			t.Error("stop has no bounded manager deadline")
		}
		if stops == 1 {
			if u.launchDeadline.IsZero() || time.Now().Before(u.launchDeadline) {
				t.Error("stop attempted before the role's runtime elapsed")
			}
			return context.DeadlineExceeded
		}
		return u.processUnits.stop(ctx, name)
	}
	r.units = u
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{testLease("attempt", testRepo(t).main)}})

	waitFor(t, harness.started)
	waitForAttempts(t, r)
	if got := u.spec(unitPrefix + "attempt").Runtime; got != runtime+request {
		t.Errorf("unit runtime = %s, want %s", got, runtime+request)
	}
	if stops != 2 || u.ended.TimedOut {
		t.Fatalf("stop calls = %d, unit state = %+v, want a retry before the backstop", stops, u.ended)
	}
	requireStoppedTurn(t, r)
	if slots := requestOnce(t, r).GetFreeSlots(); slots["agent"] != 1 {
		t.Fatalf("slots after deadline = %v, want agent:1", slots)
	}
}

func TestRunnerCountsDelayedLaunchReplyAgainstTurnRuntime(t *testing.T) {
	// A manager can start the process and lose the reply. If the turn gets
	// its entire runtime after the launch deadline, the unit backstop wins.
	const runtime, request = time.Second, 500 * time.Millisecond
	harness := stallWithInheritedStdout(t)
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", harness))
	r.loadRole = roleWithTurnLimits(runtime, request)
	u := &turnUnitProbe{processUnits: r.units.(*processUnits)}
	u.startAttempt = func(ctx context.Context, spec unitSpec) error {
		if err := u.processUnits.start(ctx, spec); err != nil {
			return err
		}
		if u.launchDeadline.IsZero() || time.Until(u.launchDeadline) > runtime {
			t.Error("launch reply must be bounded by the role's runtime")
			return nil
		}
		<-ctx.Done()
		return ctx.Err()
	}
	r.units = u
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{testLease("attempt", testRepo(t).main)}})

	waitFor(t, harness.started)
	waitForAttempts(t, r)
	if u.ended.TimedOut {
		t.Fatal("unit reached its backstop while the runner waited to enforce the role's runtime")
	}
	requireStoppedTurn(t, r)
}

type uploadClient struct {
	apiv1.APIClient
	unavailable    bool
	logUnavailable bool
	// logs holds the bytes of every log chunk the control plane acknowledged.
	logs []byte
}

func (c *uploadClient) Ping(context.Context, *apiv1.PingRequest, ...grpc.CallOption) (*apiv1.PingResponse, error) {
	return &apiv1.PingResponse{RunnerName: "a"}, nil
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
		c.logs = append(c.logs[:min(int64(len(c.logs)), log.GetOffset())], log.GetData()...)
		return &apiv1.UploadResponse{LogEnd: log.GetOffset() + int64(len(log.GetData()))}, nil
	}
	if result := req.GetCommandResult(); result != nil {
		return &apiv1.UploadResponse{CommandResultsEnd: result.GetNumber()}, nil
	}
	return &apiv1.UploadResponse{UsageSequence: req.GetUsage().GetSequence()}, nil
}

func receiveOnce(t *testing.T, r *Runner, answer *apiv1.SyncResponse) {
	t.Helper()
	if err := r.receive(t.Context(), answer); err != nil {
		t.Fatal(err)
	}
}

func requestOnce(t *testing.T, r *Runner) *apiv1.SyncRequest {
	t.Helper()
	req, err := r.request()
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestRunnerGatesResultOnUploads(t *testing.T) {
	client := &uploadClient{unavailable: true, logUnavailable: true}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	harness := stderrHarness{Harness: buildHarness(t), bash: bash}
	r := testRunner(t, runnerConfig(t, client, "a-token", harness))
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{testLease("attempt", testRepo(t).main)}})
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

func workItemLease(id, item string, slots int32) *apiv1.Lease {
	return &apiv1.Lease{
		Kind:       apitransport.KindRole,
		AttemptId:  id,
		Generation: 1,
		WorkItem:   item,
		Role:       "author",
		Profile:    testProfile,
		Slots:      map[string]int32{"agent": slots},
	}
}

func releasedMark(t *testing.T, r *Runner, item string) (released, held bool) {
	t.Helper()
	err := r.db.QueryRow("SELECT released = 1 FROM work_items WHERE work_item = ?", item).Scan(&released)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return released, true
}

func TestRunnerRecordsWorkItemBeforeItsDirectory(t *testing.T) {
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", buildHarness(t)))
	// Preparation, which creates the work directory, waits for a ready Nix
	// configuration, so the lease stays waiting and its directory is never created.
	r.nixReady = false
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{workItemLease("attempt", "1", 5)}})
	if _, held := releasedMark(t, r, "1"); !held {
		t.Fatal("receiving the lease did not record its work item")
	}
	if _, err := os.Stat(r.layout.workDir("1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("work directory exists before the attempt starts: %v", err)
	}
	if items := requestOnce(t, r).GetWorkItems(); !slices.Equal(items, []string{"1"}) {
		t.Fatalf("sync work items = %v, want [1]", items)
	}
}

func TestRunnerReleaseMarkFollowsAnswersAndLeases(t *testing.T) {
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", buildHarness(t)))
	r.nixReady = false
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{
		workItemLease("a1", "2", 5),
		workItemLease("b1", "1", 5),
	}})
	if items := requestOnce(t, r).GetWorkItems(); !slices.Equal(items, []string{"1", "2"}) {
		t.Fatalf("sync work items = %v, want [1 2] sorted", items)
	}

	// An unrecorded name is ignored, not inserted.
	receiveOnce(t, r, &apiv1.SyncResponse{Released: []string{"1", "9"}})
	if released, _ := releasedMark(t, r, "1"); !released {
		t.Fatal("answer naming item 1 did not set its mark")
	}
	if released, held := releasedMark(t, r, "2"); !held || released {
		t.Fatalf("item 2, which the answer did not name: released=%v held=%v", released, held)
	}
	if _, held := releasedMark(t, r, "9"); held {
		t.Fatal("an unrecorded released item gained a row")
	}
	if items := requestOnce(t, r).GetWorkItems(); !slices.Equal(items, []string{"1", "2"}) {
		t.Fatalf("sync work items = %v, want [1 2]", items)
	}

	// A later lease clears the mark, and a repeated answer sets it again.
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{workItemLease("b2", "1", 5)}})
	if released, _ := releasedMark(t, r, "1"); released {
		t.Fatal("a lease for item 1 left its mark set")
	}
	receiveOnce(t, r, &apiv1.SyncResponse{Released: []string{"1"}})
	receiveOnce(t, r, &apiv1.SyncResponse{Released: []string{"1"}})
	if released, _ := releasedMark(t, r, "1"); !released {
		t.Fatal("repeated release lost the mark")
	}

	// A lease in the same answer as the release wins, including on replay.
	answer := &apiv1.SyncResponse{Released: []string{"1"}, Granted: []*apiv1.Lease{workItemLease("b3", "1", 5)}}
	for i := range 2 {
		receiveOnce(t, r, answer)
		if released, held := releasedMark(t, r, "1"); !held || released {
			t.Fatalf("item 1 after delivery %d of the grant and release: released=%v held=%v", i+1, released, held)
		}
	}
	receiveOnce(t, r, &apiv1.SyncResponse{Stop: []string{"b1", "b2", "b3"}})
	receiveOnce(t, r, &apiv1.SyncResponse{Acknowledged: []string{"b1", "b2", "b3"}})
	if r.attempts["b3"] != nil {
		t.Fatal("runner kept attempt b3 after its result was acknowledged")
	}
	if released, held := releasedMark(t, r, "1"); !held || released {
		t.Fatalf("item 1 after all its attempts were acknowledged: released=%v held=%v", released, held)
	}
}

func TestRunnerForgetsOnlyReleasedWorkItems(t *testing.T) {
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", buildHarness(t)))
	receiveOnce(t, r, &apiv1.SyncResponse{
		Granted:  []*apiv1.Lease{workItemLease("a1", "1", 5), workItemLease("b1", "2", 5)},
		Released: []string{"2"},
	})
	if err := r.forgetWorkItem("1"); err != nil {
		t.Fatal(err)
	}
	if _, held := releasedMark(t, r, "1"); !held {
		t.Fatal("forgetWorkItem removed an unreleased row")
	}
	receiveOnce(t, r, &apiv1.SyncResponse{Released: []string{"2"}})
	for range 2 {
		if err := r.forgetWorkItem("2"); err != nil {
			t.Fatal(err)
		}
	}
	if items := requestOnce(t, r).GetWorkItems(); !slices.Equal(items, []string{"1"}) {
		t.Fatalf("sync work items = %v, want [1]", items)
	}
}

type syncRecorder struct {
	apiv1.APIClient
	requests []*apiv1.SyncRequest
	answer   *apiv1.SyncResponse
}

func (c *syncRecorder) Ping(context.Context, *apiv1.PingRequest, ...grpc.CallOption) (*apiv1.PingResponse, error) {
	return &apiv1.PingResponse{RunnerName: "a"}, nil
}

func (c *syncRecorder) Sync(_ context.Context, req *apiv1.SyncRequest, _ ...grpc.CallOption) (*apiv1.SyncResponse, error) {
	c.requests = append(c.requests, req)
	return c.answer, nil
}

func TestRunnerSyncListsRecordedItemsAndTakesInReleases(t *testing.T) {
	client := &syncRecorder{answer: &apiv1.SyncResponse{Granted: []*apiv1.Lease{workItemLease("a1", "1", 5)}}}
	r := testRunner(t, runnerConfig(t, client, "a-token", buildHarness(t)))
	if err := r.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	client.answer = &apiv1.SyncResponse{Released: []string{"1"}}
	for range 2 {
		if err := r.sync(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got := client.requests[0].GetWorkItems(); len(got) != 0 {
		t.Fatalf("first sync listed %v, want none", got)
	}
	for i, req := range client.requests[1:] {
		if !slices.Equal(req.GetWorkItems(), []string{"1"}) {
			t.Fatalf("sync %d listed %v, want [1]", i+1, req.GetWorkItems())
		}
	}
	if released, _ := releasedMark(t, r, "1"); !released {
		t.Fatal("the answer naming item 1 did not set its mark")
	}
}

func TestRunnerSyncFailsWhenWorkItemsCannotBeRead(t *testing.T) {
	client := &syncRecorder{answer: &apiv1.SyncResponse{}}
	r := testRunner(t, Config{Client: client, Root: t.TempDir()})
	r.nixReady = false
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{workItemLease("a1", "1", 5)}})
	if err := r.db.Close(); err != nil {
		t.Fatal(err)
	}

	if err := r.sync(t.Context()); err == nil || !strings.Contains(err.Error(), "list held work items") {
		t.Errorf("sync error = %v, want a work item read failure", err)
	}
	if len(client.requests) != 0 {
		t.Fatalf("control plane received %d requests without a readable inventory, want none", len(client.requests))
	}
}
