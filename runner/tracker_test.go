package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/runnerclient"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

const (
	trackerRunnerToken = "sentinel-tracker-runner-token"
	trackerSearchText  = "#42 pull open 1.00 Fix parser\n"
	trackerIssueText   = "Admitted <&> déjà vu\n[comment by example withheld]\nomitted: 2 earlier comments; call read_issue with all_comments=true\nomitted: 1 review; call read_issue with reviews=true\n"
	trackerThreadText  = "Earlier admitted comment\n[comment by example withheld]\nreviews\nAdmitted review\n"
	trackerAPIError    = "tracker fixture deadline"
)

var trackerDiffText = "#42 head judged-head, 100 files changed\n--- parser.go\n" +
	strings.Repeat("+fmt.Println(\"<&> déjà vu\")\n", 1900) + "+// end of selected patch\n"

type trackerObservation struct {
	request   proto.Message
	auth      []string
	remaining time.Duration
}

type trackerAPI struct {
	uploadClient
	calls chan trackerObservation
}

func (api *trackerAPI) record(ctx context.Context, request proto.Message) {
	md, _ := metadata.FromOutgoingContext(ctx)
	deadline, _ := ctx.Deadline()
	select {
	case api.calls <- trackerObservation{request, md.Get("authorization"), time.Until(deadline)}:
	case <-ctx.Done():
	}
}

func (api *trackerAPI) SearchIssues(ctx context.Context, req *apiv1.SearchIssuesRequest, _ ...grpc.CallOption) (*apiv1.SearchIssuesResponse, error) {
	api.record(ctx, req)
	return &apiv1.SearchIssuesResponse{Text: trackerSearchText}, nil
}

func (api *trackerAPI) ReadIssue(ctx context.Context, req *apiv1.ReadIssueRequest, _ ...grpc.CallOption) (*apiv1.ReadIssueResponse, error) {
	api.record(ctx, req)
	if req.GetNumber() == 503 {
		return nil, status.Error(codes.DeadlineExceeded, trackerAPIError)
	}
	if req.GetAllComments() && req.GetReviews() {
		return &apiv1.ReadIssueResponse{Text: trackerThreadText}, nil
	}
	return &apiv1.ReadIssueResponse{Text: trackerIssueText}, nil
}

func (api *trackerAPI) ReadDiff(ctx context.Context, req *apiv1.ReadDiffRequest, _ ...grpc.CallOption) (*apiv1.ReadDiffResponse, error) {
	api.record(ctx, req)
	return &apiv1.ReadDiffResponse{Text: trackerDiffText}, nil
}

func assertTrackerAPI(t *testing.T, api *trackerAPI, want proto.Message) {
	t.Helper()
	call := waitFor(t, api.calls)
	if !proto.Equal(call.request, want) {
		t.Errorf("API request = %v, want %v", call.request, want)
	}
	if !slices.Equal(call.auth, []string{"Bearer " + trackerRunnerToken}) {
		t.Error("tracker request did not use the runner's bearer token")
	}
	if remaining := call.remaining; remaining <= 0 || remaining > 10*time.Second {
		t.Errorf("tracker call has %v left on its deadline, want up to 10 seconds", remaining)
	}
}

// Decoding a request's lease fields, or using any identity other than the
// socket's own lease, would give a different recorded API request.
func TestTrackerUsesSocketLease(t *testing.T) {
	t.Setenv("GH_TOKEN", testPushToken)
	t.Setenv("SETER_RUNNER_TOKEN", trackerRunnerToken)
	t.Setenv("SETER_TOKEN", "sentinel-maintainer-token")
	api := &trackerAPI{calls: make(chan trackerObservation, 6)}
	first, releaseFirst := gateDecode(t, buildHarness(t))
	second, releaseSecond := gateDecode(t, first.Harness)
	cfg := runnerConfig(t, api, trackerRunnerToken, first)
	cfg.Root = servicesRoot(t)
	cfg.Slots["agent"] = 2
	cfg.Harnesses["another"] = second
	cfg.Agent.Models["another/m"] = "model-a"
	r := testRunner(t, cfg)
	main := testRepo(t).main
	a, b := testLease("first", main), testLease("second", main)
	a.Generation, b.Generation = 7, 12
	b.WorkItem, b.Profile = "2", "another/m/default"
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{a, b}})
	t.Cleanup(func() {
		releaseFirst()
		releaseSecond()
		waitForAttempts(t, r)
	})
	waitFor(t, first.started)
	waitFor(t, second.started)

	units := r.units.(*processUnits)
	for _, execution := range []struct{ lease, other *apiv1.Lease }{{a, b}, {b, a}} {
		id, gen := execution.lease.GetAttemptId(), execution.lease.GetGeneration()
		socket := boundSocket(t, units, id)
		foreign := fmt.Sprintf(`"attempt_id":%q,"generation":%d`, execution.other.GetAttemptId(), execution.other.GetGeneration())
		send := func(tool, args string) runnerclient.TrackerReply {
			t.Helper()
			return sendTrackerCall(t, socket, runnerclient.TrackerCall{
				Tool:      tool,
				Arguments: json.RawMessage("{" + foreign + "," + args + "}"),
			})
		}
		reply := send(runnerclient.ReadIssue, `"number":42`)
		if reply.Text != trackerIssueText || reply.Error != "" {
			t.Errorf("read issue = %+v, want unmodified admitted text", reply)
		}
		assertTrackerAPI(t, api, &apiv1.ReadIssueRequest{AttemptId: id, Generation: gen, Number: 42})
		reply = send(runnerclient.ReadIssue, `"number":503`)
		if reply.Text != "" || !strings.Contains(reply.Error, "DeadlineExceeded") || !strings.Contains(reply.Error, trackerAPIError) {
			t.Errorf("failed read = %+v, want the API status and message", reply)
		}
		assertTrackerAPI(t, api, &apiv1.ReadIssueRequest{AttemptId: id, Generation: gen, Number: 503})
		reply = send(runnerclient.ReadDiff, `"number":42,"paths":["parser.go"],"content":true`)
		if reply.Text != trackerDiffText || reply.Error != "" {
			t.Errorf("read diff returned %d bytes and error %q, want %d unmodified bytes", len(reply.Text), reply.Error, len(trackerDiffText))
		}
		assertTrackerAPI(t, api, &apiv1.ReadDiffRequest{AttemptId: id, Generation: gen, Number: 42, Paths: []string{"parser.go"}, Content: true})

		unit := units.spec(unitPrefix + id)
		assertTrackerLaunch(t, r, units, unit)
	}
}

func sendTrackerCall(t *testing.T, socket string, call runnerclient.TrackerCall) runnerclient.TrackerReply {
	t.Helper()
	conn := dialService(t, socket)
	if _, err := fmt.Fprintln(conn, sandboxlayout.TrackerCommand); err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(conn).Encode(call); err != nil {
		t.Fatal(err)
	}
	var reply runnerclient.TrackerReply
	if err := json.NewDecoder(conn).Decode(&reply); err != nil {
		t.Fatal(err)
	}
	return reply
}

func assertTrackerLaunch(t *testing.T, r *Runner, units *processUnits, unit unitSpec) {
	t.Helper()
	index := slices.Index(unit.Argv, filepath.Join(sandboxlayout.RunnerBinDir, sandboxlayout.TrackerCommand))
	if index < 2 || unit.Argv[index-2] != "--ro-bind" || unit.Argv[index-1] != r.executable {
		t.Fatalf("no read-only tracker executable bind in %q", unit.Argv)
	}
	if len(unit.Needs.CredentialPaths) != 0 {
		t.Errorf("fake attempt asked for credential mounts: %q", unit.Needs.CredentialPaths)
	}
	secrets := []string{trackerRunnerToken, testPushToken, "sentinel-maintainer-token"}
	launch := strings.Join(unit.Argv, "\x00") + strings.Join(unit.Env, "\x00") + string(units.stdin(unit.Name))
	for _, secret := range secrets {
		if strings.Contains(launch, secret) {
			t.Error("credential reached the attempt launch")
		}
	}
	if err := filepath.WalkDir(unit.Dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, secret := range secrets {
			if bytes.Contains(data, []byte(secret)) {
				t.Errorf("credential in launch file %s", path)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
