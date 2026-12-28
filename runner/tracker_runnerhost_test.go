//go:build runnerhost && linux

package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/measures"
)

type sandboxTrackerHarness struct {
	agent.Harness
	binary []byte
}

func (h sandboxTrackerHarness) Prepare(spec agent.Spec) (agent.Launch, error) {
	// A repeated launch installs the same fixture bytes in its role's launch directory.
	if err := os.WriteFile(filepath.Join(spec.LaunchDir, "fake-harness"), h.binary, 0o700); err != nil {
		return agent.Launch{}, err
	}
	return h.Harness.Prepare(spec)
}

// Each role must reach the tool process through its actual mounts, pass
// arguments across both protocols, and still finish after a failed tool call.
func TestTrackerInSandbox(t *testing.T) {
	if _, err := os.Stat("/dev/net/tun"); err != nil {
		t.Skipf("the Agent profile needs /dev/net/tun: %v", err)
	}
	t.Setenv("CGO_ENABLED", "0")
	runnerBinary := buildSandboxRunner(t)
	harnessBinary, err := os.ReadFile(buildHarnessExecutable(t))
	if err != nil {
		t.Fatal(err)
	}

	const met = `{"status":"met","summary":null,"commit":null,"risks":null,"decisions":null,"follow_ups":null,"need":null,"met":{"account":"The repository already supplies the test input.","references":["flake.lock"]},"workflow":null,"journey":null}`
	for _, tc := range []struct{ role, result string }{
		{"reviewer", reviewerResult},
		{"checker", checkerBody(`{"finding":"1","holds":"no","reason":"The test case already passes.","origin":null,"trigger":null,"consequence":null,"confirmed":null,"duplicate":null,"group":null}`)},
		{"implementer", met},
	} {
		t.Run(tc.role, func(t *testing.T) {
			runTrackerInSandbox(t, runnerBinary, harnessBinary, tc.role, tc.result)
		})
	}
}

func runTrackerInSandbox(t *testing.T, runnerBinary string, harnessBinary []byte, role, result string) {
	t.Helper()
	const script = `{"Kind":"tool","Tool":{"Name":"search_issues","Arguments":{"query":"parser","state":"open","limit":3}}}
{"Kind":"tool","Tool":{"Name":"read_issue","Arguments":{"number":42}}}
{"Kind":"tool","Tool":{"Name":"read_issue","Arguments":{"number":42,"all_comments":true,"reviews":true}}}
{"Kind":"tool","Tool":{"Name":"read_issue","Arguments":{"number":503}}}
{"Kind":"tool","Tool":{"Name":"read_diff","Arguments":{"number":42,"paths":["parser.go"],"content":true}}}
`
	t.Setenv("GITHUB_TOKEN", testPushToken)
	t.Setenv("SETER_RUNNER_TOKEN", trackerRunnerToken)
	t.Setenv("SETER_TOKEN", "sentinel-maintainer-token")
	api := &trackerAPI{calls: make(chan trackerObservation, 5)}
	harness := sandboxTrackerHarness{fake.New("/launch/fake-harness", append([]byte(script), resultScript(t, result)...)), harnessBinary}
	r := sandboxFixtureRunner(t, runnerBinary, runnerConfig(t, api, trackerRunnerToken, harness))
	lease := testLease("sandbox-tracker", testRepo(t).main)
	lease.Role, lease.Generation = role, 8
	switch role {
	case "checker":
		lease.ResultContext = &apiv1.ResultContext{Elsewhere: []*apiv1.ResultContext_Finding{{}}}
	case "implementer":
		lease.RoundLimit = 1
		lease.Check = requestShell(`printf '%s\n' '{"status":"pass","summary":"green","failures":[]}'`)
	}
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
	waitForAttempts(t, r)
	uploadOnce(t, r)
	id, gen := lease.GetAttemptId(), lease.GetGeneration()
	report := readTestFile(t, r.layout.reports(lease.GetWorkItem(), id).log)
	if got := onlyReport(t, r).GetResult(); got.GetOutcome() != string(measures.OutcomeDone) || string(got.GetBody()) != result {
		t.Fatalf("attempt did not complete after a tool error: %v\n%s", got, report)
	}

	assertTrackerAPI(t, api, &apiv1.SearchIssuesRequest{AttemptId: id, Generation: gen, Query: "parser", State: "open", Limit: 3})
	assertTrackerAPI(t, api, &apiv1.ReadIssueRequest{AttemptId: id, Generation: gen, Number: 42})
	assertTrackerAPI(t, api, &apiv1.ReadIssueRequest{AttemptId: id, Generation: gen, Number: 42, AllComments: true, Reviews: true})
	assertTrackerAPI(t, api, &apiv1.ReadIssueRequest{AttemptId: id, Generation: gen, Number: 503})
	assertTrackerAPI(t, api, &apiv1.ReadDiffRequest{AttemptId: id, Generation: gen, Number: 42, Paths: []string{"parser.go"}, Content: true})

	want := []struct {
		tool, text string
		failed     bool
	}{
		{"search_issues", trackerSearchText, false},
		{"read_issue", trackerIssueText, false},
		{"read_issue", trackerThreadText, false},
		{"read_issue", "rpc error: code = DeadlineExceeded desc = " + trackerAPIError, true},
		{"read_diff", trackerDiffText, false},
	}
	count := 0
	for line := range strings.Lines(report) {
		var got struct {
			Tool  string
			Tools []string
			Text  string
			Error bool
		}
		if json.Unmarshal([]byte(line), &got) != nil || got.Tool == "" {
			continue
		}
		if count >= len(want) {
			t.Fatalf("unexpected extra tool result: %s", line)
		}
		if expected := want[count]; got.Tool != expected.tool || got.Text != expected.text || got.Error != expected.failed {
			t.Errorf("tool result %d: got %s, error %t, %d text bytes; want %s, error %t, %d text bytes",
				count+1, got.Tool, got.Error, len(got.Text), expected.tool, expected.failed, len(expected.text))
		}
		slices.Sort(got.Tools)
		if !slices.Equal(got.Tools, []string{"read_diff", "read_issue", "search_issues"}) {
			t.Errorf("tool list = %v, want the three tracker reads", got.Tools)
		}
		count++
	}
	if count != len(want) {
		t.Errorf("received %d tool results, want %d:\n%s", count, len(want), report)
	}
	units := r.units.(*processUnits)
	assertTrackerLaunch(t, r, units, units.spec(unitPrefix+id))
}
