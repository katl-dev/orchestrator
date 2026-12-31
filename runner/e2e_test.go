package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/apitransport/apitest"
	"github.com/katl-dev/orchestrator/machine"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/target"
)

const testProfile = "test/m/default"

// testPushToken is the secret the control plane hands out in tests. No file
// or process the runner starts for an attempt may hold it.
const testPushToken = "sentinel-runner-token-77ac"

const reviewerResult = `{"summary":"The review.","findings":[],"open_decision":null}`

func buildHarness(t *testing.T) *fake.Harness {
	t.Helper()
	return fake.New(buildHarnessExecutable(t), resultScript(t, reviewerResult))
}

func resultScript(t *testing.T, result string) []byte {
	t.Helper()
	script, err := os.ReadFile("../agent/fake/testdata/done.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Replace(script, []byte(`{"Kind":"result","Result":{"status":"done"}}`),
		[]byte(`{"Kind":"result","Result":`+result+`}`), 1)
}

var (
	harnessBuildMu        sync.Mutex
	harnessExecutablePath string
)

func buildHarnessExecutable(t *testing.T) string {
	t.Helper()
	// Deliberate duplication: TestFakeHarness in agent/fake/fake_test.go and
	// buildFakeHarness in agent/standalone/attempt_test.go also build the fake executable.
	// Only this package shares the build across its tests.
	// Share a test helper when the build needs common setup beyond one go build.
	harnessBuildMu.Lock()
	defer harnessBuildMu.Unlock()
	if harnessExecutablePath != "" {
		return harnessExecutablePath
	}
	dir, err := os.MkdirTemp("", "seter-test-harness-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if harnessExecutablePath == "" {
			_ = os.RemoveAll(dir)
		}
	}()
	bin := filepath.Join(dir, "fake-harness")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-buildvcs=false", "-o", bin, "../agent/fake/cmd/fake-harness")
	cmd.Env = append(cmd.Environ(), "CGO_ENABLED=0")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake harness: %v\n%s", err, output)
	}
	harnessExecutablePath = bin
	return bin
}

func runnerConfig(t *testing.T, client apiv1.APIClient, token string, harness agent.Harness) Config {
	t.Helper()
	ca := filepath.Join(t.TempDir(), "ca-bundle.crt")
	if err := os.WriteFile(ca, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return Config{
		Client:    client,
		Token:     token,
		Build:     "test-build",
		Labels:    []string{"kvm"},
		Slots:     map[string]int{"agent": 1, "build": 1},
		Root:      t.TempDir(),
		Remote:    testRepo(t).remote,
		Sandbox:   sandbox.Tools{Bwrap: "/tools/bwrap", Pasta: "/tools/pasta", CABundle: ca},
		Harnesses: map[string]agent.Harness{"test": harness},
		Agent:     &agent.Config{Models: map[string]string{"test/m": "model-a"}},
	}
}

// testRunner builds a runner whose steps a test usually drives without Run.
// Each has its own simulated unit manager, and a test may build a second one
// from the same Config to stand in for another machine or a restart. The
// fixture therefore gives up the per-user lock, which otherwise only Run
// releases. Tests of the lock call New.
func testRunner(t *testing.T, cfg Config) *Runner {
	t.Helper()
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if r.runtimeLock != nil {
		if err := r.runtimeLock.Close(); err != nil {
			t.Fatal(err)
		}
		r.runtimeLock = nil
	}
	r.units = newProcessUnits(t)
	r.nix = newFakeNix(t).run
	if err := sandbox.WriteEtc(r.layout.etcDir()); err != nil {
		t.Fatal(err)
	}
	r.checkNix(t.Context())
	// Tests that hand the runner a lease directly stand in for the first sync.
	// A real sync observes its own record before reporting any leases.
	r.machineDigest = machine.Digest((machine.Record{Runner: "fixture"}).Encode())
	r.poll = 10 * time.Millisecond
	t.Cleanup(func() { _ = r.db.Close() })
	return r
}

type gatedHarness struct {
	agent.Harness
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func gateDecode(t *testing.T, harness agent.Harness) (*gatedHarness, func()) {
	t.Helper()
	gate := &gatedHarness{Harness: harness, started: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(gate.release) })
	t.Cleanup(release)
	return gate, release
}

func (h *gatedHarness) Decode(resume *agent.Session, stream io.Reader, emit func(agent.Event) error) error {
	h.once.Do(func() { close(h.started) })
	<-h.release
	return h.Harness.Decode(resume, stream, emit)
}

func waitFor[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for runner test event")
		var zero T
		return zero
	}
}

func waitForAttempts(t *testing.T, r *Runner) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		r.running.Wait()
		close(done)
	}()
	waitFor(t, done)
}

func syncOnce(t *testing.T, r *Runner) {
	t.Helper()
	if err := r.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	uploadOnce(t, r)
}

func uploadOnce(t *testing.T, r *Runner) {
	t.Helper()
	if err := r.upload(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func onlyReport(t *testing.T, r *Runner) *apiv1.AttemptReport {
	t.Helper()
	reports := requestOnce(t, r).GetAttempts()
	if len(reports) != 1 {
		t.Fatalf("reports = %v, want one", reports)
	}
	return reports[0]
}

type leaseTestSystem struct {
	store  *controlplane.Store
	path   string
	leases *controlplane.Leases
	start  time.Time
	offset atomic.Int64
	client apiv1.APIClient
	mints  atomic.Int32
}

func startLeaseSystem(t *testing.T, extraTarget ...string) *leaseTestSystem {
	t.Helper()
	sys := &leaseTestSystem{start: time.Now()}
	path := filepath.Join(t.TempDir(), "store.db")
	if err := os.WriteFile(path, leaseStoreTemplate(t), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(t.Context(), path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	config := "[commands]\ncheck = [\"test\"]\ntimeout = \"1m\"\n[environment]\nshell = \"default\"\n[priority]\nfield = \"Priority\"\noptions = [\"p0\"]\n[labels]\ndesign = [\"design\"]\nspike = [\"spike\"]\nbug = [\"bug\"]\narea_prefix = \"area/\"\n"
	if err := store.RecordTarget([]byte(config+strings.Join(extraTarget, "\n")), "config"); err != nil {
		t.Fatal(err)
	}
	sys.store = store
	sys.path = path
	sys.leases = controlplane.NewLeases(store, controlplane.LeaseConfig{
		Now: func() time.Time { return sys.start.Add(time.Duration(sys.offset.Load())) },
	})

	server, err := apiserver.NewServer("maintainer-token", map[string]string{"a": "a-token", "b": "b-token"},
		func() (*controlplane.Store, error) { return nil, nil }, func() *controlplane.Leases { return sys.leases },
		apiserver.WithPushTokens(func(context.Context) (string, time.Time, error) {
			sys.mints.Add(1)
			return testPushToken, time.Now().Add(time.Hour), nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	sys.client = apiv1.NewAPIClient(apitest.Connect(t, server))
	return sys
}

func (sys *leaseTestSystem) want(t *testing.T, key controlplane.Key) {
	t.Helper()
	sys.wantRole(t, key, "reviewer")
}

func (sys *leaseTestSystem) wantRole(t *testing.T, key controlplane.Key, role string) {
	t.Helper()
	sys.wantRoleWithContext(t, key, role, nil)
}

func (sys *leaseTestSystem) wantRoleWithContext(t *testing.T, key controlplane.Key, role string, resultContext *controlplane.ResultContext) {
	t.Helper()
	var setup *target.UpSetup
	if role == "journey-runner" {
		setup = &target.UpSetup{Nodes: 1}
	}
	err := sys.leases.Want(controlplane.Job{
		Grant:         controlplane.Grant{WorkItem: key.ID, Role: role, Profile: testProfile, StartHead: testRepo(t).main},
		Slots:         map[string]int{"agent": 1},
		Labels:        []string{"kvm"},
		Brief:         "attempt brief",
		P0:            true,
		ResultContext: resultContext,
		JourneySetup:  setup,
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (sys *leaseTestSystem) check(t *testing.T, id string, state measures.State) controlplane.AttemptRecord {
	t.Helper()
	record, err := sys.store.Attempt(t.Context(), id)
	if err != nil || record.State != state {
		t.Fatalf("attempt %s state = %s, want %s (error %v)", id, record.State, state, err)
	}
	return record
}

func (sys *leaseTestSystem) reconcile(t *testing.T, name string, elapsed time.Duration) {
	t.Helper()
	sys.offset.Store(int64(elapsed))
	if _, err := sys.leases.ReconcileRunner(t.Context(), controlplane.Key{Kind: controlplane.Runner, ID: name}); err != nil {
		t.Fatal(err)
	}
}

func observeWorkItem(t *testing.T, store *controlplane.Store, key controlplane.Key) func() {
	t.Helper()
	if _, err := store.Write(t.Context(), key, controlplane.Change{Phase: "ready", Cause: "fixture"}); err != nil {
		t.Fatal(err)
	}
	seen := make(chan controlplane.Key, 4)
	controller, err := controlplane.NewController(store, controlplane.WorkItem, time.Hour,
		func(ctx context.Context, key controlplane.Key) (time.Duration, error) {
			select {
			case seen <- key:
			case <-ctx.Done():
			}
			return 0, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		controller.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		waitFor(t, done)
	})
	receive := func() {
		t.Helper()
		if got := waitFor(t, seen); got != key {
			t.Fatalf("reconciled %v, want %v", got, key)
		}
	}
	receive() // The startup scan has reached the key before we look for writes.
	return receive
}

func assertFakeResult(t *testing.T, record controlplane.AttemptRecord, sequence int64) {
	t.Helper()
	if record.Outcome != measures.OutcomeDone || record.UsageSequence != sequence || !record.UsageFinal ||
		record.Usage["model-a"] != (agent.Tokens{Input: 13, Output: 11, CacheRead: 10, CacheWriteShort: 14}) ||
		record.Usage["model-b"] != (agent.Tokens{Input: 4, Output: 1, CacheRead: 6, CacheWriteShort: 2}) ||
		string(record.Result) != reviewerResult {
		t.Fatalf("fake harness result was not recorded: %+v", record)
	}
}

func TestRunnerLeaseLifecycle(t *testing.T) {
	harness := buildHarness(t)
	key := controlplane.Key{Kind: controlplane.WorkItem, ID: "1"}

	t.Run("result returns within grace", func(t *testing.T) {
		sys := startLeaseSystem(t)
		a := testRunner(t, runnerConfig(t, sys.client, "a-token", harness))
		sys.want(t, key)
		syncOnce(t, a)
		waitForAttempts(t, a)
		uploadOnce(t, a)
		id := onlyReport(t, a).GetAttemptId()

		sys.reconcile(t, "a", 4*time.Minute)
		sys.check(t, id, measures.StateOpen)
		syncOnce(t, a)
		assertFakeResult(t, sys.check(t, id, measures.StateEnded), 1)
		if onlyReport(t, a).GetResult() == nil {
			t.Fatal("runner stopped reporting the unapplied result")
		}

		if settled, err := sys.store.SettleApplied(t.Context(), id); !settled || err != nil {
			t.Fatalf("settle current result = (%t, %v)", settled, err)
		}
		syncOnce(t, a)
		if reports := requestOnce(t, a).GetAttempts(); len(reports) != 0 {
			t.Fatalf("runner kept reporting after acknowledgement: %v", reports)
		}
	})

	t.Run("expiry reschedules and fences late result", func(t *testing.T) {
		sys := startLeaseSystem(t)
		reconciled := observeWorkItem(t, sys.store, key)
		a := testRunner(t, runnerConfig(t, sys.client, "a-token", harness))
		gate, release := gateDecode(t, harness)
		b := testRunner(t, runnerConfig(t, sys.client, "b-token", gate))

		sys.want(t, key)
		syncOnce(t, a)
		reconciled() // Drain the grant notification before observing expiry.
		waitForAttempts(t, a)
		uploadOnce(t, a)
		old := onlyReport(t, a)
		sys.reconcile(t, "a", 5*time.Minute+time.Second)
		reconciled()
		sys.check(t, old.GetAttemptId(), measures.StateExpired)

		sys.want(t, key)
		syncOnce(t, b)
		t.Cleanup(func() {
			release()
			waitForAttempts(t, b)
		})
		waitFor(t, gate.started)
		current := onlyReport(t, b)
		if current.GetGeneration() != 2 || current.GetAttemptId() == old.GetAttemptId() {
			t.Fatalf("replacement lease = %v, previous lease = %v", current, old)
		}
		syncOnce(t, a)
		late := sys.check(t, old.GetAttemptId(), measures.StateSettled)
		if late.Settlement != measures.SettlementFenced {
			t.Fatalf("late result settled as %s, want fenced", late.Settlement)
		}
		assertFakeResult(t, late, 1)
		if reports := requestOnce(t, a).GetAttempts(); len(reports) != 0 {
			t.Fatalf("late attempt was not acknowledged: %v", reports)
		}

		sys.offset.Store(int64(6 * time.Minute))
		syncOnce(t, b)
		record := sys.check(t, current.GetAttemptId(), measures.StateOpen)
		if record.Runner != "b" || !record.Renewed.Equal(sys.start.Add(6*time.Minute)) {
			t.Fatalf("replacement was not renewed by its runner: %+v", record)
		}
	})
}

type attemptStartObserver struct {
	units
	beforeStart func(id string)
}

func (u *attemptStartObserver) start(ctx context.Context, spec unitSpec) error {
	if id, ok := strings.CutPrefix(spec.Name, unitPrefix); ok {
		u.beforeStart(id)
	}
	return u.units.start(ctx, spec)
}

// Checking at unit start rejects late writes. Restarting from the same database
// rejects in-memory-only files, and the symlink rejects writing in place.
func TestRunnerStartsWithLeaseFiles(t *testing.T) {
	harness := buildHarness(t)
	for _, tc := range []struct {
		name    string
		restart bool
	}{
		{name: "first turn"},
		{name: "after restart", restart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			cfg := runnerConfig(t, sys.client, "a-token", harness)
			r := testRunner(t, cfg)
			binaryName := strings.Repeat("é", 123) + "input.log" // 255 bytes
			files := map[string][]byte{
				"build.log": []byte("a failed build\n"),
				binaryName:  {0xff, 0x00, 0xfe},
			}
			const item = "1"
			if err := sys.leases.Want(controlplane.Job{
				Grant: controlplane.Grant{WorkItem: item, Role: "reviewer", Profile: testProfile, StartHead: testRepo(t).main},
				Slots: map[string]int{"agent": 1},
				Brief: "read the logs",
				Files: files,
			}); err != nil {
				t.Fatal(err)
			}
			var outside string
			const outsideContents = "keep this file"
			if tc.restart {
				// Keep the lease waiting for Prepare while the runner shuts down.
				r.held["build"] = 1
				syncOnce(t, r)
				waitForAttempts(t, r)
				id := onlyReport(t, r).GetAttemptId()
				if a := r.attempts[id]; a.phase != waiting {
					t.Fatalf("attempt phase before restart = %v, want waiting", a.phase)
				}
				if err := r.db.Close(); err != nil {
					t.Fatal(err)
				}
				outside = filepath.Join(t.TempDir(), "outside")
				if err := os.WriteFile(outside, []byte(outsideContents), 0o600); err != nil {
					t.Fatal(err)
				}
				out := r.layout.outDir(item, id)
				if err := os.MkdirAll(out, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(out, "build.log")); err != nil {
					t.Fatal(err)
				}
				r = testRunner(t, cfg)
			}
			starts := 0
			r.units = &attemptStartObserver{
				units: r.units,
				beforeStart: func(id string) {
					starts++
					out := r.layout.outDir(item, id)
					if entries, err := os.ReadDir(out); err != nil || len(entries) != len(files) {
						t.Errorf("output folder at unit start = %v (%v), want %d files", entries, err, len(files))
					}
					for name, want := range files {
						if got, err := os.ReadFile(filepath.Join(out, name)); err != nil || !bytes.Equal(got, want) {
							t.Errorf("%s at unit start = %q (%v), want %q", name, got, err, want)
						}
					}
				},
			}
			syncOnce(t, r)
			waitForAttempts(t, r)
			if starts != 1 {
				t.Fatalf("attempt started %d times, want once", starts)
			}
			id := onlyReport(t, r).GetAttemptId()
			if got := r.attempts[id].lease.GetFiles(); !maps.EqualFunc(got, files, bytes.Equal) {
				t.Fatalf("lease carried %v, want %v", got, files)
			}
			if outside != "" {
				if got, err := os.ReadFile(outside); err != nil || string(got) != outsideContents {
					t.Fatalf("symlink target = %q (%v), want %q", got, err, outsideContents)
				}
			}
			uploadOnce(t, r)
			syncOnce(t, r)
			assertFakeResult(t, sys.check(t, id, measures.StateEnded), 1)
		})
	}
}

// Writing as each name is validated could leave a valid file behind or escape /out.
func TestRunnerRejectsInvalidLeaseFiles(t *testing.T) {
	harness := buildHarness(t)
	for _, name := range []string{"../x", "a/b", ".."} {
		t.Run(name, func(t *testing.T) {
			client := &uploadClient{}
			r := testRunner(t, runnerConfig(t, client, "a-token", harness))
			lease := testLease("attempt", testRepo(t).main)
			lease.Files = map[string][]byte{"lease-input.txt": []byte("valid"), name: []byte("invalid")}
			receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
			waitForAttempts(t, r)
			uploadOnce(t, r)
			if result := onlyReport(t, r).GetResult(); result.GetOutcome() != string(measures.OutcomeFailed) {
				t.Fatalf("result = %v, want failed", result)
			}
			if units := r.units.(*processUnits).order; len(units) != 0 {
				t.Fatalf("started units %v with an invalid lease", units)
			}
			if !strings.Contains(string(client.logs), "invalid lease file name "+strconv.Quote(name)) {
				t.Fatalf("attempt log = %q, want the invalid name", client.logs)
			}
			out := r.layout.outDir(lease.GetWorkItem(), lease.GetAttemptId())
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatalf("stat output folder = %v, want it absent", err)
			}
			err := filepath.WalkDir(r.cfg.Root, func(path string, entry fs.DirEntry, err error) error {
				if err == nil && (entry.Name() == "lease-input.txt" || entry.Name() == filepath.Base(name)) {
					t.Errorf("invalid lease left %s", path)
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestExpiredRunningAttemptStopsAndReportsPartialUsage(t *testing.T) {
	sys := startLeaseSystem(t)
	harness := stallWithInheritedStdout(t)
	r := testRunner(t, runnerConfig(t, sys.client, "a-token", harness))
	sys.want(t, controlplane.Key{Kind: controlplane.WorkItem, ID: "1"})
	syncOnce(t, r)
	waitFor(t, harness.started)
	id := onlyReport(t, r).GetAttemptId()

	sys.reconcile(t, "a", 5*time.Minute+time.Second)
	sys.check(t, id, measures.StateExpired)
	syncOnce(t, r)
	waitForAttempts(t, r)
	uploadOnce(t, r)

	report := onlyReport(t, r).GetResult()
	if report.GetOutcome() != "stopped" || report.GetUsageFinal() || report.GetUsage()["model-a"].GetInput() != 7 {
		t.Fatalf("interrupted result = %v, want stopped with partial usage", report)
	}
	if slots := requestOnce(t, r).GetFreeSlots(); slots["agent"] != 1 {
		t.Fatalf("slots after stop = %v, want agent:1", slots)
	}
	syncOnce(t, r)
	stored := sys.check(t, id, measures.StateSettled)
	if stored.Settlement != measures.SettlementFenced || stored.Outcome != measures.OutcomeStopped ||
		stored.UsageFinal || stored.Usage["model-a"].Input != 7 {
		t.Fatalf("late stopped result = %+v, want fenced with partial usage", stored)
	}
	evidence, err := sys.store.AttemptEvidence(t.Context(), id)
	if err != nil || evidence.Cause != apitransport.CauseLease {
		t.Fatalf("lost lease evidence = %+v, %v", evidence, err)
	}
}

const (
	pauseAfter = 3
	fixtureLog = "fake harness stderr\n"
)

type stderrHarness struct {
	agent.Harness
	bash string
}

func (h stderrHarness) Prepare(spec agent.Spec) (agent.Launch, error) {
	launch, err := h.Harness.Prepare(spec)
	if err != nil {
		return launch, err
	}
	launch.Argv = append([]string{h.bash, "-c", `printf '%s' "$1" >&2; shift; exec "$@"`, "fixture", fixtureLog}, launch.Argv...)
	return launch, nil
}

type observedUploads struct {
	apiv1.APIClient
	events, logs atomic.Int64
}

func (c *observedUploads) Upload(ctx context.Context, req *apiv1.UploadRequest, opts ...grpc.CallOption) (*apiv1.UploadResponse, error) {
	res, err := c.APIClient.Upload(ctx, req, opts...)
	if err == nil {
		if events := req.GetEvents().GetEvents(); len(events) > 0 && events[0].GetSequence() == 1 {
			c.events.Add(1)
		}
		if log := req.GetLog(); log != nil && log.GetOffset() == 0 {
			c.logs.Add(1)
		}
	}
	return res, err
}

func runInBackground(t *testing.T, r *Runner) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	stop := sync.OnceFunc(func() {
		cancel()
		if err := waitFor(t, done); err != nil {
			t.Errorf("runner exited with %v", err)
		}
	})
	t.Cleanup(stop)
	return stop
}

func waitUntil(t *testing.T, description string, condition func() bool) {
	t.Helper()
	deadline := time.NewTimer(25 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for !condition() {
		select {
		case <-poll.C:
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", description)
		}
	}
}

func pausedAttempt(t *testing.T, role string) (*leaseTestSystem, Config, *observedUploads, string) {
	t.Helper()
	sys := startLeaseSystem(t)
	client := &observedUploads{APIClient: sys.client}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	release := filepath.Join(t.TempDir(), "release")
	harness := stderrHarness{Harness: buildHarness(t).WithPause(pauseAfter, release), bash: bash}
	cfg := runnerConfig(t, client, "a-token", harness)
	sys.wantRole(t, controlplane.Key{Kind: controlplane.WorkItem, ID: "1"}, role)
	return sys, cfg, client, release
}

func resetUploadCursors(t *testing.T, r *Runner, id string) {
	t.Helper()
	db, err := openState(r.layout.stateDB())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec("UPDATE attempts SET events_acked = 0, log_acked = 0 WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}
}

func assertStoredStream(t *testing.T, sys *leaseTestSystem, id string) {
	t.Helper()
	var want []controlplane.AttemptEvent
	err := fake.New("", nil).Decode(nil, bytes.NewReader(resultScript(t, reviewerResult)), func(event agent.Event) error {
		data, err := json.Marshal(event)
		if err != nil {
			return err
		}
		want = append(want, controlplane.AttemptEvent{Sequence: int64(len(want) + 1), Kind: event.Kind, Data: data})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	events, err := sys.store.AttemptEvents(t.Context(), id)
	if err != nil || len(events) != len(want)+1 || !reflect.DeepEqual(events[:len(want)], want) {
		t.Fatalf("stored events = %+v, want %+v (error %v)", events, want, err)
	}
	last := events[len(want)]
	var timing turnEvent
	if last.Sequence != int64(len(events)) || last.Kind != apitransport.EventTurn ||
		json.Unmarshal(last.Data, &timing) != nil || timing.RequestMillis != 0 || timing.LimitReached {
		t.Fatalf("turn event = %+v, timing = %+v", last, timing)
	}
	log, err := sys.store.AttemptLog(t.Context(), id)
	if err != nil || string(log) != fixtureLog {
		t.Fatalf("stored log = %q, want %q (error %v)", log, fixtureLog, err)
	}
}

func TestRestartAdoptsRunningAttempt(t *testing.T) {
	t.Parallel()
	sys, cfg, client, release := pausedAttempt(t, "reviewer")
	cfg.Agent.Prices = map[string]agent.Price{"model-a": {Input: 1e6}}
	a := testRunner(t, cfg)
	units := a.units.(*processUnits)
	stop := runInBackground(t, a)
	waitUntil(t, "first event batch and stderr upload", func() bool {
		return client.events.Load() == 1 && client.logs.Load() == 1
	})
	old := onlyReport(t, a)
	id := old.GetAttemptId()
	events, err := sys.store.AttemptEvents(t.Context(), id)
	if err != nil || len(events) != pauseAfter {
		t.Fatalf("paused attempt stored %d events, want %d (error %v)", len(events), pauseAfter, err)
	}
	waitUntil(t, "first priced usage snapshot", func() bool {
		record, err := sys.store.Attempt(t.Context(), id)
		return err == nil && record.UsageSequence == 1 && record.Usage["model-a"].Input == 11
	})
	previous := sys.check(t, id, measures.StateOpen)
	stop()
	state, err := units.state(t.Context(), unitPrefix+id)
	if err != nil || !state.Active || units.startCount(unitPrefix+id) != 1 {
		t.Fatalf("unit after runner exit = %+v, starts = %d (error %v)", state, units.startCount(unitPrefix+id), err)
	}
	resetUploadCursors(t, a, id)

	sys.offset.Store(int64(time.Minute))
	b := testRunner(t, cfg)
	b.units = units
	stopB := runInBackground(t, b)
	waitUntil(t, "runner B to resend both uploads", func() bool {
		return client.events.Load() == 2 && client.logs.Load() == 2
	})
	report := onlyReport(t, b)
	renewed := sys.check(t, id, measures.StateOpen)
	if report.GetAttemptId() != id || report.GetGeneration() != old.GetGeneration() || !renewed.Renewed.After(previous.Renewed) || renewed.UsageSequence != 1 {
		t.Fatalf("adopted lease = %v, previous = %v, renewed at %v", report, old, renewed.Renewed)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "adopted result to reach the store", func() bool {
		record, err := sys.store.Attempt(t.Context(), id)
		return err == nil && record.State == measures.StateEnded
	})
	if starts := units.startCount(unitPrefix + id); starts != 1 {
		t.Fatalf("starts after adoption = %d, want 1", starts)
	}
	assertStoredStream(t, sys, id)
	assertFakeResult(t, sys.check(t, id, measures.StateEnded), 3)

	if settled, err := sys.store.SettleApplied(t.Context(), id); !settled || err != nil {
		t.Fatalf("settle current result = (%t, %v)", settled, err)
	}
	waitUntil(t, "runner to drop the settled lease", func() bool { return len(requestOnce(t, b).GetAttempts()) == 0 })
	stopB()
	reloaded := testRunner(t, cfg)
	if reports := requestOnce(t, reloaded).GetAttempts(); len(reports) != 0 {
		t.Fatalf("settled leases remained in runner.db: %v", reports)
	}
}

func TestRestartAfterUnitEnded(t *testing.T) {
	t.Parallel()
	sys, cfg, client, release := pausedAttempt(t, "reviewer")
	a := testRunner(t, cfg)
	units := a.units.(*processUnits)
	stop := runInBackground(t, a)
	waitUntil(t, "first event batch", func() bool { return client.events.Load() == 1 })
	id := onlyReport(t, a).GetAttemptId()
	stop()
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "unit to exit while the runner is down", func() bool {
		state, err := units.state(t.Context(), unitPrefix+id)
		return err == nil && !state.Active
	})
	sys.check(t, id, measures.StateOpen)

	b := testRunner(t, cfg)
	b.units = units
	runInBackground(t, b)
	waitUntil(t, "result from the exited unit", func() bool {
		record, err := sys.store.Attempt(t.Context(), id)
		return err == nil && record.State == measures.StateEnded
	})
	if starts := units.startCount(unitPrefix + id); starts != 1 {
		t.Fatalf("starts after adoption = %d, want 1", starts)
	}
	assertStoredStream(t, sys, id)
	assertFakeResult(t, sys.check(t, id, measures.StateEnded), 1)
}

func TestAdoptionStopsOrphanUnit(t *testing.T) {
	r := testRunner(t, Config{Root: t.TempDir()})
	dir := t.TempDir()
	stdin := filepath.Join(dir, "stdin")
	if err := os.WriteFile(stdin, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Leave one unit of each kind active to catch adoption that sweeps only attempts.
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{unitPrefix + "orphan", hostPrefix + "x", fetchPrefix + "x", checkPrefix + "x"} {
		if err := r.units.start(t.Context(), unitSpec{
			Name:    name,
			Dir:     dir,
			Argv:    []string{bash, "-c", `exec "$1" 60`, "fixture", sleep},
			Runtime: time.Minute,
			Stdin:   stdin,
			Stdout:  filepath.Join(dir, name+".out"),
			Stderr:  filepath.Join(dir, name+".err"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	if names, err := r.units.list(t.Context(), ""); err != nil || len(names) != 0 {
		t.Fatalf("units after adoption = %v, want none (error %v)", names, err)
	}
}

func TestRestartReplaysUnacknowledgedEventsOfEndedAttempt(t *testing.T) {
	sys := startLeaseSystem(t)
	cfg := runnerConfig(t, sys.client, "a-token", buildHarness(t))
	sys.want(t, controlplane.Key{Kind: controlplane.WorkItem, ID: "1"})
	a := testRunner(t, cfg)
	if err := a.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, a)
	id := onlyReport(t, a).GetAttemptId()

	// A persisted the final result but shut down before uploading its events.
	b := testRunner(t, cfg)
	b.units = a.units
	if err := b.adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, b)
	if report := onlyReport(t, b); report.GetResult() != nil {
		t.Fatalf("reloaded result became eligible before replay uploads: %v", report)
	}
	uploadOnce(t, b)
	syncOnce(t, b)
	assertFakeResult(t, sys.check(t, id, measures.StateEnded), 1)
	if starts := a.units.(*processUnits).startCount(unitPrefix + id); starts != 1 {
		t.Fatalf("locally ended attempt started %d times, want 1", starts)
	}
}

func roundFileCount(t *testing.T, r *Runner) int {
	t.Helper()
	var n int
	if err := r.db.QueryRow("SELECT count(*) FROM round_files").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRunnerUploadsRecordedRoundFiles(t *testing.T) {
	sys := startLeaseSystem(t)
	cfg := runnerConfig(t, sys.client, "a-token", buildHarness(t))
	sys.want(t, controlplane.Key{Kind: controlplane.WorkItem, ID: "1"})
	a := testRunner(t, cfg)
	if err := a.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, a)
	id := onlyReport(t, a).GetAttemptId()
	round1 := map[string][]byte{"failure.md": []byte("red"), "ruled-out.md": []byte("not the cache")}
	round2 := map[string][]byte{"summary.md": []byte("compacted")}
	if err := a.recordRoundFiles(id, 1, round1); err != nil {
		t.Fatal(err)
	}
	if err := a.recordRoundFiles(id, 2, round2); err != nil {
		t.Fatal(err)
	}
	if err := a.recordRoundFiles(id, 1, map[string][]byte{"failure.md": []byte("changed")}); err != nil {
		t.Fatal(err)
	}

	// A restarts before uploading, so only the persisted outbox can deliver them.
	b := testRunner(t, cfg)
	b.units = a.units
	if err := b.adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, b)
	uploadOnce(t, b)
	got, err := sys.store.AttemptRoundFiles(t.Context(), id)
	if want := map[int64]map[string][]byte{1: round1, 2: round2}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("control plane round files = %v, want %v (error %v)", got, want, err)
	}
	if n := roundFileCount(t, b); n != 0 {
		t.Fatalf("outbox holds %d rows after the control plane held every round", n)
	}
	uploadOnce(t, b)
	if again, err := sys.store.AttemptRoundFiles(t.Context(), id); err != nil || !reflect.DeepEqual(again, got) {
		t.Fatalf("repeated upload changed round files: %v (error %v)", again, err)
	}
}

type observedMachineSync struct {
	apiv1.APIClient
	records []*apiv1.MachineRecord
	fail    bool
}

func (c *observedMachineSync) Sync(ctx context.Context, req *apiv1.SyncRequest, opts ...grpc.CallOption) (*apiv1.SyncResponse, error) {
	c.records = req.GetMachineRecords()
	if c.fail {
		return nil, status.Error(codes.Unavailable, "sync did not reach the control plane")
	}
	return c.APIClient.Sync(ctx, req, opts...)
}

// Reject attributing a command to the snapshot current when it finishes,
// settling an attempt with a result still in the outbox, using one execution
// mode for the whole attempt, or changing the host-tool search order.
func TestRunnerStoresCommandResultWithMachineRecord(t *testing.T) {
	sys := startLeaseSystem(t)
	cfg := runnerConfig(t, sys.client, "a-token", buildHarness(t))
	cfg.HostPath = []string{"/tools/z", "/tools/z", "/tools/a"}
	cfg.RuntimeRoot = t.TempDir()
	envBin, err := exec.LookPath("env")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Sandbox.Env = envBin
	head := testRepo(t).main
	if err := sys.store.RecordTarget([]byte(`
[commands]
prepare = ["/bin/sh", "-c", "while test ! -e finish; do sleep 0.01; done; exit 7"]
check = ["/bin/sh", "-c", "exit 0"]
timeout = "30s"
[environment]
shell = "default"
[priority]
field = "Priority"
options = ["p0"]
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
area_prefix = "area/"
`), head); err != nil {
		t.Fatal(err)
	}
	if err := sys.leases.Want(controlplane.Job{
		Grant:  controlplane.Grant{WorkItem: "1", Role: "implementer", Profile: testProfile, WritesBranch: true, Branch: "wi-1", StartHead: head},
		Slots:  map[string]int{"agent": 1},
		Brief:  deliveryBrief,
		Rounds: 1,
	}); err != nil {
		t.Fatal(err)
	}

	r := testRunner(t, cfg)
	facts := machine.Record{
		NixVersion:      "nix (Nix) 2.34",
		NixSystem:       "x86_64-linux",
		Kernel:          "6.12.1",
		CPU:             "example CPU",
		Cores:           8,
		KVM:             "usable",
		CacheFilesystem: "0x9123683e",
	}
	r.observeMachine = func(context.Context) machine.Record { return facts }
	r.currentUser = func() (*user.User, error) { return &user.User{Username: "runner"}, nil }
	syncOnce(t, r)
	id := onlyReport(t, r).GetAttemptId()
	units := r.units.(*processUnits)
	waitUntil(t, "prepare to start", func() bool { return units.startCount(fetchPrefix+id) == 1 })

	want := facts
	want.Runner, want.Version = "a", cfg.Build
	want.HostPath = cfg.HostPath
	facts.Kernel = "6.12.2"
	syncOnce(t, r)
	if err := os.WriteFile(filepath.Join(r.layout.worktree("1"), "finish"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, r)
	if result := onlyReport(t, r).GetResult(); result != nil {
		t.Fatalf("attempt result was eligible before command results were uploaded: %v", result)
	}
	spec, err := r.hostUnit(r.attempts[id].lease, []string{"/bin/sh", "-c", "exit 0"}, sandbox.Env{}, false, os.DevNull, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.runRecordedCommand(t.Context(), id, "host-check", spec); err != nil {
		t.Fatal(err)
	}
	uploadOnce(t, r)
	results, err := sys.store.CommandResults(t.Context(), id)
	if err != nil || len(results) != 2 {
		t.Fatalf("stored commands = %+v (error %v), want two", results, err)
	}
	result := results[0]
	if result.Number != 1 || result.Name != "prepare" || result.Outcome != "failed" || result.ExitStatus != 7 || result.Host {
		t.Fatalf("stored command = %+v, want sandboxed prepare failed with exit status 7", result)
	}
	got, found, err := sys.store.MachineRecord(t.Context(), result.MachineDigest)
	if err != nil || !found || !reflect.DeepEqual(got, want) {
		t.Fatalf("machine %q = %+v, found %t (error %v), want %+v", result.MachineDigest, got, found, err, want)
	}
	result = results[1]
	if result.Number != 2 || result.Name != "host-check" || result.Outcome != "passed" || result.ExitStatus != 0 || !result.Host {
		t.Fatalf("stored command = %+v, want host-check passed on the host", result)
	}
	want.Kernel = "6.12.2"
	got, found, err = sys.store.MachineRecord(t.Context(), result.MachineDigest)
	if err != nil || !found || !reflect.DeepEqual(got, want) {
		t.Fatalf("machine %q = %+v, found %t (error %v), want %+v", result.MachineDigest, got, found, err, want)
	}
}

// Reject retiring a record when sync fails, uploading unchanged records each
// time, and retaining only one snapshot per runner or across registrations.
func TestRunnerSyncsChangedAndUnacknowledgedMachineRecords(t *testing.T) {
	sys := startLeaseSystem(t)
	client := &observedMachineSync{APIClient: sys.client}
	cfg := Config{Client: client, Token: "a-token", Root: t.TempDir()}
	kernel := "first"
	newRunner := func() *Runner {
		r, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.db.Close() })
		r.observeMachine = func(context.Context) machine.Record { return machine.Record{Kernel: kernel} }
		return r
	}
	r := newRunner()
	syncOnce(t, r)
	if len(client.records) != 1 {
		t.Fatalf("registration sent %d records, want one", len(client.records))
	}
	first := client.records[0].GetDigest()

	kernel, client.fail = "second", true
	if err := r.sync(t.Context()); status.Code(err) != codes.Unavailable {
		t.Fatalf("sync error = %v, want Unavailable", err)
	}
	if len(client.records) != 1 || client.records[0].GetDigest() == first {
		t.Fatalf("changed observation sent %v, want one new digest", client.records)
	}
	second := client.records[0].GetDigest()

	kernel, client.fail = "third", false
	syncOnce(t, r)
	digests := map[string]string{first: "first", second: "second"}
	if len(client.records) != 2 {
		t.Fatalf("sync after failure sent %v, want both pending records", client.records)
	}
	for _, record := range client.records {
		if digest := record.GetDigest(); digest != second {
			digests[digest] = "third"
		}
	}
	if len(digests) != 3 {
		t.Fatalf("digests = %v, want three distinct observations", digests)
	}
	for digest, want := range digests {
		record, found, err := sys.store.MachineRecord(t.Context(), digest)
		if err != nil || !found || record.Kernel != want {
			t.Fatalf("machine %s kernel = %q, found %t (error %v), want %q", digest, record.Kernel, found, err, want)
		}
	}
	syncOnce(t, r)
	if len(client.records) != 0 {
		t.Fatalf("unchanged observation sent %v, want no records", client.records)
	}
	syncOnce(t, newRunner())
	if len(client.records) != 1 || digests[client.records[0].GetDigest()] != "third" {
		t.Fatalf("registration after restart sent %v, want the current record", client.records)
	}
}

func TestRunnerUploadsResultsThatDoNotFitTheSync(t *testing.T) {
	sys := startLeaseSystem(t)
	cfg := runnerConfig(t, sys.client, "a-token", buildHarness(t))
	cfg.Slots = map[string]int{"agent": 2, "build": 1}
	for _, id := range []string{"1", "2"} {
		sys.want(t, controlplane.Key{Kind: controlplane.WorkItem, ID: id})
	}
	r := testRunner(t, cfg)
	if err := r.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, r)
	uploadOnce(t, r)
	ids := slices.Sorted(maps.Keys(r.attempts))
	if len(ids) != 2 {
		t.Fatalf("runner holds attempts %v, want two", ids)
	}
	// Two results cannot share one sync message.
	bodies := make(map[string][]byte)
	for _, id := range ids {
		bodies[id] = []byte(`"` + id + strings.Repeat("x", 600<<10) + `"`)
		r.attempts[id].result.Body = bodies[id]
	}

	syncOnce(t, r)
	for _, id := range ids {
		if record := sys.check(t, id, measures.StateEnded); !bytes.Equal(record.Result, bodies[id]) {
			t.Fatalf("attempt %s holds a %d byte result that is not its own", id, len(record.Result))
		}
	}

	for _, id := range ids {
		if _, err := sys.store.SettleApplied(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	syncOnce(t, r)
	var held int
	if err := r.db.QueryRow("SELECT count(*) FROM attempts").Scan(&held); err != nil || held != 0 || len(r.attempts) != 0 {
		t.Fatalf("settled results left %d stored attempts and %d in memory (error %v)", held, len(r.attempts), err)
	}
}

func TestResultWaitsForRoundFilesAcrossASyncBeforeTheUpload(t *testing.T) {
	sys := startLeaseSystem(t)
	cfg := runnerConfig(t, sys.client, "a-token", buildHarness(t))
	sys.want(t, controlplane.Key{Kind: controlplane.WorkItem, ID: "1"})
	r := testRunner(t, cfg)
	if err := r.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, r)
	uploadOnce(t, r)
	id := onlyReport(t, r).GetAttemptId()
	if err := r.recordRoundFiles(id, 1, map[string][]byte{"failure.md": []byte("red")}); err != nil {
		t.Fatal(err)
	}

	// A sync that runs before the upload must not carry the result: settlement
	// would acknowledge the attempt and delete the unsent files.
	if err := r.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	sys.check(t, id, measures.StateOpen)
	if len(r.attempts) != 1 {
		t.Fatal("runner dropped an attempt that holds unsent round files")
	}
	uploadOnce(t, r)
	syncOnce(t, r)
	sys.check(t, id, measures.StateEnded)
	if files, err := sys.store.AttemptRoundFiles(t.Context(), id); err != nil || len(files[1]) != 1 {
		t.Fatalf("round files = %v (error %v), want round 1 held", files, err)
	}
}

type worldCallUploads struct {
	apiv1.APIClient
	chunks       []*apiv1.WorldCallChunk
	dropResponse bool
	beforeResult func()
}

func (c *worldCallUploads) Upload(ctx context.Context, req *apiv1.UploadRequest, opts ...grpc.CallOption) (*apiv1.UploadResponse, error) {
	if req.GetResult() != nil && c.beforeResult != nil {
		c.beforeResult()
	}
	response, err := c.APIClient.Upload(ctx, req, opts...)
	if chunk := req.GetWorldCall(); chunk != nil {
		c.chunks = append(c.chunks, proto.CloneOf(chunk))
		if err == nil && c.dropResponse {
			c.dropResponse = false
			return nil, status.Error(codes.Unavailable, "lost world call response")
		}
	}
	return response, err
}

func TestRunnerUploadsJourneyWorldCalls(t *testing.T) {
	// Reject uploading development, reserved or other roles' records, sending
	// the result before the record is acknowledged, and replaying stored bytes
	// as duplicate calls after a lost response. Reject scanning only the outer
	// JSON or skipping screening when a restarted runner has no live adapter.
	for _, tc := range []struct {
		name, role string
		unstaged   bool
	}{
		{name: "journey", role: "journey-runner"},
		{name: "unstaged after restart", role: "journey-runner", unstaged: true},
		{name: "reviewer", role: "reviewer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			client := &worldCallUploads{APIClient: sys.client, dropResponse: true}
			harness := buildHarness(t).WithSignIn(signInFixturePath)
			cfg := runnerConfig(t, client, "a-token", harness)
			writeSignInFixture(t, cfg.Root, signInFixtureValue)
			r := testRunner(t, cfg)
			sys.wantRole(t, controlplane.Key{Kind: controlplane.WorkItem, ID: "1"}, tc.role)
			ctx, cancel := r.apiContext(t.Context())
			defer cancel()
			granted, err := client.Sync(ctx, &apiv1.SyncRequest{
				Labels:                     r.labels(),
				FreeSlots:                  map[string]int32{"agent": 1},
				SupportsScreenedWorldCalls: true,
			})
			if err != nil || len(granted.GetGranted()) != 1 {
				t.Fatalf("grant = %v (error %v)", granted, err)
			}
			lease := granted.GetGranted()[0]
			id := lease.GetAttemptId()
			a := &attempt{
				lease: lease,
				phase: started,
				signIn: attemptSignIn{
					declared: true,
					needs:    agent.SandboxNeeds{CredentialPaths: []string{signInFixturePath}},
				},
			}
			if err := r.saveAttempt(a); err != nil {
				t.Fatal(err)
			}
			if err := r.saveSignInPaths(a); err != nil {
				t.Fatal(err)
			}
			r.restoreSignIn(a, agent.Profile{Harness: "test"}, harness)
			r.attempts[id] = a
			dir := r.layout.worldReportsDir(lease.GetWorkItem(), id)
			// The client encodes each argument as base64. An interrupted
			// request preserves that line without decoding the arguments.
			line, err := json.Marshal([][]byte{[]byte("node"), []byte("status"), []byte(signInFixtureValue)})
			if err != nil {
				t.Fatal(err)
			}
			refused := apitransport.WorldCall{Number: 6, Purpose: target.PurposeJourney, Kind: "setup"}
			readWorldRequest(bytes.NewReader(line), &refused)
			if refused.Refusal == "" || !bytes.Equal(refused.RawRequest, line) {
				t.Fatal("interrupted request did not keep the refused argument line")
			}
			calls := []apitransport.WorldCall{
				{Number: 1, Purpose: target.PurposeJourney, Kind: "user", Arguments: []string{"status"}},
				{Number: 2, Purpose: target.PurposeDevelop, Kind: "setup"},
				{Number: 3, Purpose: target.PurposeJourney, Refusal: "unknown position"},
				{Number: 5, Purpose: target.PurposeJourney, Kind: "user", Arguments: []string{signInFixtureValue}},
				refused,
				{Number: 10, Purpose: target.PurposeJourney, RawRequest: bytes.Repeat([]byte("x"), apitransport.MaxMessageSize)},
			}
			raw := make(map[int64][]byte)
			for _, call := range calls {
				data, err := json.Marshal(call)
				if err != nil {
					t.Fatal(err)
				}
				// Whitespace is part of the file being uploaded.
				data = append(data, '\n')
				raw[int64(call.Number)] = data
				writeTestFile(t, filepath.Join(dir, fmt.Sprintf("%d.json", call.Number)), string(data))
			}
			writeTestFile(t, filepath.Join(dir, "4.json"), "")

			uploadOnce(t, r)
			if len(client.chunks) != 0 || a.worldCallsHeld {
				t.Fatal("uploaded a world call record while the attempt was running")
			}
			result := &apiv1.AttemptResult{Kind: apitransport.KindRole, Outcome: "done", Body: []byte("{}")}
			if tc.unstaged {
				// Stand in for an ended attempt saved without a screened copy.
				a.phase, a.result = ended, result
				if err := r.saveAttempt(a); err != nil {
					t.Fatal(err)
				}
				r = testRunner(t, cfg)
				a = r.attempts[id]
			} else if err := r.saveEndedAttempt(a, result); err != nil {
				t.Fatal(err)
			}
			if tc.role == "journey-runner" {
				expected := []apitransport.WorldCall{calls[0], calls[2]}
				for _, call := range calls[3:5] {
					expected = append(expected, apitransport.WorldCall{
						Number:   call.Number,
						Attempt:  id,
						Purpose:  target.PurposeJourney,
						Kind:     call.Kind,
						Withheld: true,
					})
				}
				expected = append(expected, calls[5])
				if !tc.unstaged {
					// A token refresh before the first upload must not cause
					// a restart to stage the raw record using only the new value.
					writeSignInFixture(t, cfg.Root, "replacement-sign-in")
					r = testRunner(t, cfg)
					a = r.attempts[id]
				}
				assertCalls := func() {
					t.Helper()
					if got, err := sys.store.AttemptWorldCalls(t.Context(), id); err != nil || !reflect.DeepEqual(got, expected) {
						t.Fatalf("stored %d calls, want the screened record (error %v)", len(got), err)
					}
				}
				client.beforeResult = assertCalls
				if onlyReport(t, r).GetResult() != nil {
					t.Fatal("result ready before world calls were uploaded")
				}
				a.resultDeferred = true
				if err := r.uploadAttempt(t.Context(), id); status.Code(err) != codes.Unavailable {
					t.Fatalf("upload returned %v, want lost response", err)
				}
				sys.check(t, id, measures.StateOpen)
				if onlyReport(t, r).GetResult() != nil {
					t.Fatal("result ready after an unacknowledged upload")
				}
				// Exercise the deferred result path as well as sync eligibility.
				uploadOnce(t, r)
				sys.check(t, id, measures.StateEnded)
				assertCalls()
				uploadOnce(t, r)
				var numbers []int64
				for _, chunk := range client.chunks {
					if chunk.GetOffset() == 0 {
						numbers = append(numbers, chunk.GetNumber())
					}
					if bytes.Contains(chunk.GetData(), []byte(signInFixtureValue)) {
						t.Fatal("uploaded a chunk containing the sign-in fixture")
					}
					if chunk.GetNumber() == 5 || chunk.GetNumber() == 6 {
						var fields map[string]json.RawMessage
						if err := json.Unmarshal(chunk.GetData(), &fields); err != nil || len(fields) != 5 ||
							string(fields["withheld"]) != "true" {
							t.Fatalf("uploaded call %d with more than its withheld form", chunk.GetNumber())
						}
						continue
					}
					data := raw[chunk.GetNumber()]
					offset := chunk.GetOffset()
					if chunk.GetSize() != int64(len(data)) || !bytes.Equal(chunk.GetData(), data[offset:offset+int64(len(chunk.GetData()))]) {
						t.Fatalf("chunk for call %d at %d differs from its file", chunk.GetNumber(), offset)
					}
				}
				if !slices.Equal(numbers, []int64{1, 1, 3, 5, 6, 10}) {
					t.Fatalf("uploaded calls = %v, want 1 repeated, then 3, 5, 6 and 10", numbers)
				}
			} else {
				if onlyReport(t, r).GetResult() == nil {
					t.Fatal("reviewer result waits for world calls")
				}
				uploadOnce(t, r)
				if len(client.chunks) != 0 || a.worldCallsHeld {
					t.Fatal("reviewer uploaded a world call record")
				}
				if got, err := sys.store.AttemptWorldCalls(t.Context(), id); err != nil || len(got) != 0 {
					t.Fatalf("reviewer stored %d world calls (error %v)", len(got), err)
				}
			}
		})
	}
}

func TestRunnerSettlesJourneyWithUnreadableWorldCalls(t *testing.T) {
	// Reject blocking a failed result on a corrupt record or uploading the
	// subset of the record that parses.
	sys := startLeaseSystem(t)
	client := &worldCallUploads{APIClient: sys.client}
	r := testRunner(t, runnerConfig(t, client, "a-token", buildHarness(t)))
	sys.wantRole(t, controlplane.Key{Kind: controlplane.WorkItem, ID: "1"}, "journey-runner")
	ctx, cancel := r.apiContext(t.Context())
	defer cancel()
	granted, err := client.Sync(ctx, &apiv1.SyncRequest{
		Labels:                     r.labels(),
		FreeSlots:                  map[string]int32{"agent": 1},
		SupportsScreenedWorldCalls: true,
	})
	if err != nil || len(granted.GetGranted()) != 1 {
		t.Fatalf("grant = %v (error %v)", granted, err)
	}
	lease := granted.GetGranted()[0]
	id := lease.GetAttemptId()
	a := &attempt{lease: lease, phase: started}
	if err := r.saveAttempt(a); err != nil {
		t.Fatal(err)
	}
	r.attempts[id] = a
	dir := r.layout.worldReportsDir(lease.GetWorkItem(), id)
	writeTestFile(t, filepath.Join(dir, "1.json"), `{"number":1,"kind":"user"}`)
	writeTestFile(t, filepath.Join(dir, "2.json"), `{"number":2`)
	result := &apiv1.AttemptResult{
		Kind:    apitransport.KindRole,
		Outcome: string(measures.OutcomeDone),
		Body:    []byte(`{"outcomes":[{"expected":"Ready","status":"pass","calls":["1"],"observed":"Ready."}],"surprises":[],"failed_state":null}`),
	}
	r.mu.Lock()
	err = r.readTurnEnded(a, result, nil, nil, "")
	r.mu.Unlock()
	if err != nil || a.phase != ended || a.result.GetOutcome() != string(measures.OutcomeFailed) {
		t.Fatalf("collected result = %v (error %v), want failed ended attempt", a.result, err)
	}
	// Exercise the result upload in the same pass that attempts the record.
	a.resultDeferred = true
	uploadOnce(t, r)
	if record := sys.check(t, id, measures.StateEnded); record.Outcome != measures.OutcomeFailed || !bytes.Equal(record.Result, a.result.GetBody()) {
		t.Fatalf("stored result = %+v, want collected failure", record)
	}
	if len(client.chunks) != 0 {
		t.Fatal("uploaded part of an unreadable world call record")
	}
	if calls, err := sys.store.AttemptWorldCalls(t.Context(), id); err != nil || len(calls) != 0 {
		t.Fatalf("stored %d world calls (error %v), want none", len(calls), err)
	}
	if settled, err := sys.store.SettleApplied(t.Context(), id); !settled || err != nil {
		t.Fatalf("settle failed result = (%t, %v)", settled, err)
	}
	syncOnce(t, r)
	if len(r.attempts) != 0 {
		t.Fatal("runner retained the settled attempt")
	}
}

// Reject freezing an empty record on a transient read failure, reporting
// the result before the whole record is held, or blocking other uploads.
func TestRunnerRetriesWorldCallRead(t *testing.T) {
	for _, staged := range []bool{false, true} {
		name := "original"
		if staged {
			name = "staged"
		}
		t.Run(name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			client := &worldCallUploads{APIClient: sys.client}
			r := testRunner(t, runnerConfig(t, client, "a-token", buildHarness(t)))
			sys.wantRole(t, controlplane.Key{Kind: controlplane.WorkItem, ID: "1"}, "journey-runner")
			sys.want(t, controlplane.Key{Kind: controlplane.WorkItem, ID: "2"})
			ctx, cancel := r.apiContext(t.Context())
			defer cancel()
			reply, err := client.Sync(ctx, &apiv1.SyncRequest{
				Labels:                     r.labels(),
				FreeSlots:                  map[string]int32{"agent": 2},
				SupportsScreenedWorldCalls: true,
			})
			if err != nil || len(reply.GetGranted()) != 2 {
				t.Fatalf("grants = %v (error %v)", reply, err)
			}
			journey, other := reply.GetGranted()[0], reply.GetGranted()[1]
			if journey.GetRole() != "journey-runner" {
				journey, other = other, journey
			}
			item, id := journey.GetWorkItem(), journey.GetAttemptId()
			path := filepath.Join(r.layout.worldReportsDir(item, id), "1.json")
			const record = "{\"number\":1,\"purpose\":\"journey\",\"kind\":\"user\",\"arguments\":[\"status\"]}\n"
			if staged {
				writeTestFile(t, path, record)
			} else if err := os.MkdirAll(path, 0o700); err != nil {
				t.Fatal(err)
			}
			result := &apiv1.AttemptResult{Kind: apitransport.KindRole, Outcome: "done", Body: []byte("{}")}
			for _, lease := range []*apiv1.Lease{journey, other} {
				a := &attempt{lease: lease, phase: started}
				if err := r.saveAttempt(a); err != nil {
					t.Fatal(err)
				}
				r.attempts[lease.GetAttemptId()] = a
				if err := r.saveEndedAttempt(a, result); err != nil {
					t.Fatal(err)
				}
				a.resultDeferred = true
			}
			if staged {
				path = filepath.Join(r.layout.worldUploadDir(item, id), "1.json")
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			uploadOnce(t, r)
			a := r.attempts[id]
			if len(client.chunks) != 0 || r.resultReady(a) {
				t.Fatal("unreadable record sent chunks or released its result")
			}
			sys.check(t, id, measures.StateOpen)
			sys.check(t, other.GetAttemptId(), measures.StateEnded)

			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, path, record)
			uploadOnce(t, r)
			sys.check(t, id, measures.StateEnded)
			if len(client.chunks) != 1 || client.chunks[0].GetNumber() != 1 ||
				string(client.chunks[0].GetData()) != record {
				t.Fatal("recovered upload did not send the whole call")
			}
		})
	}
}

func TestOversizedResultDoesNotBlockOtherAttempts(t *testing.T) {
	sys := startLeaseSystem(t)
	cfg := runnerConfig(t, sys.client, "a-token", buildHarness(t))
	cfg.Slots = map[string]int{"agent": 2, "build": 1}
	for _, id := range []string{"1", "2"} {
		sys.want(t, controlplane.Key{Kind: controlplane.WorkItem, ID: id})
	}
	r := testRunner(t, cfg)
	if err := r.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, r)
	uploadOnce(t, r)
	ids := slices.Sorted(maps.Keys(r.attempts))
	if len(ids) != 2 {
		t.Fatalf("runner holds attempts %v, want two", ids)
	}
	r.attempts[ids[0]].result.Body = []byte(`"` + strings.Repeat("x", apitransport.MaxMessageSize) + `"`)
	if err := r.recordRoundFiles(ids[1], 1, map[string][]byte{"failure.md": []byte("red")}); err != nil {
		t.Fatal(err)
	}

	syncOnce(t, r)
	syncOnce(t, r)
	sys.check(t, ids[0], measures.StateOpen)
	if files, err := sys.store.AttemptRoundFiles(t.Context(), ids[1]); err != nil || len(files[1]) != 1 {
		t.Fatalf("round files of the later attempt = %v (error %v), want round 1 held", files, err)
	}
	sys.check(t, ids[1], measures.StateEnded)
}

func TestOversizedRoundFilesAreRefusedAndDoNotBlockOtherAttempts(t *testing.T) {
	sys := startLeaseSystem(t)
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	cfg := runnerConfig(t, sys.client, "a-token", stderrHarness{Harness: buildHarness(t), bash: bash})
	cfg.Slots = map[string]int{"agent": 2, "build": 1}
	for _, id := range []string{"1", "2"} {
		sys.want(t, controlplane.Key{Kind: controlplane.WorkItem, ID: id})
	}
	r := testRunner(t, cfg)
	if err := r.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, r)
	ids := slices.Sorted(maps.Keys(r.attempts))
	if len(ids) != 2 {
		t.Fatalf("runner holds attempts %v, want two", ids)
	}

	// Pick the file length where the round alone fits and the request that
	// carries it does not, so neither a sum of data lengths nor the size of the
	// round without its envelope passes.
	generation := r.attempts[ids[0]].lease.GetGeneration()
	var oversized map[string][]byte
	for n := apitransport.MaxMessageSize; n > 0; n-- {
		round := &apiv1.RoundFiles{Round: 1, Files: map[string][]byte{"failure.md": make([]byte, n)}}
		request := &apiv1.UploadRequest{AttemptId: ids[0], Generation: generation, Body: &apiv1.UploadRequest_RoundFiles{RoundFiles: round}}
		if proto.Size(round) <= apitransport.MaxMessageSize && proto.Size(request) > apitransport.MaxMessageSize {
			oversized = round.Files
			break
		}
	}
	if oversized == nil {
		t.Fatal("no file length makes the request exceed the limit while the round fits")
	}
	if n := len(oversized["failure.md"]); n >= apitransport.MaxMessageSize {
		t.Fatalf("summed data %d is not under the limit %d", n, apitransport.MaxMessageSize)
	}
	if err := r.recordRoundFiles(ids[0], 1, oversized); err == nil {
		t.Fatal("a round whose request exceeds the upload limit was recorded")
	}
	if n := roundFileCount(t, r); n != 0 {
		t.Fatalf("refused round left %d outbox rows", n)
	}

	// The producer corrects the round it got wrong, under the same sequence.
	if err := r.recordRoundFiles(ids[0], 1, map[string][]byte{"failure.md": []byte("red")}); err != nil {
		t.Fatal(err)
	}
	syncOnce(t, r)
	syncOnce(t, r)
	files, err := sys.store.AttemptRoundFiles(t.Context(), ids[0])
	if err != nil || len(files) != 1 || string(files[1]["failure.md"]) != "red" {
		t.Fatalf("round files = %v (error %v), want round 1 with red", files, err)
	}
	if n := roundFileCount(t, r); n != 0 {
		t.Fatalf("outbox holds %d rows after upload", n)
	}
	events, err := sys.store.AttemptEvents(t.Context(), ids[1])
	if err != nil || len(events) == 0 {
		t.Fatalf("events of the later attempt = %+v (error %v), want some", events, err)
	}
	log, err := sys.store.AttemptLog(t.Context(), ids[1])
	if err != nil || len(log) == 0 {
		t.Fatalf("log of the later attempt = %q (error %v), want some", log, err)
	}
}

func TestRecordRoundFilesRefusesNamesTheControlPlaneRefuses(t *testing.T) {
	sys := startLeaseSystem(t)
	cfg := runnerConfig(t, sys.client, "a-token", buildHarness(t))
	sys.want(t, controlplane.Key{Kind: controlplane.WorkItem, ID: "1"})
	r := testRunner(t, cfg)
	if err := r.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, r)
	id := onlyReport(t, r).GetAttemptId()
	if err := r.recordRoundFiles(id, 1, map[string][]byte{"reports/failure.md": []byte("red")}); err == nil {
		t.Fatal("a name with a path separator was recorded")
	}
	if n := roundFileCount(t, r); n != 0 {
		t.Fatalf("refused round left %d outbox rows", n)
	}
	if err := r.recordRoundFiles(id, 1, map[string][]byte{"failure\xff.md": []byte("red")}); err == nil {
		t.Fatal("a name that is not valid UTF-8 was recorded")
	}
	if n := roundFileCount(t, r); n != 0 {
		t.Fatalf("refused round left %d outbox rows", n)
	}
	// The producer can correct the round it got wrong, with an empty file beside a nonempty one.
	if err := r.recordRoundFiles(id, 1, map[string][]byte{"failure.md": []byte("red"), "empty": nil}); err != nil {
		t.Fatal(err)
	}
	syncOnce(t, r)
	files, err := sys.store.AttemptRoundFiles(t.Context(), id)
	empty, held := files[1]["empty"]
	if err != nil || !held || len(empty) != 0 || string(files[1]["failure.md"]) != "red" {
		t.Fatalf("round files = %v (error %v), want the empty and the nonempty file", files, err)
	}
	if n := roundFileCount(t, r); n != 0 {
		t.Fatalf("outbox holds %d rows after upload", n)
	}
}

func TestAcknowledgementDeletesTheAttemptsRoundFiles(t *testing.T) {
	sys := startLeaseSystem(t)
	cfg := runnerConfig(t, sys.client, "a-token", buildHarness(t))
	sys.want(t, controlplane.Key{Kind: controlplane.WorkItem, ID: "1"})
	r := testRunner(t, cfg)
	if err := r.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, r)
	id := onlyReport(t, r).GetAttemptId()
	if err := r.recordRoundFiles(id, 1, map[string][]byte{"failure.md": []byte("red")}); err != nil {
		t.Fatal(err)
	}
	// A failure while deleting the outbox must leave the attempt loadable, so a
	// restart cannot strand rows that no attempt owns.
	if _, err := r.db.Exec(`CREATE TRIGGER refuse_outbox_delete BEFORE DELETE ON round_files
		BEGIN SELECT RAISE(ABORT, 'outbox delete refused'); END`); err != nil {
		t.Fatal(err)
	}
	if err := r.receive(t.Context(), &apiv1.SyncResponse{Acknowledged: []string{id}}); err == nil {
		t.Fatal("acknowledgement succeeded while the outbox delete failed")
	}
	var attempts int
	if err := r.db.QueryRow("SELECT count(*) FROM attempts").Scan(&attempts); err != nil || attempts != 1 || roundFileCount(t, r) != 1 {
		t.Fatalf("failed acknowledgement left %d attempts and %d round file rows, want 1 and 1 (error %v)", attempts, roundFileCount(t, r), err)
	}
	if _, err := r.db.Exec("DROP TRIGGER refuse_outbox_delete"); err != nil {
		t.Fatal(err)
	}
	receiveOnce(t, r, &apiv1.SyncResponse{Acknowledged: []string{id}})
	if err := r.db.QueryRow("SELECT count(*) FROM attempts").Scan(&attempts); err != nil || attempts != 0 || roundFileCount(t, r) != 0 {
		t.Fatalf("acknowledgement left %d attempts and %d round file rows (error %v)", attempts, roundFileCount(t, r), err)
	}
}

type scratchWriter struct {
	agent.Harness
	scratch func() string
}

// Decode leaves what a tool copying from the Nix store leaves in the sandbox's
// /tmp: a directory without write permission that holds a file.
func (h *scratchWriter) Decode(resume *agent.Session, stream io.Reader, emit func(agent.Event) error) error {
	dir := filepath.Join(h.scratch(), "copied")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o444); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		return err
	}
	return h.Harness.Decode(resume, stream, emit)
}

// A read-only scratch folder must neither stop
// the runner nor keep the attempt from ending with its result.
func TestReadOnlyScratchDoesNotKeepTheResult(t *testing.T) {
	sys := startLeaseSystem(t)
	cfg := runnerConfig(t, sys.client, "a-token", nil)
	harness := &scratchWriter{Harness: buildHarness(t)}
	cfg.Harnesses["test"] = harness
	harness.scratch = func() string {
		matches, _ := filepath.Glob(filepath.Join(cfg.Root, "work", "*", "tmp", "*"))
		if len(matches) != 1 {
			t.Errorf("scratch folders = %v, want one", matches)
			return t.TempDir()
		}
		return matches[0]
	}
	a := testRunner(t, cfg)
	sys.want(t, controlplane.Key{Kind: controlplane.WorkItem, ID: "1"})
	syncOnce(t, a)
	waitForAttempts(t, a)
	select {
	case err := <-a.failures:
		t.Fatalf("runner stopped: %v", err)
	default:
	}
	uploadOnce(t, a)
	syncOnce(t, a)
	assertFakeResult(t, sys.check(t, onlyReport(t, a).GetAttemptId(), measures.StateEnded), 1)
	if matches, _ := filepath.Glob(filepath.Join(cfg.Root, "work", "*", "tmp", "*")); len(matches) != 0 {
		t.Fatalf("scratch folders left: %v", matches)
	}
}

// A runner with no build slot cannot realise a shell, so it must not take
// agent leases it would then fail.
func TestRunnerWithoutBuildSlotAdvertisesNoCapacity(t *testing.T) {
	sys := startLeaseSystem(t)
	cfg := runnerConfig(t, sys.client, "a-token", buildHarness(t))
	cfg.Slots = map[string]int{"agent": 1}
	a := testRunner(t, cfg)
	if free := requestOnce(t, a).GetFreeSlots()["agent"]; free != 0 {
		t.Fatalf("free agent slots = %d, want 0", free)
	}
}

// Reject classifying an invalid answer as an execution failure or inferring
// an execution failure when the unit produced no terminal report.
func TestRunnerTerminalCauses(t *testing.T) {
	bin := buildHarnessExecutable(t)
	for _, tc := range []struct {
		name   string
		script []byte
		cause  apitransport.TerminalCause
	}{
		{"missing answer after completion", []byte("{\"Kind\":\"end\",\"End\":\"done\",\"Resume\":\"repair\"}\n"), apitransport.CauseUnavailable},
		{"null answer in a legacy result slot", []byte("{\"Kind\":\"result\",\"Result\":null}\n{\"Kind\":\"end\",\"End\":\"done\",\"Resume\":\"repair\"}\n"), apitransport.CauseUnavailable},
		{"adapter reports missing answer", []byte("{\"Kind\":\"end\",\"End\":\"unavailable\"}\n"), apitransport.CauseUnavailable},
		{"failed after completion", append(resultScript(t, reviewerResult), []byte("{\"Kind\":\"file\",\"File\":{\"Dir\":-1}}\n")...), apitransport.CauseExecution},
		{"invalid answer one", resultScript(t, "{}"), apitransport.CauseRefusal},
		{"invalid answer two", resultScript(t, "{\"status\":\"wrong\"}"), apitransport.CauseRefusal},
		{"failed execution one", []byte("{\"Kind\":\"end\",\"End\":\"failed\"}\n"), apitransport.CauseExecution},
		{"failed execution two", []byte("{\"Kind\":\"result\",\"Result\":{}}\n{\"Kind\":\"end\",\"End\":\"failed\"}\n"), apitransport.CauseExecution},
		{"failed launch", nil, apitransport.CauseExecution},
		{"timeout", []byte("{\"Kind\":\"end\",\"End\":\"timeout\"}\n"), apitransport.CauseTimeout},
		{"vendor limit", []byte("{\"Kind\":\"end\",\"End\":\"limit\"}\n"), apitransport.CauseLimit},
		{"unavailable report", []byte("{\"Kind\":\"session\",\"Session\":\"private\"}\n"), apitransport.CauseUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			executable := bin
			if tc.script == nil {
				executable = filepath.Join(t.TempDir(), "missing-harness")
			}
			r := testRunner(t, runnerConfig(t, sys.client, "a-token", fake.New(executable, tc.script)))
			sys.wantRole(t, washupWork, "reviewer")
			syncOnce(t, r)
			waitForAttempts(t, r)
			id := onlyReport(t, r).GetAttemptId()
			uploadOnce(t, r)
			syncOnce(t, r)
			evidence, err := sys.store.AttemptEvidence(t.Context(), id)
			if err != nil || evidence.Cause != tc.cause {
				t.Fatalf("evidence = %+v, %v, want %s", evidence, err, tc.cause)
			}
		})
	}
}

type attemptStartOverride struct {
	units
	startTurn func(context.Context, unitSpec) error
}

func (u *attemptStartOverride) start(ctx context.Context, spec unitSpec) error {
	if strings.HasPrefix(spec.Name, unitPrefix) {
		return u.startTurn(ctx, spec)
	}
	return u.units.start(ctx, spec)
}

// Reject keeping launch failures only in memory or writing them at settlement.
// An absent unit after shutdown during start must still be unavailable.
func TestRunnerAdoptsUnsettledLaunch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		interrupted bool
		cause       apitransport.TerminalCause
		starts      int
	}{
		{name: "failed launch", cause: apitransport.CauseExecution, starts: 1},
		{name: "interrupted start", interrupted: true, cause: apitransport.CauseUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			harness := fake.New(filepath.Join(t.TempDir(), "missing-harness"), nil)
			gate, release := gateDecode(t, harness)
			defer release()
			cfg := runnerConfig(t, sys.client, "a-token", gate)
			a := testRunner(t, cfg)
			units := a.units.(*processUnits)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			if tc.interrupted {
				a.units = &attemptStartOverride{
					units: units,
					startTurn: func(ctx context.Context, _ unitSpec) error {
						stop()
						return ctx.Err()
					},
				}
			}
			sys.wantRole(t, washupWork, "reviewer")
			if err := a.sync(ctx); err != nil {
				t.Fatal(err)
			}
			waitFor(t, gate.started)
			stop()
			release()
			waitForAttempts(t, a)
			report := onlyReport(t, a)
			if report.GetResult() != nil {
				t.Fatal("turn settled before restart")
			}
			id := report.GetAttemptId()

			cfg.Harnesses = map[string]agent.Harness{"test": harness}
			b := testRunner(t, cfg)
			b.units = a.units
			if err := b.adopt(t.Context()); err != nil {
				t.Fatal(err)
			}
			waitForAttempts(t, b)
			syncOnce(t, b)
			syncOnce(t, b)
			evidence, err := sys.store.AttemptEvidence(t.Context(), id)
			if err != nil || evidence.Cause != tc.cause {
				t.Fatalf("evidence = %+v, %v, want %s", evidence, err, tc.cause)
			}
			if starts := units.startCount(unitPrefix + id); starts != tc.starts {
				t.Fatalf("starts = %d, want %d", starts, tc.starts)
			}
		})
	}
}

type terminalCompatibilityClient struct {
	apiv1.APIClient
	legacy bool
}

func (c *terminalCompatibilityClient) Sync(ctx context.Context, req *apiv1.SyncRequest, opts ...grpc.CallOption) (*apiv1.SyncResponse, error) {
	reply, err := c.APIClient.Sync(ctx, req, opts...)
	if err == nil && c.legacy {
		reply.AcceptsTerminalEvents = false
	}
	return reply, err
}

func (c *terminalCompatibilityClient) Upload(ctx context.Context, req *apiv1.UploadRequest, opts ...grpc.CallOption) (*apiv1.UploadResponse, error) {
	if c.legacy {
		for _, event := range req.GetEvents().GetEvents() {
			if event.GetKind() == apitransport.EventTerminal {
				return nil, status.Error(codes.InvalidArgument, "unknown attempt event kind")
			}
		}
	}
	return c.APIClient.Upload(ctx, req, opts...)
}

// Reject sending terminal events to older control planes, dropping or
// rewriting the original event, and remembering support after a rollback.
func TestRunnerUploadsTerminalEventsToOlderControlPlane(t *testing.T) {
	bin := buildHarnessExecutable(t)
	for _, tc := range []struct {
		name     string
		rollback bool
	}{
		{name: "runner upgraded first"},
		{name: "control plane rolled back", rollback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			client := &terminalCompatibilityClient{APIClient: sys.client, legacy: true}
			invalid := strings.Replace(reviewerBody("null"), "flake.lock", "missing.go", 1)
			r := testRunner(t, runnerConfig(t, client, "a-token", fake.New(bin, resultScript(t, invalid))))
			sys.wantRole(t, washupWork, "reviewer")
			if err := r.sync(t.Context()); err != nil {
				t.Fatal(err)
			}
			waitForAttempts(t, r)
			id := onlyReport(t, r).GetAttemptId()
			pending := r.attempts[id].pending
			if len(pending) == 0 || pending[len(pending)-1].GetKind() != apitransport.EventTerminal {
				t.Fatal("refusal did not leave a terminal event pending")
			}
			terminal := pending[len(pending)-1]

			if tc.rollback {
				client.legacy = false
				if err := r.sync(t.Context()); err != nil {
					t.Fatal(err)
				}
				client.legacy = true
			}
			syncOnce(t, r)
			if terminal.GetKind() != apitransport.EventTerminal {
				t.Fatal("upload rewrote the pending terminal event")
			}
			stored, err := r.storedRunnerEvents(id, terminal.GetSequence()-1)
			if err != nil || len(stored) != 1 || !proto.Equal(stored[0], terminal) {
				t.Fatalf("durable terminal event = %v, %v, want %v", stored, err, terminal)
			}

			syncOnce(t, r)
			if record := sys.check(t, id, measures.StateEnded); record.Outcome != measures.OutcomeFailed {
				t.Fatalf("stored outcome = %q, want failed", record.Outcome)
			}
			events, err := sys.store.AttemptEvents(t.Context(), id)
			if err != nil || len(events) == 0 {
				t.Fatalf("stored attempt events = %v, %v", events, err)
			}
			last := events[len(events)-1]
			if last.Kind != apitransport.EventTurn || last.Sequence != terminal.GetSequence() || !bytes.Equal(last.Data, terminal.GetData()) {
				t.Fatalf("last event = %+v, want turn with the original terminal sequence and data", last)
			}
			var report apitransport.TerminalReport
			if err := json.Unmarshal(last.Data, &report); err != nil {
				t.Fatal(err)
			}
			if report.Cause != apitransport.CauseRefusal || len(report.Problems) != 1 ||
				report.Problems[0].Path != "findings[0].at" || report.Problems[0].Message == "" {
				t.Fatalf("uploaded refusal = %+v, want validation refusal with the missing file problem", report)
			}
		})
	}
}

// Reject carrying a failed start into a later turn with the same attempt ID.
func TestRunnerAdoptsRepairAfterEarlierLaunchError(t *testing.T) {
	sys := startLeaseSystem(t)
	release := filepath.Join(t.TempDir(), "release")
	first := withFileRepairSession(resultScript(t, "{}"))
	repair := fileEvent(t, 1, "output.md", "repair started")
	harness := fake.New(buildHarnessExecutable(t), first).WithResume("repair", repair)
	prepared := &readFileHarness{Harness: harness, repairHarness: harness.WithPause(1, release)}
	cfg := runnerConfig(t, sys.client, "a-token", prepared)
	a := testRunner(t, cfg)
	prepared.runner = a
	units := a.units.(*processUnits)
	a.units = &attemptStartOverride{
		units: units,
		startTurn: func(ctx context.Context, spec unitSpec) error {
			if err := units.start(ctx, spec); err != nil {
				return err
			}
			if units.startCount(spec.Name) == 1 {
				return errors.New("unit manager did not confirm start")
			}
			return nil
		},
	}
	sys.wantRole(t, washupWork, "reviewer")
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	if err := a.sync(ctx); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, a)
	report := onlyReport(t, a)
	if report.GetResult() != nil {
		t.Fatal("invalid first turn ended the attempt")
	}
	id := report.GetAttemptId()
	if err := a.upload(ctx); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "repair unit to start", func() bool {
		state, err := units.state(ctx, unitPrefix+id)
		return err == nil && state.Active && units.startCount(unitPrefix+id) == 2
	})
	stop()
	waitForAttempts(t, a)

	cfg.Harnesses = map[string]agent.Harness{"test": harness}
	b := testRunner(t, cfg)
	b.units = units
	if err := b.adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, release, "")
	waitForAttempts(t, b)
	uploadOnce(t, b)
	syncOnce(t, b)
	evidence, err := sys.store.AttemptEvidence(t.Context(), id)
	if err != nil || evidence.Cause != apitransport.CauseUnavailable {
		t.Fatalf("evidence = %+v, %v, want %s", evidence, err, apitransport.CauseUnavailable)
	}
}
