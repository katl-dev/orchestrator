package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/sandboxlayout"
	"github.com/katl-dev/orchestrator/target"
)

type shortRequestWait struct{ agent.Harness }

const fixtureRequestWait = 400 * time.Millisecond

func (h shortRequestWait) Capabilities() agent.Capabilities {
	caps := h.Harness.Capabilities()
	caps.CommandWait = fixtureRequestWait
	return caps
}

type requestFixture struct {
	r                                  *Runner
	lease                              *apiv1.Lease
	units                              *processUnits
	socket, worktree, reports, release string
	cancel                             context.CancelFunc
}

func newRequestFixture(t *testing.T, runtime, requestTime time.Duration, setup func(*Runner, *apiv1.Lease)) requestFixture {
	t.Helper()
	release := filepath.Join(t.TempDir(), "release")
	script := workerScript(deliveryBody, passingCheck, true, "", 11)
	h := &deliveryHarness{Harness: fake.New(buildHarnessExecutable(t), script).WithPause(3, release)}
	cfg := runnerConfig(t, &uploadClient{}, "a-token", shortRequestWait{h})
	cfg.Root = servicesRoot(t)
	r := testRunner(t, cfg)
	u := r.units.(*processUnits)
	h.runner = r
	h.worktree = r.layout.worktree("1")
	r.loadRole = roleWithTurnLimits(runtime, requestTime)
	repo := testRepo(t)
	head := repo.commit(t, "branch", map[string]string{"branch-file": "committed on branch\n"})
	lease := testLease("attempt", head)
	lease.Role, lease.RoundLimit = "implementer", 1
	lease.Check = requestShell(fmt.Sprintf("printf '%%s\\n' '%s'", strings.TrimSpace(passingCheck)))
	if setup != nil {
		setup(r, lease)
	}
	ctx, cancel := context.WithCancel(t.Context())
	r.runCtx = ctx
	t.Cleanup(func() {
		cancel()
		waitForAttempts(t, r)
	})
	if err := r.receive(ctx, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "request fixture to start", func() bool {
		return u.startCount(unitPrefix+lease.GetAttemptId()) == 1
	})
	return requestFixture{
		r:        r,
		lease:    lease,
		units:    u,
		release:  release,
		cancel:   cancel,
		socket:   boundSocket(t, u, lease.GetAttemptId()),
		worktree: r.layout.worktree(lease.GetWorkItem()),
		reports:  r.layout.requestsDir(lease),
	}
}

func requestShell(script string) *apiv1.Command {
	return &apiv1.Command{Args: []string{"/bin/sh", "-ec", script}}
}

func requestGate(name, script string) *apiv1.Gate {
	return &apiv1.Gate{
		Name:          name,
		Command:       requestShell(script),
		TimeoutMillis: 10_000,
		Request:       &apiv1.GateRequest{Select: "^Test[A-Za-z0-9_]+$", Max: 1},
	}
}

func (f requestFixture) call(t *testing.T, want int, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var out bytes.Buffer
	got, err := callRequest(ctx, f.socket, args, &out)
	if err != nil || got != want {
		t.Fatalf("request %v = %d, %v: %s", args, got, err, out.String())
	}
	return out.String()
}

var runningRequestLine = regexp.MustCompile(`(?m)^request ([1-9][0-9]*) is still running\n\z`)

// callFirstUntilDone sends the supplied command and follows any still-running
// reply with a wait for the request number it names.
// The caller bounds the whole operation with ctx.
func (f requestFixture) callFirstUntilDone(t *testing.T, ctx context.Context, want int, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	command := args
	for {
		got, err := callRequest(ctx, f.socket, command, &out)
		if err == nil && got == 0 {
			if match := runningRequestLine.FindSubmatchIndex(out.Bytes()); match != nil {
				command = []string{"wait", string(out.Bytes()[match[2]:match[3]])}
				// Keep the request number printed by the initial gate or build.
				out.Truncate(match[0])
				continue
			}
		}
		if err != nil || got != want {
			t.Fatalf("request %v = %d, %v: %s", args, got, err, out.String())
		}
		return out.String()
	}
}

// complete follows a request to its final status within a 10-second deadline.
func (f requestFixture) complete(t *testing.T, want int, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	return f.callFirstUntilDone(t, ctx, want, args...)
}

func (f requestFixture) finish(t *testing.T) {
	t.Helper()
	writeTestFile(t, f.release, "")
	waitForAttempts(t, f.r)
}

func TestRequestsUseTheLiveWorktreeAndKeepReports(t *testing.T) {
	// Reject a fresh checkout, a diff against HEAD alone, and artifact cleanup
	// that either runs too early or leaks artifacts across builds.
	// Delay the gate report so the client must follow the running request.
	const gate = `
IFS= read -r input || :
case "$input" in *'"changed":['*'"branch-file"'*'"local-edit"'*']'*) ;; *) exit 5 ;; esac
case "$input" in *'"select":["TestInstall"]'*) ;; *) exit 6 ;; esac
evidence=${input#*'"evidence":"'}
evidence=${evidence%%'"'*}
test -d "$evidence"
IFS= read -r edit < local-edit
sleep 0.5
printf 'TestInstall PASS: %s\n' "$edit" > "$evidence/test-summary.txt"
printf '%s\n' '{"status":"pass","summary":"targeted gate passed","failures":[]}'
`
	const build = `
IFS= read -r input || :
case "$input" in *'"id":"attempt-r'[0-9]'"'*) ;; *) exit 6 ;; esac
output=${input#*'"output":"'}
output=${output%%'"'*}
IFS= read -r edit < local-edit
printf '%s\n' "$edit" > "$output/image"
printf '%s\n' '{"artifacts":["image"]}'
`
	f := newRequestFixture(t, 0, 10*time.Second, func(r *Runner, lease *apiv1.Lease) {
		lease.Gates = []*apiv1.Gate{requestGate("vm-targeted", gate)}
		lease.Gates[0].Requires = []string{"kvm"}
		lease.JourneyBuild, lease.JourneyTimeoutMillis = requestShell(build), 10_000
	})
	writeTestFile(t, filepath.Join(f.worktree, "local-edit"), "working copy\n")
	list := f.call(t, 0, "list")
	for _, want := range []string{"build", "available", "gate vm-targeted", "10s", "^Test"} {
		if !strings.Contains(list, want) {
			t.Errorf("request list omitted %q: %s", want, list)
		}
	}
	if out := f.complete(t, 0, "gate", "vm-targeted", "TestInstall"); !strings.HasPrefix(out, "1\n") ||
		!strings.Contains(out, "targeted gate passed") || !strings.Contains(out, "\nTree ") ||
		!strings.HasSuffix(out, "/requests/1\n") {
		t.Fatalf("gate response = %s", out)
	}
	if got := readTestFile(t, filepath.Join(f.reports, "1/evidence/test-summary.txt")); got != "TestInstall PASS: working copy\n" {
		t.Errorf("gate evidence = %s", got)
	}
	f.checkOutputMount(t, "1", "evidence")
	for _, n := range []string{"2", "3"} {
		if out := f.complete(t, 0, "build"); !strings.HasPrefix(out, n+"\n") || !strings.Contains(out, "Build passed") {
			t.Fatalf("build response = %s", out)
		}
		if got := readTestFile(t, filepath.Join(f.reports, n, "artifacts/image")); got != "working copy\n" {
			t.Errorf("artifact = %s", got)
		}
		f.checkOutputMount(t, n, "artifacts")
	}
	assertRemovalAbsent(t, filepath.Join(f.reports, "2/artifacts"))
	// Finishing with a passing push also cleans the last build's artifacts.
	f.finish(t)
	if got := f.r.attempts[f.lease.GetAttemptId()].result.GetOutcome(); got != "done" {
		t.Fatalf("attempt outcome = %q, want done", got)
	}
	assertRemovalAbsent(t, filepath.Join(f.reports, "3/artifacts"))
	if _, err := os.Stat(filepath.Join(f.reports, "2/report.json")); err != nil {
		t.Fatal(err)
	}
	records, err := f.r.pendingCommandResults(f.lease.GetAttemptId())
	if err != nil || len(records) != 1 || records[0].GetName() != "check-1" {
		t.Fatalf("only the final check should record a command result: %v, %v", records, err)
	}
}

// An oversized document must fail only its request, releasing the build slot.
func TestRequestsRejectOversizedDocumentsAndContinue(t *testing.T) {
	large := fmt.Sprintf("head -c %d /dev/zero", target.MaxCommandDocumentBytes+1)
	f := newRequestFixture(t, 0, 10*time.Second, func(_ *Runner, lease *apiv1.Lease) {
		lease.JourneyBuild, lease.JourneyTimeoutMillis = requestShell(large), 10_000
		lease.Gates = []*apiv1.Gate{
			requestGate("large", large),
			requestGate("small", `printf '%s\n' '{"status":"pass","summary":"small gate passed","failures":[]}'`),
		}
	})
	sizeError := fmt.Sprintf("exceeds %d bytes", target.MaxCommandDocumentBytes)
	for i, tc := range []struct {
		args   []string
		status int
		want   string
	}{
		{[]string{"build"}, 1, sizeError},
		{[]string{"gate", "large"}, 1, sizeError},
		{[]string{"gate", "small"}, 0, "small gate passed"},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		var out bytes.Buffer
		status, err := callRequest(ctx, f.socket, tc.args, &out)
		for err == nil && status == 0 && strings.Contains(out.String(), "still running") {
			out.Reset()
			status, err = callRequest(ctx, f.socket, []string{"wait", strconv.Itoa(i + 1)}, &out)
		}
		cancel()
		if err != nil || status != tc.status || !strings.Contains(out.String(), tc.want) {
			t.Fatalf("request %v = %d, %v: %s", tc.args, status, err, &out)
		}
	}
	f.finish(t)
	if got := f.r.attempts[f.lease.GetAttemptId()].result.GetOutcome(); got != "done" {
		t.Fatalf("attempt outcome = %q, want done", got)
	}
	select {
	case err := <-f.r.failures:
		t.Fatal(err)
	default:
	}
}

// The Check profile must expose only the output directory, so a gate or build
// cannot replace the files the runner reopens after the command exits.
func (f requestFixture) checkOutputMount(t *testing.T, number, output string) {
	t.Helper()
	folder := filepath.Join(f.reports, number)
	want := filepath.Join(folder, output)
	var mounts []string
	argv := f.units.spec(checkPrefix + f.lease.GetAttemptId()).Argv
	for i := range argv {
		if argv[i] == "--bind" && i+2 < len(argv) &&
			(argv[i+1] == folder || strings.HasPrefix(argv[i+1], folder+"/")) {
			mounts = append(mounts, argv[i+1], argv[i+2])
		}
	}
	if !slices.Equal(mounts, []string{want, want}) {
		t.Errorf("request output mounts = %q, want only %q at its own path", mounts, want)
	}
}

func TestRequestsRefuseMissingTimeoutBeforeAdmission(t *testing.T) {
	// Reject a build-only check and a check that runs after request time,
	// reports, or the previous build's artifacts have already been touched.
	const build = `
IFS= read -r input || :
output=${input#*'"output":"'}
output=${output%%'"'*}
printf '%s\n' 'previous build' > "$output/image"
printf '%s\n' '{"artifacts":["image"]}'
`
	f := newRequestFixture(t, 0, 10*time.Second, func(_ *Runner, lease *apiv1.Lease) {
		lease.JourneyBuild, lease.JourneyTimeoutMillis = requestShell(build), 10_000
		gate := requestGate("vm", "exit 99")
		gate.TimeoutMillis = 0
		lease.Gates = []*apiv1.Gate{gate}
	})
	out := f.call(t, 0, "build")
	for strings.Contains(out, "still running") {
		out = f.call(t, 0, "wait", "1")
	}
	if !strings.Contains(out, "Build passed") {
		t.Fatalf("initial build response = %s", out)
	}

	f.r.mu.Lock()
	id := f.lease.GetAttemptId()
	a := f.r.attempts[id]
	a.lease.JourneyTimeoutMillis = 0
	clock, sequence := a.clock, a.eventSequence
	f.r.mu.Unlock()
	requestTime := clock.timing().requestTime

	list := f.call(t, 0, "list")
	for _, name := range []string{"build", "gate vm"} {
		if !strings.Contains(list, name+" (0s, no timeout configured)") {
			t.Errorf("request list omitted the timeout diagnosis for %s: %s", name, list)
		}
	}
	if out := f.call(t, 2, "build"); out != "journeys.build has no command timeout\n" {
		t.Errorf("build refusal = %q", out)
	}
	if out := f.call(t, 2, "gate", "vm"); out != "vm has no command timeout\n" {
		t.Errorf("gate refusal = %q", out)
	}

	if got := clock.timing().requestTime; got != requestTime {
		t.Errorf("request time changed from %s to %s", requestTime, got)
	}
	if got := readTestFile(t, filepath.Join(f.reports, "1/artifacts/image")); got != "previous build\n" {
		t.Errorf("previous artifact = %q", got)
	}
	assertRemovalAbsent(t, filepath.Join(f.reports, "2"))
	events, err := f.r.storedRunnerEvents(id, sequence)
	if err != nil || len(events) != 2 {
		t.Fatalf("events after the initial build = %v, %v, want two refusals", events, err)
	}
	for _, entry := range events {
		var event requestEvent
		if err := json.Unmarshal(entry.Data, &event); err != nil || entry.Kind != apitransport.EventRequest || event.Action != "refused" {
			t.Errorf("expected only refusal events after the initial build, got %v, %v", entry, err)
		}
	}
	f.finish(t)
}

func TestRequestGateRejectsNonUTF8ChangedPath(t *testing.T) {
	// Reject silently sending a replacement character in the gate's input.
	f := newRequestFixture(t, 0, 10*time.Second, func(_ *Runner, lease *apiv1.Lease) {
		lease.Gates = []*apiv1.Gate{requestGate("vm", "exit 99")}
	})
	const path = "invalid-\xff"
	writeTestFile(t, filepath.Join(f.worktree, path), "uncommitted\n")
	out := f.complete(t, 1, "gate", "vm")
	if !strings.Contains(out, fmt.Sprintf("%q is not UTF-8", path)) {
		t.Errorf("gate response = %s", out)
	}
	if got := f.units.startCount(checkPrefix + f.lease.GetAttemptId()); got != 0 {
		t.Errorf("started %d gates with an unrepresentable path", got)
	}
	f.finish(t)
}

func TestRequestGateRejectsNonUTF8Selector(t *testing.T) {
	// Reject replacing an invalid byte before validation: ^Test would accept
	// the replacement character and start the gate with a different selector.
	f := newRequestFixture(t, 0, 10*time.Second, func(_ *Runner, lease *apiv1.Lease) {
		gate := requestGate("vm", fmt.Sprintf("printf '%%s\\n' '%s'", strings.TrimSpace(passingCheck)))
		gate.Request.Select = "^Test"
		lease.Gates = []*apiv1.Gate{gate}
	})
	const reason = `argument 3 is not valid UTF-8: "Test\xff"`
	if out := f.call(t, 2, "gate", "vm", "Test\xff"); out != reason+"\n" {
		t.Fatalf("refusal = %q, want %q", out, reason)
	}
	id := f.lease.GetAttemptId()
	events, err := f.r.storedRunnerEvents(id, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Kind != apitransport.EventRequest {
		t.Fatalf("records = %v, want one request event", events)
	}
	var event requestEvent
	if err := json.Unmarshal(events[0].Data, &event); err != nil {
		t.Fatal(err)
	}
	if event.Action != "refused" || event.Reason != reason || event.Selectors != nil || event.Operation != "" {
		t.Fatalf("record = %+v, want a refusal with the original byte escaped", event)
	}
	if n := f.units.startCount(checkPrefix + id); n != 0 {
		t.Fatalf("started %d units for the refused request", n)
	}
	if out := f.call(t, 0, "gate", "vm", "TestOK"); !strings.HasPrefix(out, "1\n") {
		t.Fatalf("valid gate response = %q, want request 1 to start", out)
	}
	waitUntil(t, "valid gate unit to start", func() bool {
		return f.units.startCount(checkPrefix+id) == 1
	})
	f.finish(t)
}

func TestRequestsFromAnOlderClient(t *testing.T) {
	// Reject decoding an adopted turn's plain strings as base64, or letting
	// its JSON encoder's replacement character reach a permissive gate.
	const gate = `
IFS= read -r input || :
case "$input" in *'"select":["TestOK"]'*) ;; *) exit 6 ;; esac
printf '%s\n' '{"status":"pass","summary":"legacy gate passed","failures":[]}'
`
	f := newRequestFixture(t, 0, 10*time.Second, func(_ *Runner, lease *apiv1.Lease) {
		vm := requestGate("vm", gate)
		vm.Request.Select = "^Test"
		lease.Gates = []*apiv1.Gate{vm}
	})
	call := func(want int, args ...string) string {
		conn := dialService(t, f.socket)
		defer func() { _ = conn.Close() }()
		if _, err := fmt.Fprintln(conn, requestService); err != nil {
			t.Fatal(err)
		}
		if err := json.NewEncoder(conn).Encode(args); err != nil {
			t.Fatal(err)
		}
		decoder := json.NewDecoder(conn)
		var out strings.Builder
		for {
			var reply requestReply
			if err := decoder.Decode(&reply); err != nil {
				t.Fatal(err)
			}
			out.WriteString(reply.Text)
			if reply.Final {
				if reply.Status != want {
					t.Fatalf("legacy request %q = %d, want %d: %s", args, reply.Status, want, out.String())
				}
				return out.String()
			}
		}
	}
	if out := call(0, "list"); !strings.Contains(out, "gate vm") {
		t.Fatalf("legacy list response = %q, want gate vm", out)
	}
	if out := call(2, "gate", "vm", "Test\xff"); !strings.Contains(out, "argument 3 may contain invalid UTF-8") {
		t.Fatalf("legacy refusal = %q, want an invalid UTF-8 diagnostic", out)
	}
	if out := call(0, "gate", "vm", "TestOK"); !strings.HasPrefix(out, "1\n") {
		t.Fatalf("legacy gate response = %q, want request 1 to start", out)
	}
	if out := call(0, "wait", "1"); !strings.Contains(out, "legacy gate passed") {
		t.Fatalf("legacy wait response = %q, want the gate report", out)
	}
	f.finish(t)
}

func TestRequestReleasesBuildSlotToRunner(t *testing.T) {
	// Reject starting other work under the request listener's context.
	const waitScript = `
while ! test -f %q; do sleep 0.02; done
printf '%%s\n' '{"status":"pass","summary":"gate passed","failures":[]}'
`
	dir := t.TempDir()
	requestRelease := filepath.Join(dir, "request-release")
	queuedRelease := filepath.Join(dir, "queued-release")
	f := newRequestFixture(t, 0, 20*time.Second, func(_ *Runner, lease *apiv1.Lease) {
		lease.Gates = []*apiv1.Gate{requestGate("vm", fmt.Sprintf(waitScript, requestRelease))}
	})
	f.call(t, 0, "gate", "vm")
	queued := testLease("queued-gate", f.lease.GetStartHead())
	queued.WorkItem = "2"
	queued.Slots = map[string]int32{"build": 1}
	queued.Kind = apitransport.KindGate
	queued.RunGate = requestGate("queued", fmt.Sprintf(waitScript, queuedRelease))
	receiveOnce(t, f.r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{queued}})
	writeTestFile(t, requestRelease, "")
	waitUntil(t, "the request to free the slot for the queued gate", func() bool {
		return f.units.startCount(checkPrefix+queued.GetAttemptId()) == 1
	})
	if err := <-f.r.removeServices(f.lease.GetAttemptId()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, queuedRelease, "")
	f.finish(t)
	if got := f.r.attempts[queued.GetAttemptId()].result.GetGate().GetStatus(); got != "pass" {
		t.Fatalf("queued gate status = %q after closing the request listener", got)
	}
}

func TestRequestedGatePreservesTimeoutAndStartTreeLocations(t *testing.T) {
	// Reject truncating the leased timeout and validating report locations
	// against either HEAD or files modified by the gate itself.
	const timeout = 10*time.Second + 123*time.Microsecond
	const script = `
rm local-edit
printf '%s\n' generated > generated.txt
printf '%s' '{"status":"fail","summary":"targeted gate failed","failures":[
 {"name":"edit","path":"local-edit","line":2,"message":"present in the starting tree"},
 {"name":"generated","path":"generated.txt","line":1,"message":"created by the gate"}
]}'
exit 1
`
	f := newRequestFixture(t, 0, 10*time.Second, func(_ *Runner, lease *apiv1.Lease) {
		gate := requestGate("vm", script)
		gate.TimeoutNanos = timeout.Nanoseconds()
		lease.Gates = []*apiv1.Gate{gate}
	})
	writeTestFile(t, filepath.Join(f.worktree, "local-edit"), "first\nsecond")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	out := f.callFirstUntilDone(t, ctx, 1, "gate", "vm")
	if !strings.Contains(out, "local-edit:2") || strings.Contains(out, "generated.txt:1") {
		t.Errorf("gate response = %s", out)
	}
	spec := f.units.spec(checkPrefix + f.lease.GetAttemptId())
	if spec.Runtime != timeout {
		t.Errorf("gate runtime = %v, want %v", spec.Runtime, timeout)
	}
	f.finish(t)
}

func TestRequestRepliesAfterSlowAdmission(t *testing.T) {
	// Reject a write deadline that starts before admission and turns a
	// started request into an EOF before the client gets its number.
	f := newRequestFixture(t, 0, 10*time.Second, func(_ *Runner, lease *apiv1.Lease) {
		lease.Gates = []*apiv1.Gate{requestGate("slow", "exec sleep 30")}
	})
	f.r.mu.Lock()
	time.AfterFunc(fixtureRequestWait+100*time.Millisecond, f.r.mu.Unlock)
	if out := f.call(t, 0, "gate", "slow"); out != "1\nrequest 1 is still running\n" {
		t.Fatalf("gate response = %q", out)
	}
	f.finish(t)
}

func TestRequestRefusalsAndDisconnectedWait(t *testing.T) {
	// Reject allowing illegal operations, a second concurrent request, and
	// cancelling a running operation when its first client closes.
	const gate = `
while ! test -f ignored/gate-release; do sleep 0.02; done
printf '%s\n' '{"status":"pass","summary":"gate finished","failures":[]}'
`
	f := newRequestFixture(t, 0, 10*time.Second, func(r *Runner, lease *apiv1.Lease) {
		plain := requestGate("plain", gate)
		plain.Request = nil
		missing := requestGate("gpu", gate)
		missing.Requires = []string{"gpu"}
		lease.Gates = []*apiv1.Gate{requestGate("vm", gate), plain, missing}
	})
	for _, tc := range []struct {
		args   []string
		reason string
	}{
		{[]string{"world"}, "usage: request"},
		{[]string{"gate", "vm", "invalid"}, "does not match"},
		{[]string{"gate", "vm", "TestOne", "TestTwo"}, "at most 1"},
		{[]string{"gate", "plain"}, "not requestable"},
		{[]string{"gate", "ci"}, "not requestable"},
		{[]string{"gate", "gpu"}, "runner lacks gpu"},
	} {
		if out := f.call(t, 2, tc.args...); !strings.Contains(out, tc.reason) || strings.Count(out, "\n") != 1 {
			t.Errorf("refusal = %q, want one line mentioning %q", out, tc.reason)
		}
	}
	if out := f.call(t, 0, "list"); !strings.Contains(out, "runner lacks gpu") {
		t.Errorf("request list omitted missing labels: %s", out)
	}
	conn := dialService(t, f.socket)
	_, _ = fmt.Fprintln(conn, requestService)
	if err := json.NewEncoder(conn).Encode(requestArguments{Args: [][]byte{[]byte("gate"), []byte("vm"), []byte("TestInstall")}}); err != nil {
		t.Fatal(err)
	}
	var first requestReply
	if err := json.NewDecoder(conn).Decode(&first); err != nil || first.Text != "1\n" {
		t.Fatalf("start = %+v, %v", first, err)
	}
	_ = conn.Close()
	if out := f.call(t, 2, "gate", "vm"); !strings.Contains(out, "already in flight") {
		t.Errorf("second request = %s", out)
	}
	argv := f.units.spec(unitPrefix + f.lease.GetAttemptId()).Argv
	if !slices.Contains(argv, sandboxlayout.RequestWaitEnv) || !slices.Contains(argv, fixtureRequestWait.String()) {
		t.Fatalf("agent has no command wait: %v", argv)
	}
	at := time.Now()
	if out := f.call(t, 0, "wait", "1"); !strings.Contains(out, "still running") || time.Since(at) > fixtureRequestWait+50*time.Millisecond {
		t.Fatalf("wait after %s: %s", time.Since(at), out)
	}
	writeTestFile(t, filepath.Join(f.worktree, "ignored/gate-release"), "")
	if out := f.complete(t, 0, "wait", "1"); !strings.Contains(out, "gate finished") {
		t.Fatalf("wait after disconnect = %s", out)
	}
	f.finish(t)
	var refused, started, ended, turns int
	events, err := f.r.storedRunnerEvents(f.lease.GetAttemptId(), 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range events {
		if entry.Kind == apitransport.EventTurn {
			turns++
			var timing turnEvent
			if err := json.Unmarshal(entry.Data, &timing); err != nil || timing.RequestMillis < 100 || timing.RuntimeMillis <= 0 {
				t.Errorf("turn timing = %+v, %v", timing, err)
			}
			continue
		}
		var event requestEvent
		if err := json.Unmarshal(entry.Data, &event); err != nil || entry.Kind != apitransport.EventRequest {
			t.Fatalf("record = %v, %v", entry, err)
		}
		switch event.Action {
		case "refused":
			refused++
		case "started":
			started++
		case "ended":
			ended++
			if event.Outcome != "pass" || event.Tree == "" || event.Environment == "" ||
				event.ExitStatus == nil || *event.ExitStatus != 0 || event.MachineDigest == "" {
				t.Errorf("incomplete record: %+v", event)
			}
		}
	}
	if refused != 7 || started != 1 || ended != 1 || turns != 1 {
		t.Fatalf("got %d refusals, %d starts, %d ends and %d turns", refused, started, ended, turns)
	}
}

func TestRequestLeavesBuildCapacityForWaitingWork(t *testing.T) {
	// Reject counting held slots alone and pausing the clock on slot refusal.
	f := newRequestFixture(t, 900*time.Millisecond, 5*time.Second, func(_ *Runner, lease *apiv1.Lease) {
		lease.Gates = []*apiv1.Gate{requestGate("vm", "exit 99")}
	})
	r := f.r
	r.mu.Lock()
	r.enqueue(&attempt{lease: testLease("waiting", f.lease.GetStartHead()), phase: waiting})
	r.mu.Unlock()
	if out := f.call(t, 2, "gate", "vm"); !strings.Contains(out, "no build slot") {
		t.Fatal(out)
	}
	r.mu.Lock()
	r.waiting = nil
	r.mu.Unlock()
	waitForAttempts(t, r)
	if got := f.units.startCount(checkPrefix + f.lease.GetAttemptId()); got != 0 {
		t.Fatalf("%d operations started for the refused request", got)
	}
	events, err := r.storedRunnerEvents(f.lease.GetAttemptId(), 0)
	if err != nil || len(events) != 3 || events[2].Kind != apitransport.EventTerminal {
		t.Fatalf("events after expiration = %v, %v", events, err)
	}
	var terminal apitransport.TerminalReport
	if err := json.Unmarshal(events[2].Data, &terminal); err != nil || terminal.Cause != apitransport.CauseTimeout {
		t.Fatalf("terminal timeout = %+v, %v", terminal, err)
	}
	var timing turnEvent
	if json.Unmarshal(events[1].Data, &timing) != nil || !timing.LimitReached || timing.RequestMillis != 0 {
		t.Fatalf("slot refusal held the clock: %+v", timing)
	}
}

func TestRequestPausesTurnAndStopsAtItsOwnBudget(t *testing.T) {
	// A gate that runs longer than the turn runtime leaves the turn alive,
	// then exhausts the request budget and prevents the next request.
	const runtime = 900 * time.Millisecond
	f := newRequestFixture(t, runtime, 1700*time.Millisecond, func(_ *Runner, lease *apiv1.Lease) {
		lease.Gates = []*apiv1.Gate{requestGate("slow", "exec sleep 30")}
	})
	f.call(t, 0, "gate", "slow")
	time.Sleep(runtime)
	state, err := f.units.state(t.Context(), unitPrefix+f.lease.GetAttemptId())
	if err != nil || !state.Active {
		t.Fatalf("turn expired while the request was running: %+v, %v", state, err)
	}
	if out := f.complete(t, 1, "wait", "1"); !strings.Contains(out, "request runtime spent") {
		t.Fatal(out)
	}
	if out := f.call(t, 2, "gate", "slow"); !strings.Contains(out, "no request time") {
		t.Fatal(out)
	}
	f.finish(t)
}

type delayedRequestStop struct {
	*processUnits
	stopping, proceed chan struct{}
}

func (u delayedRequestStop) stop(ctx context.Context, name string) error {
	if name == checkPrefix+"attempt" && u.startCount(name) == 1 {
		close(u.stopping)
		<-u.proceed
	}
	return u.processUnits.stop(ctx, name)
}

func TestTurnWaitsForRequestUnitToStopBeforeChecking(t *testing.T) {
	// The request and check reuse the same temporary paths and unit name.
	stopping, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	f := newRequestFixture(t, 0, 10*time.Second, func(r *Runner, lease *apiv1.Lease) {
		r.units = delayedRequestStop{r.units.(*processUnits), stopping, release}
		lease.Gates = []*apiv1.Gate{requestGate("slow", "exec sleep 30")}
	})
	t.Cleanup(unblock)
	f.call(t, 0, "gate", "slow")
	writeTestFile(t, f.release, "")
	waitFor(t, stopping)
	time.Sleep(75 * time.Millisecond)
	if n := f.units.startCount(checkPrefix + f.lease.GetAttemptId()); n != 1 {
		t.Errorf("check started before the request's stop returned, starts = %d", n)
	}
	state, err := f.units.state(t.Context(), checkPrefix+f.lease.GetAttemptId())
	if err != nil || !state.Active {
		t.Fatalf("request missing during delayed stop: %+v, %v", state, err)
	}
	unblock()
	waitForAttempts(t, f.r)
	if n := f.units.startCount(checkPrefix + f.lease.GetAttemptId()); n != 2 {
		t.Fatalf("check never ran, starts = %d", n)
	}
}

func TestRequestReplayPreservesItsSequenceBeforeAndAfterTurnEnd(t *testing.T) {
	// A decoder that counts only harness events would replace one of the
	// request events with the subsequent result and renumber the rest.
	f := newRequestFixture(t, 0, 10*time.Second, func(_ *Runner, lease *apiv1.Lease) {
		lease.Gates = []*apiv1.Gate{requestGate("vm", fmt.Sprintf("printf '%%s\\n' '%s'", strings.TrimSpace(passingCheck)))}
	})
	id := f.lease.GetAttemptId()
	waitUntil(t, "first harness event", func() bool {
		f.r.mu.Lock()
		defer f.r.mu.Unlock()
		return f.r.attempts[id].eventSequence == 1
	})
	uploadOnce(t, f.r)
	f.complete(t, 0, "gate", "vm")
	f.r.mu.Lock()
	a := f.r.attempts[id]
	original := slices.Clone(a.pending)
	acked := a.eventsAcked
	f.r.mu.Unlock()
	if acked != 1 || len(original) != 2 {
		t.Fatalf("acknowledged %d events, pending %v", acked, original)
	}
	f.cancel()
	waitForAttempts(t, f.r)
	onRestart := testRunner(t, f.r.cfg)
	onRestart.units = f.units
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() {
		cancel()
		waitForAttempts(t, onRestart)
	})
	if err := onRestart.adopt(ctx); err != nil {
		t.Fatal(err)
	}
	if out := f.call(t, 2, "wait", "1"); !strings.Contains(out, "runner restarted") {
		t.Fatal(out)
	}
	f.r = onRestart
	f.finish(t)
	afterTurn := slices.Clone(onRestart.attempts[id].pending)
	if len(afterTurn) != 6 || !proto.Equal(afterTurn[0], original[0]) ||
		!proto.Equal(afterTurn[1], original[1]) || afterTurn[2].Kind != apitransport.EventRequest || afterTurn[5].Kind != apitransport.EventTurn {
		t.Fatalf("events after adoption = %v, request events = %v", afterTurn, original)
	}
	for i, event := range afterTurn {
		if event.Sequence != int64(i)+2 {
			t.Fatalf("gap or duplicate in %v", afterTurn)
		}
	}
	endedReplay := testRunner(t, f.r.cfg)
	endedReplay.units = f.units
	if err := endedReplay.adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, endedReplay)
	if got := endedReplay.attempts[id].pending; !slices.EqualFunc(got, afterTurn, func(a, b *apiv1.AttemptEvent) bool {
		return proto.Equal(a, b)
	}) {
		t.Fatalf("ended replay = %v, want %v", got, afterTurn)
	}
}

func TestRequestRefusesChangedEnvironmentWithoutReseeding(t *testing.T) {
	// A runner that reloads the active cache would delete files the harness
	// still sees. Simulate a different profile on evaluation of the new tree.
	f := newRequestFixture(t, 0, 5*time.Second, func(r *Runner, lease *apiv1.Lease) {
		first := newFakeNix(t)
		second := newFakeNix(t)
		second.id = second.closure[len(second.closure)-1]
		if second.id == first.id {
			t.Fatal("need two distinct store paths in the fixture")
		}
		var evaluated bool
		r.nix = func(ctx context.Context, args []string, log io.Writer) ([]byte, error) {
			if args[0] == "print-dev-env" {
				if evaluated {
					return second.run(ctx, args, log)
				}
				evaluated = true
			}
			if args[0] == "path-info" && slices.Contains(args, second.id) {
				return second.run(ctx, args, log)
			}
			return first.run(ctx, args, log)
		}
		lease.Gates = []*apiv1.Gate{requestGate("vm", "exit 99")}
	})
	file := filepath.Join(f.r.layout.cacheDir(f.lease.GetWorkItem()), "keep")
	writeTestFile(t, file, "cache remains")
	writeTestFile(t, filepath.Join(f.worktree, "flake.nix"), "{ outputs = _: { edited = true; }; }")
	if out := f.complete(t, 1, "gate", "vm"); !strings.Contains(out, "declares another environment") {
		t.Fatal(out)
	}
	if got := readTestFile(t, file); got != "cache remains" {
		t.Errorf("cache file = %q", got)
	}
	if n := f.units.startCount(checkPrefix + f.lease.GetAttemptId()); n != 0 {
		t.Errorf("started %d operations despite the environment mismatch", n)
	}
}

func TestOperationBindsOnlyRequiredDevices(t *testing.T) {
	// A configured device is never mounted merely because the runner has it.
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", fake.New("", nil)))
	lease := testLease("device-test", testRepo(t).main)
	lease.Environment.Paths = []string{"/dev/null"}
	nix := newFakeNix(t)
	env := sandbox.Env{ID: nix.id, Vars: nix.vars, Closure: nix.closure}
	for _, labels := range [][]string{nil, {"null"}} {
		options := commandOptions{output: t.TempDir(), devices: operationDevices(lease.GetEnvironment().GetPaths(), labels, false)}
		spec, err := r.commandUnit(lease, sandbox.Check, "gate", []string{"true"}, nil, env, t.TempDir(), options)
		if err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(spec.Argv, "--dev-bind"); got != (len(labels) > 0) {
			t.Fatalf("requires %v, device bind = %t", labels, got)
		}
	}
}

func TestRequestCancelAndAttemptUnitStop(t *testing.T) {
	// The cancel verb stops a live command, and a manager stop of the
	// attempt also stops a live command without an agent result.
	f := newRequestFixture(t, 0, 10*time.Second, func(_ *Runner, lease *apiv1.Lease) {
		lease.Gates = []*apiv1.Gate{requestGate("slow", "exec sleep 30")}
	})
	id := f.lease.GetAttemptId()
	f.call(t, 0, "gate", "slow")
	f.call(t, 0, "cancel", "1")
	if out := f.complete(t, 1, "wait", "1"); !strings.Contains(out, "cancelled by the agent") {
		t.Fatal(out)
	}

	f.call(t, 0, "gate", "slow")
	if err := f.units.stop(t.Context(), unitPrefix+id); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, f.r)
	state, err := f.units.state(t.Context(), checkPrefix+id)
	if err != nil || state.Active {
		t.Fatalf("request unit survived the turn unit: %+v, %v", state, err)
	}
	events, err := f.r.storedRunnerEvents(id, 0)
	if err != nil || len(events) != 6 || events[5].Kind != apitransport.EventTerminal {
		t.Fatalf("events = %v, %v", events, err)
	}
	var end requestEvent
	if err := json.Unmarshal(events[3].Data, &end); err != nil || end.Outcome != "stopped" || end.Reason != "turn ended" {
		t.Fatalf("last request end = %+v, %v", end, err)
	}
}
