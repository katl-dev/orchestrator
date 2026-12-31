package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http/httputil"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/runnerclient"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/sandboxlayout"
	"github.com/katl-dev/orchestrator/target"
)

func TestWorldCallPurpose(t *testing.T) {
	// Reject using either source alone or treating a missing world as development.
	journey := worldRecord{id: "journey"}
	develop := worldRecord{id: "develop", develop: true}
	worldsCaller := Caller{worlds: true}
	for _, tc := range []struct {
		name   string
		caller Caller
		world  worldRecord
		want   string
	}{
		{"journey caller in journey world", Caller{}, journey, target.PurposeJourney},
		{"journey caller in development world", Caller{}, develop, target.PurposeDevelop},
		{"worlds caller in journey world", worldsCaller, journey, target.PurposeDevelop},
		{"worlds caller without a world", worldsCaller, worldRecord{}, target.PurposeDevelop},
		{"journey caller without a world", Caller{}, worldRecord{}, target.PurposeJourney},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := worldCallPurpose(tc.caller, tc.world); got != tc.want {
				t.Errorf("world call purpose = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWorldCallKinds(t *testing.T) {
	// Reject treating an empty reservation as a call or as corruption,
	// removing or rewriting that reservation, and ignoring malformed records.
	dir := t.TempDir()
	if calls, err := readWorldCalls(filepath.Join(dir, "missing")); err != nil || len(calls) != 0 {
		t.Fatalf("missing world calls = %v (error %v)", calls, err)
	}
	writeTestFile(t, filepath.Join(dir, "1.json"), `{"number":1,"kind":"user"}`)
	empty := filepath.Join(dir, "2.json")
	writeTestFile(t, empty, "")
	malformed := filepath.Join(dir, "3.json")
	writeTestFile(t, malformed, "{")
	if _, err := worldCallKinds(dir); err == nil {
		t.Fatal("accepted a malformed world call record")
	}
	if err := os.Remove(malformed); err != nil {
		t.Fatal(err)
	}
	kinds, err := worldCallKinds(dir)
	if err != nil || !maps.Equal(kinds, map[int]string{1: "user"}) {
		t.Fatalf("world call kinds = %v, %v, want map[1:user]", kinds, err)
	}
	if data := readTestFile(t, empty); data != "" {
		t.Fatalf("empty reservation changed to %q", data)
	}
}

func worldOutput(t *testing.T, docs []string, positions ...target.Position) string {
	t.Helper()
	data, err := json.Marshal(target.UpOutput{Docs: docs, Positions: positions})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func vectorWorld(t *testing.T, r *Runner, lease *apiv1.Lease, id, identity string, docs []string) {
	t.Helper()
	lease.JourneyUp.Args = testWorldArgv(worldUpScript, worldOutput(t, docs, target.Position{
		Name:  "operator",
		Kind:  target.KindUser,
		Tools: []string{"ping", "lines", "hold", "fail", "sleep"},
		Exec: testWorldArgv(`
case $2 in
	ping) printf '%s\0' "$@"; cat ;;
	lines) for ((i=1; i<=100; i++)); do printf 'stdout:%s\n' "$i"; done
	       printf 'stderr\n' >&2 ;;
	hold) while [[ ! -e "$HOME/release" ]]; do sleep .02; done
	      printf 'completed\n' ;;
	fail) printf 'exited\n'; exit 3 ;;
	sleep) sleep "$3" && printf 'completed\n' ;;
esac
`, identity),
	}, target.Position{
		Name:  "setup",
		Kind:  target.KindSetup,
		Tools: []string{"other"},
		Exec:  []string{"false"},
	}))
	if _, err := r.startWorld(t.Context(), lease, testWorldInput(id)); err != nil {
		t.Fatal(err)
	}
}

func worldSocket(t *testing.T, r *Runner, lease *apiv1.Lease) string {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	dir, err := r.startServices(ctx, lease, &roles.Template{Role: "journey-runner"})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		r.running.Wait()
	})
	return filepath.Join(dir, filepath.Base(sandboxlayout.ServicesSocket))
}

func sendWorldRequest(t *testing.T, path, input string, args ...string) (*net.UnixConn, *bufio.Reader, string) {
	t.Helper()
	conn, reader := uploadWorldRequest(t, path, input, args...)
	number, _ := readWorldCallHeader(t, reader)
	return conn, reader, number
}

func uploadWorldRequest(t *testing.T, path, input string, args ...string) (*net.UnixConn, *bufio.Reader) {
	t.Helper()
	conn := dialService(t, path)
	raw := make([][]byte, len(args))
	for i, arg := range args {
		raw[i] = []byte(arg)
	}
	if _, err := fmt.Fprintln(conn, sandboxlayout.WorldCommand); err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(conn).Encode(raw); err != nil {
		t.Fatal(err)
	}
	stdin := httputil.NewChunkedWriter(conn)
	if _, err := fmt.Fprint(stdin, input); err != nil {
		t.Fatal(err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := conn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	return conn, bufio.NewReader(conn)
}

func readWorldCallHeader(t *testing.T, reader *bufio.Reader) (string, time.Time) {
	t.Helper()
	line, err := reader.ReadString('\n')
	header, deadline, hasDeadline := strings.Cut(strings.TrimSpace(line), " deadline ")
	number, ok := strings.CutPrefix(header, "call ")
	_, parseNumber := strconv.ParseUint(number, 10, 64)
	replyBy, parseDeadline := time.Parse(time.RFC3339Nano, deadline)
	if err != nil || !ok || !hasDeadline || parseNumber != nil || parseDeadline != nil {
		t.Fatalf("call header %q: %v", line, err)
	}
	return number, replyBy
}

func callWorld(t *testing.T, path, input string, args ...string) (string, runnerclient.WorldReply) {
	t.Helper()
	_, reader, number := sendWorldRequest(t, path, input, args...)
	var reply runnerclient.WorldReply
	if err := json.NewDecoder(reader).Decode(&reply); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(reply.Output), "/world/"+number+".json\n") {
		t.Fatalf("call %s record path missing from %q", number, reply.Output)
	}
	return number, reply
}

func readWorldCall(t *testing.T, dir, number string) apitransport.WorldCall {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, number+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var call apitransport.WorldCall
	if err := json.Unmarshal(data, &call); err != nil {
		t.Fatal(err)
	}
	return call
}

func TestWorldCommand(t *testing.T) {
	// Reject argument re-parsing, loose allowlists, selecting a world by position,
	// treating a command exit as a fault, and saving only the capped reply.
	u := newProcessUnits(t)
	r, _ := worldFixture(t, u)
	clean := filepath.Join(t.TempDir(), "clean")
	one, two := worldLease(t, r, "one", clean), worldLease(t, r, "two", clean)
	vectorWorld(t, r, one, "first-vm", "first", []string{})
	vectorWorld(t, r, two, "second-vm", "second", []string{})
	first := worldSocket(t, r, one)
	second := worldSocket(t, r, two)
	none := worldSocket(t, r, worldLease(t, r, "none", clean))
	dir := r.layout.worldReportsDir(one.WorkItem, one.AttemptId)

	args := []string{"operator", "ping", "with space", "double\" and single'", "$HOME", "", "a\nb"}
	number, reply := callWorld(t, first, "input\n", args...)
	want := strings.Join(append([]string{"first"}, args[1:]...), "\x00") + "\x00input\n"
	if reply.Status != 0 || !strings.HasPrefix(string(reply.Output), want) {
		t.Fatalf("vector reply = %+v, want %q", reply, want)
	}
	record := readWorldCall(t, dir, number)
	if record.World != "first-vm" || record.Kind != "user" || !slices.Equal(record.Arguments, args[2:]) || record.End == nil {
		t.Fatalf("vector record = %+v", record)
	}
	assertWorldText(t, filepath.Join(dir, number+".in"), "input\n")
	if got := u.spec(vmPrefix + "first-vm." + number).Runtime.Milliseconds(); got != one.GetJourneyTimeoutMillis() {
		t.Errorf("world call timeout = %d ms, want journey timeout %d ms", got, one.GetJourneyTimeoutMillis())
	}
	_, reply = callWorld(t, second, "", "operator", "ping")
	if reply.Status != 0 || !strings.HasPrefix(string(reply.Output), "second\x00ping\x00") {
		t.Fatalf("second world's reply = %+v", reply)
	}
	// The selected identifier may be reused between the lookup and unit start.
	// The command boundary must still reject an identifier owned by a sibling.
	if _, _, err := r.runWorldCommand(t.Context(), "second-vm", one.AttemptId, "stale",
		[]string{"false"}, nil, dir, millis(one.GetJourneyTimeoutMillis()), time.Now().Add(time.Minute)); err == nil ||
		u.startCount(vmPrefix+"second-vm.stale") != 0 {
		t.Fatalf("stale caller started a sibling world command: %v", err)
	}

	starts := len(u.startOrder())
	for _, tc := range []struct {
		position, tool, reason string
	}{
		{"missing\nposition", "ping", "unknown position"},
		{"open", "", "unknown position"},
		{"close", "", "unknown position"},
		{"operator", "other", "not allowed"},
		{"operator", "pin", "not allowed"},
		{"operator", "./ping", "not allowed"},
		{"operator", "/bin/ping", "not allowed"},
		{"operator", "ping\xff", "invalid systemd argument"},
	} {
		number, reply := callWorld(t, first, "refused input", tc.position, tc.tool)
		record := readWorldCall(t, dir, number)
		if reply.Status != 2 || !strings.Contains(record.Refusal, tc.reason) || strings.Count(string(reply.Output), "\n") != 2 || record.End == nil {
			t.Errorf("refusal = %q, record %+v", reply.Output, record)
		}
		assertWorldText(t, filepath.Join(dir, number+".in"), "refused input")
	}
	_, reply = callWorld(t, none, "", "operator", "ping")
	if reply.Status != 2 || !strings.Contains(string(reply.Output), "its world is gone") || len(u.startOrder()) != starts {
		t.Fatalf("refusals started a unit or returned the wrong result: %q, %+v", reply.Output, u.startOrder())
	}

	number, reply = callWorld(t, first, "", "operator", "fail")
	record = readWorldCall(t, dir, number)
	if reply.Status != 3 || !strings.HasPrefix(string(reply.Output), "exited\n") || record.Error != "" || record.ExitStatus == nil || *record.ExitStatus != 3 {
		t.Fatalf("nonzero exit: reply %q, status %d, record %+v", reply.Output, reply.Status, record)
	}
	number, reply = callWorld(t, first, "", "operator", "lines")
	data, err := os.ReadFile(filepath.Join(dir, number+".out"))
	output := string(reply.Output)
	if err != nil || strings.Count(string(data), "\n") != 100 || strings.Count(output, "\n")+1 > 40 ||
		!strings.Contains(output, "stdout:100\nstderr\n") || !strings.Contains(output, "output truncated\n") {
		t.Fatalf("capped reply = %q, record has %d bytes, %v", output, len(data), err)
	}
	vectorWorld(t, r, one, "ambiguous-vm", "ambiguous", []string{})
	starts = len(u.startOrder())
	_, reply = callWorld(t, first, "", "operator", "ping")
	if reply.Status != 2 || !strings.Contains(string(reply.Output), "more than one ready world") || len(u.startOrder()) != starts {
		t.Fatalf("ambiguous world reply = %q, unit starts = %v", reply.Output, u.startOrder())
	}
}

func TestWorldCommandInputLimits(t *testing.T) {
	// Reject silently dropping bytes and running the shortened request.
	const valid = "[\"b3BlcmF0b3I=\",\"cGluZw==\"]\n"
	for _, test := range []struct {
		name, message string
		packet        string
		inputSize     int
		rawSize       int
	}{
		{"argument line", "argument line exceeds", strings.Repeat("x", worldArgsLimit+512) + "\n5\r\nstdin\r\n0\r\n", 5, worldArgsLimit},
		{"stdin", "standard input exceeds", valid + fmt.Sprintf("%x\r\n%s\r\n0\r\n", runnerclient.WorldInputLimit+1, strings.Repeat("x", runnerclient.WorldInputLimit+1)), runnerclient.WorldInputLimit, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			var call apitransport.WorldCall
			input := readWorldRequest(strings.NewReader(test.packet), &call)
			if !strings.Contains(call.Refusal, test.message) || len(input) != test.inputSize || len(call.RawRequest) != test.rawSize {
				t.Errorf("refusal %q, recorded %d stdin bytes and %d argument bytes", call.Refusal, len(input), len(call.RawRequest))
			}
		})
	}
}

func TestWorldCommandRefusesIncompleteUploads(t *testing.T) {
	// Reject running an allowlisted command after a client closes without
	// completing its input, or leaving a stalled upload without a record.
	u := newProcessUnits(t)
	r, _ := worldFixture(t, u)
	lease := worldLease(t, r, "owner", filepath.Join(t.TempDir(), "clean"))
	vectorWorld(t, r, lease, "held", "active", []string{})
	service := r.cfg.Services[sandboxlayout.WorldCommand]
	service.Serve = func(ctx context.Context, caller Caller, conn net.Conn) {
		r.serveWorldWithin(ctx, caller, conn, 500*time.Millisecond, worldGateWait)
	}
	r.cfg.Services[sandboxlayout.WorldCommand] = service
	path := worldSocket(t, r, lease)
	reports := r.layout.worldReportsDir(lease.WorkItem, lease.AttemptId)
	starts := len(u.startOrder())
	const args = "[\"b3BlcmF0b3I=\",\"cGluZw==\"]\n"
	for _, test := range []struct {
		name, upload, input, reason string
		closeWrite                  bool
	}{
		{"disconnect before completion", args + "6\r\nprefix\r\n", "prefix", "incomplete standard input upload", true},
		{"stall in stdin", args + "a\r\nprefix", "prefix", "i/o timeout", false},
		{"stall in arguments", "[", "", "i/o timeout", false},
		{"oversized arguments without delimiter", strings.Repeat("x", worldArgsLimit+512), "", "argument line exceeds 1 MiB", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			conn := dialService(t, path)
			if _, err := fmt.Fprint(conn, "world\n"+test.upload); err != nil {
				t.Fatal(err)
			}
			if test.closeWrite {
				if err := conn.CloseWrite(); err != nil {
					t.Fatal(err)
				}
			}
			reader := bufio.NewReader(conn)
			number, _ := readWorldCallHeader(t, reader)
			var reply runnerclient.WorldReply
			if err := json.NewDecoder(reader).Decode(&reply); err != nil || reply.Status != 2 {
				t.Fatalf("refusal = %q, status %d, error %v", reply.Output, reply.Status, err)
			}
			record := readWorldCall(t, reports, number)
			if record.End == nil || !strings.Contains(record.Refusal, test.reason) {
				t.Fatalf("upload record %s refusal = %q, end = %v", number, record.Refusal, record.End)
			}
			assertWorldText(t, filepath.Join(reports, number+".in"), test.input)
		})
	}
	if got := len(u.startOrder()); got != starts {
		t.Errorf("incomplete requests started %d host units", got-starts)
	}
}

func TestWorldCommandWaitsForCleanup(t *testing.T) {
	const gateWait = 500 * time.Millisecond
	u := newProcessUnits(t)
	r, _ := worldFixture(t, u)
	lease := worldLease(t, r, "owner", filepath.Join(t.TempDir(), "clean"))
	vectorWorld(t, r, lease, "held", "active", []string{})
	service := r.cfg.Services[sandboxlayout.WorldCommand]
	service.Serve = func(ctx context.Context, caller Caller, conn net.Conn) {
		r.serveWorldWithin(ctx, caller, conn, serviceHeaderTimeout, gateWait)
	}
	r.cfg.Services[sandboxlayout.WorldCommand] = service
	path := worldSocket(t, r, lease)
	reports := r.layout.worldReportsDir(lease.WorkItem, lease.AttemptId)

	callWhileHeld := func(t *testing.T, args ...string) (*bufio.Reader, string, func()) {
		t.Helper()
		r.worldGate <- struct{}{}
		release := sync.OnceFunc(func() { <-r.worldGate })
		t.Cleanup(release)
		conn, reader := uploadWorldRequest(t, path, "", args...)
		number, replyBy := readWorldCallHeader(t, reader)
		// Cap the test's wait so an unbounded acquisition fails promptly.
		testBy := time.Now().Add(5 * time.Second)
		if replyBy.Before(testBy) {
			testBy = replyBy
		}
		if err := conn.SetReadDeadline(testBy); err != nil {
			t.Fatal(err)
		}
		return reader, number, release
	}

	t.Run("gate stays held", func(t *testing.T) {
		// Reject waiting indefinitely or starting the unit after reporting failure.
		starts := len(u.startOrder())
		reader, number, release := callWhileHeld(t, "operator", "ping")
		var reply runnerclient.WorldReply
		if err := json.NewDecoder(reader).Decode(&reply); err != nil || reply.Status != 1 ||
			!strings.Contains(string(reply.Output), errWorldsBusy.Error()) ||
			!strings.Contains(string(reply.Output), "status unavailable") {
			t.Fatalf("busy reply = %q, status %d, error %v", reply.Output, reply.Status, err)
		}
		record := readWorldCall(t, reports, number)
		if record.End == nil || record.Error != errWorldsBusy.Error() || record.Refusal != "" || record.ExitStatus != nil {
			t.Fatalf("busy record = %+v", record)
		}
		release()
		time.Sleep(100 * time.Millisecond)
		if got := len(u.startOrder()); got != starts {
			t.Errorf("busy call started %d host units", got-starts)
		}
	})

	t.Run("gate releases during wait", func(t *testing.T) {
		// Reject using the gate deadline for the command's execution.
		reader, _, release := callWhileHeld(t, "operator", "sleep", "0.5")
		time.Sleep(gateWait / 2)
		release()
		var reply runnerclient.WorldReply
		if err := json.NewDecoder(reader).Decode(&reply); err != nil || reply.Status != 0 ||
			!strings.HasPrefix(string(reply.Output), "completed\n") {
			t.Fatalf("completed reply = %q, status %d, error %v", reply.Output, reply.Status, err)
		}
	})
}

func TestWorldCommandRetainsNumberAndFinishesAfterHangup(t *testing.T) {
	// Reject stopping on socket hang-up and numbering only in process memory.
	u := newProcessUnits(t)
	r, _ := worldFixture(t, u)
	lease := worldLease(t, r, "owner", filepath.Join(t.TempDir(), "clean"))
	vectorWorld(t, r, lease, "held", "active", []string{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	role := &roles.Template{Role: "journey-runner"}
	dir, err := r.startServices(ctx, lease, role)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, filepath.Base(sandboxlayout.ServicesSocket))
	conn, _, held := sendWorldRequest(t, path, "", "operator", "hold")
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	var calls sync.WaitGroup
	numbers := make(chan string, 3)
	for range 3 {
		// Keep these in flight together, while the first call holds its unit.
		calls.Go(func() {
			conn, err := net.Dial("unix", path)
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = conn.Close() }()
			// A malformed request is enough to reserve and finish a distinct record.
			if _, err := fmt.Fprint(conn, "world\n[]\n0\r\n"); err != nil {
				t.Error(err)
				return
			}
			if err := conn.(*net.UnixConn).CloseWrite(); err != nil {
				t.Error(err)
				return
			}
			reader := bufio.NewReader(conn)
			header, err := reader.ReadString('\n')
			if err != nil {
				t.Error(err)
				return
			}
			var reply runnerclient.WorldReply
			if err := json.NewDecoder(reader).Decode(&reply); err != nil || reply.Status != 2 {
				t.Errorf("parallel refusal %q, %v", reply.Output, err)
				return
			}
			call, _, _ := strings.Cut(strings.TrimSpace(header), " deadline ")
			numbers <- strings.TrimPrefix(call, "call ")
		})
	}
	calls.Wait()
	close(numbers)
	got := []string{held}
	for number := range numbers {
		got = append(got, number)
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"1", "2", "3", "4"}) {
		t.Errorf("parallel call numbers %q", got)
	}
	waitUntil(t, "world command starts after client disconnects", func() bool {
		return u.startCount(vmPrefix+"held."+held) == 1
	})
	writeTestFile(t, filepath.Join(r.layout.worldDir("held"), "home", "release"), "")
	reports := r.layout.worldReportsDir(lease.WorkItem, lease.AttemptId)
	waitUntil(t, "disconnected call records its end", func() bool { return readWorldCall(t, reports, held).End != nil })
	record := readWorldCall(t, reports, held)
	if record.ExitStatus == nil || *record.ExitStatus != 0 {
		t.Fatalf("disconnected call status: %+v", record)
	}
	assertWorldText(t, filepath.Join(reports, held+".out"), "completed\n")

	cancel()
	r.running.Wait()
	if r.runtimeLock != nil {
		if err := r.runtimeLock.Close(); err != nil {
			t.Fatal(err)
		}
		r.runtimeLock = nil
	}
	restarted, err := New(r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeRunnerState(restarted) })
	path = worldSocket(t, restarted, lease)
	number, _ := callWorld(t, path, "", "missing", "ping")
	if number != "5" {
		t.Fatalf("after restart call number = %s, want 5", number)
	}
}

func TestJourneyRunnerMountsOnlyWorldDocs(t *testing.T) {
	// Reject mounting any worktree, the mirror, a cache or the world's state.
	testJourneyWorldMounts(t, "journey-runner", true, false)
}

func TestJourneyJudgeWorldHandoff(t *testing.T) {
	// Reject calls from a sibling attempt, a fresh record for the judge, and
	// keeping a bound world after the judge's result is acknowledged.
	testJourneyWorldMounts(t, "journey-judge", true, false)
}

func TestJourneyJudgeRecordsCallsAfterWorldTeardown(t *testing.T) {
	// Reject reusing the starter's call numbers for refusals after teardown.
	testJourneyWorldMounts(t, "journey-judge", true, true)
}

func TestJourneyJudgeWithoutWorld(t *testing.T) {
	// Reject requiring a live world for the judge to start.
	testJourneyWorldMounts(t, "journey-judge", false, false)
}

func testJourneyWorldMounts(t *testing.T, role string, withWorld, expires bool) {
	t.Helper()
	gate, release := gateDecode(t, buildHarness(t))
	cfg := runnerConfig(t, &uploadClient{}, "token", gate)
	cfg.Root = servicesRoot(t)
	cfg.RuntimeRoot = t.TempDir()
	var err error
	cfg.Sandbox.Env, err = exec.LookPath("env")
	if err != nil {
		t.Fatal(err)
	}
	r := testRunner(t, cfg)
	r.currentUser = func() (*user.User, error) { return &user.User{Username: "runner"}, nil }
	repo := testRepo(t)
	base := repo.commit(t, "main", map[string]string{"manual[1]": "trusted documentation\n", "source": "private\n"})
	start := repo.commit(t, "feature", map[string]string{"manual[1]": "candidate documentation\n"})
	if err := r.layout.ensureMirror(t.Context(), repo.remote); err != nil {
		t.Fatal(err)
	}
	clean := filepath.Join(t.TempDir(), "clean")
	lease := worldLease(t, r, "owner", clean)
	lease.Role, lease.StartHead, lease.ConfigCommit = role, start, base
	recordAttempt := lease.AttemptId
	var authors []string
	if withWorld {
		vectorWorld(t, r, lease, "journey", "journey", []string{"manual[1]"})
	}
	if withWorld && role == "journey-judge" {
		first := worldSocket(t, r, lease)
		for _, want := range []string{"1", "2"} {
			if number, reply := callWorld(t, first, "", "operator", "ping"); number != want || reply.Status != 0 {
				t.Fatalf("starting attempt's call %s = %+v, want successful call %s", number, reply, want)
			}
			authors = append(authors, lease.AttemptId)
		}
		r.removeServices(lease.AttemptId)
		if err := r.keepWorld(t.Context(), "journey"); err != nil {
			t.Fatal(err)
		}
		acknowledgeWorldAttempt(t, r, lease.AttemptId)
		lease = worldLease(t, r, "judge", clean)
		lease.Role, lease.StartHead, lease.ConfigCommit = role, start, base
		for range 2 {
			if err := r.handWorld(t.Context(), "journey", lease.AttemptId); err != nil {
				t.Fatal(err)
			}
		}
		sibling := worldLease(t, r, "sibling", clean)
		if err := r.handWorld(t.Context(), "journey", sibling.AttemptId); err == nil {
			t.Fatal("rebound the judge's world to a sibling")
		}
		_, reply := callWorld(t, worldSocket(t, r, sibling), "", "operator", "ping")
		if reply.Status != 2 || !strings.Contains(string(reply.Output), "gone") {
			t.Fatalf("sibling attempt's reply = %+v", reply)
		}
		r.removeServices(sibling.AttemptId)
		if _, _, err := r.runWorldCommand(t.Context(), "journey", recordAttempt, "stale",
			[]string{"false"}, nil, "", time.Second, time.Now().Add(time.Minute)); err == nil {
			t.Fatal("starting attempt retained command access after handoff")
		}
	}
	outcome := r.prepareAttempt(t.Context(), lease, prepareInput{})
	if outcome.err != nil {
		t.Fatal(outcome.err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() {
		release()
		cancel()
		r.running.Wait()
	})
	r.mu.Lock()
	a := r.attempts[lease.AttemptId]
	a.prepared = outcome.step.(*prepared)
	err = r.startAttempt(ctx, a)
	r.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, gate.started)
	u := r.units.(*processUnits)
	args := u.spec(unitPrefix + lease.AttemptId).Argv
	docs := r.layout.docsDir(lease.WorkItem, lease.AttemptId)
	records := r.layout.worldReportsDir(lease.WorkItem, recordAttempt)
	for _, mount := range []struct{ source, dest string }{
		{docs, sandboxlayout.WorkDir},
		{r.executable, sandboxlayout.RunnerBinDir + "/world"},
		{records, sandboxlayout.WorldDir},
	} {
		i := slices.Index(args, mount.dest)
		if i < 2 || args[i-2] != "--ro-bind" || args[i-1] != mount.source {
			t.Fatalf("missing read-only bind for %+v in %q", mount, args)
		}
	}
	for _, forbidden := range []string{r.layout.worldDir("journey"), r.layout.mirror(), r.layout.worktree(lease.WorkItem), sandboxlayout.CacheDir, "TEST_CACHE"} {
		if strings.Contains(strings.Join(args, "\n"), forbidden) {
			t.Errorf("sandbox sees %q", forbidden)
		}
	}
	entries, err := os.ReadDir(docs)
	if err != nil {
		t.Fatalf("docs = %v, %v", entries, err)
	}
	socket := boundSocket(t, u, lease.AttemptId)
	if !withWorld {
		if len(entries) != 0 {
			t.Fatalf("docs without a world = %v, want empty", entries)
		}
		_, reply := callWorld(t, socket, "", "operator", "ping")
		if reply.Status != 2 || !strings.Contains(string(reply.Output), "gone") {
			t.Fatalf("judge without a world: %+v", reply)
		}
		return
	}
	if len(entries) != 1 || entries[0].Name() != "manual[1]" {
		t.Fatalf("docs = %v, want only manual[1]", entries)
	}
	assertWorldText(t, filepath.Join(docs, "manual[1]"), "trusted documentation\n")
	for range 2 {
		number, reply := callWorld(t, socket, "", "operator", "ping")
		authors = append(authors, lease.AttemptId)
		if number != strconv.Itoa(len(authors)) || reply.Status != 0 {
			t.Fatalf("agent socket call %s = %+v, want successful call %d", number, reply, len(authors))
		}
	}
	if expires {
		// Advance the persisted deadline after the judge starts so teardown
		// cannot race with handoff or preparation on a slow machine.
		if _, err := r.db.Exec("UPDATE kept_worlds SET deadline_millis = 0 WHERE world_id = ?", "journey"); err != nil {
			t.Fatal(err)
		}
		r.reconcileWorlds(t.Context())
		assertWorldGone(t, r, "journey")
		number, reply := callWorld(t, socket, "", "operator", "ping")
		if number != "5" || reply.Status != 2 || !strings.Contains(string(reply.Output), "gone") {
			t.Fatalf("post-teardown call %s = %+v, want refused call 5", number, reply)
		}
		if record := readWorldCall(t, records, number); !strings.Contains(record.Refusal, "gone") {
			t.Fatalf("post-teardown record = %+v, want refusal", record)
		}
		authors = append(authors, lease.AttemptId)
	}
	for i, want := range authors {
		record := readWorldCall(t, records, strconv.Itoa(i+1))
		if record.Number != uint64(i+1) || record.Attempt != want {
			t.Fatalf("record %d = %+v, want attempt %s", i+1, record, want)
		}
	}
	if role == "journey-judge" {
		release()
		waitForAttempts(t, r)
		if a.phase != ended {
			t.Fatalf("judge phase = %s, want ended", a.phase)
		}
		acknowledgeWorldAttempt(t, r, lease.AttemptId)
		r.reconcileWorlds(t.Context())
		assertWorldGone(t, r, "journey")
		assertWorldText(t, clean, "{\"live\":[]}\n")
	}
}

func TestPrepareValidatesDeviceObjects(t *testing.T) {
	// Reject accepting a service socket or filesystem object merely because
	// its path is under /dev, or holding the shell for the resulting failure.
	dir, err := os.MkdirTemp("/dev/shm", "seter-device-")
	if err != nil {
		t.Skipf("no writable /dev/shm: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "socket")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	file := filepath.Join(dir, "file")
	writeTestFile(t, file, "")
	r, _ := worldFixture(t, newProcessUnits(t))
	r.cfg.Harnesses = map[string]agent.Harness{"test": buildHarness(t)}
	r.cfg.Agent = &agent.Config{Models: map[string]string{"test/m": "model-a"}}
	for i, path := range []string{socket, dir, file} {
		// Each invalid configuration is a separate lease with its own event stream.
		lease := worldLease(t, r, fmt.Sprintf("invalid-device-%d", i), filepath.Join(t.TempDir(), "clean"))
		lease.Environment.Paths = []string{path}
		outcome := r.prepareAttempt(t.Context(), lease, prepareInput{})
		if outcome.err == nil || !strings.Contains(outcome.err.Error(), "configuration error: environment.paths") {
			t.Fatalf("device %q: preparation = %+v", path, outcome)
		}
		a := r.attempts[lease.AttemptId]
		if err := r.finishPrepare(a, outcome); err != nil {
			t.Fatal(err)
		}
		events, err := r.storedRunnerEvents(lease.AttemptId, 0)
		if err != nil || len(events) != 1 || events[0].GetSequence() != 1 || events[0].GetKind() != apitransport.EventTerminal {
			t.Fatalf("device %q: terminal events = %v, %v", path, events, err)
		}
		data, err := os.ReadFile(r.layout.reports(lease.WorkItem, lease.AttemptId).log)
		if err != nil || !strings.Contains(string(data), "configuration error: environment.paths") || r.hold != nil {
			t.Fatalf("device %q: log = %q, %v, hold = %v", path, data, err, r.hold)
		}
	}
}
