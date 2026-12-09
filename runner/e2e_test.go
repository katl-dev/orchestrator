package runner

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"github.com/katl-dev/orchestrator/measures"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

const testProfile = "test/m/default"

func buildHarness(t *testing.T) agent.Harness {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fake-harness")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../agent/fake/cmd/fake-harness")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake harness: %v\n%s", err, output)
	}
	script, err := os.ReadFile("../agent/fake/testdata/done.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	return fake.New(bin, script)
}

func runnerConfig(t *testing.T, client apiv1.APIClient, token string, harness agent.Harness) Config {
	t.Helper()
	return Config{
		Client: client, Token: token, Build: "test-build", Labels: []string{"kvm"},
		Slots: map[string]int{"agent": 1}, Root: t.TempDir(),
		Harnesses: map[string]agent.Harness{"test": harness},
		Agent:     &agent.Config{Models: map[string]string{"test/m": "model-a"}},
	}
}

func testRunner(cfg Config) *Runner {
	r := New(cfg)
	r.execute = r.executeTestAttempt
	return r
}

type gatedHarness struct {
	agent.Harness
	started chan struct{}
	release chan struct{}
}

func gateDecode(t *testing.T, harness agent.Harness) (*gatedHarness, func()) {
	t.Helper()
	gate := &gatedHarness{Harness: harness, started: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(gate.release) })
	t.Cleanup(release)
	return gate, release
}

func (h *gatedHarness) Decode(resume *agent.Session, stream io.Reader, emit func(agent.Event) error) error {
	close(h.started)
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
}

func onlyReport(t *testing.T, r *Runner) *apiv1.AttemptReport {
	t.Helper()
	reports := r.request().GetAttempts()
	if len(reports) != 1 {
		t.Fatalf("reports = %v, want one", reports)
	}
	return reports[0]
}

type leaseTestSystem struct {
	store  *controlplane.Store
	leases *controlplane.Leases
	start  time.Time
	offset atomic.Int64
	client apiv1.APIClient
}

func startLeaseSystem(t *testing.T) *leaseTestSystem {
	t.Helper()
	sys := &leaseTestSystem{start: time.Now()}
	path := filepath.Join(t.TempDir(), "store.db")
	if _, err := controlplane.Init(t.Context(), path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(t.Context(), path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	sys.store = store
	sys.leases = controlplane.NewLeases(store, controlplane.LeaseConfig{
		Now: func() time.Time { return sys.start.Add(time.Duration(sys.offset.Load())) },
	})

	server, err := apiserver.NewServer("maintainer-token", map[string]string{"a": "a-token", "b": "b-token"},
		func() error { return nil }, func() *controlplane.Leases { return sys.leases })
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.GracefulStop()
		if err := waitFor(t, served); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("serve API: %v", err)
		}
	})
	conn, err := grpc.NewClient("passthrough:///"+listener.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithNoProxy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	sys.client = apiv1.NewAPIClient(conn)
	return sys
}

func (sys *leaseTestSystem) want(t *testing.T, key controlplane.Key) {
	t.Helper()
	err := sys.leases.Want(controlplane.Job{
		Grant: controlplane.Grant{WorkItem: key.ID, Role: "author", Profile: testProfile, WritesBranch: true},
		Slots: map[string]int{"agent": 1}, Labels: []string{"kvm"}, Brief: "attempt brief", P0: true,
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

func assertFakeResult(t *testing.T, record controlplane.AttemptRecord) {
	t.Helper()
	if record.Outcome != measures.OutcomeDone || record.UsageSequence != 1 || !record.UsageFinal ||
		record.Usage["model-a"] != (agent.Tokens{Input: 13, Output: 11, CacheRead: 10, CacheWriteShort: 14}) ||
		record.Usage["model-b"] != (agent.Tokens{Input: 4, Output: 1, CacheRead: 6, CacheWriteShort: 2}) ||
		string(record.Result) != `{"status":"done"}` {
		t.Fatalf("fake harness result was not recorded: %+v", record)
	}
}

func TestRunnerLeaseLifecycle(t *testing.T) {
	harness := buildHarness(t)
	key := controlplane.Key{Kind: controlplane.WorkItem, ID: "1"}

	t.Run("result returns within grace", func(t *testing.T) {
		sys := startLeaseSystem(t)
		a := testRunner(runnerConfig(t, sys.client, "a-token", harness))
		sys.want(t, key)
		syncOnce(t, a)
		waitForAttempts(t, a)
		id := onlyReport(t, a).GetAttemptId()

		sys.reconcile(t, "a", 4*time.Minute)
		sys.check(t, id, measures.StateOpen)
		syncOnce(t, a)
		assertFakeResult(t, sys.check(t, id, measures.StateEnded))
		if onlyReport(t, a).GetResult() == nil {
			t.Fatal("runner stopped reporting the unapplied result")
		}

		if settled, err := sys.store.SettleApplied(t.Context(), id); !settled || err != nil {
			t.Fatalf("settle current result = (%t, %v)", settled, err)
		}
		syncOnce(t, a)
		if reports := a.request().GetAttempts(); len(reports) != 0 {
			t.Fatalf("runner kept reporting after acknowledgement: %v", reports)
		}
	})

	t.Run("expiry reschedules and fences late result", func(t *testing.T) {
		sys := startLeaseSystem(t)
		reconciled := observeWorkItem(t, sys.store, key)
		a := testRunner(runnerConfig(t, sys.client, "a-token", harness))
		gate, release := gateDecode(t, harness)
		b := testRunner(runnerConfig(t, sys.client, "b-token", gate))

		sys.want(t, key)
		syncOnce(t, a)
		reconciled() // Drain the grant notification before observing expiry.
		waitForAttempts(t, a)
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
		assertFakeResult(t, late)
		if reports := a.request().GetAttempts(); len(reports) != 0 {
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

func TestExpiredRunningAttemptStopsAndReportsPartialUsage(t *testing.T) {
	sys := startLeaseSystem(t)
	harness := stallWithInheritedStdout(t)
	r := testRunner(runnerConfig(t, sys.client, "a-token", harness))
	sys.want(t, controlplane.Key{Kind: controlplane.WorkItem, ID: "1"})
	syncOnce(t, r)
	waitFor(t, harness.started)
	id := onlyReport(t, r).GetAttemptId()

	sys.reconcile(t, "a", 5*time.Minute+time.Second)
	sys.check(t, id, measures.StateExpired)
	syncOnce(t, r)
	waitForAttempts(t, r)

	report := onlyReport(t, r).GetResult()
	if report.GetOutcome() != "stopped" || report.GetUsageFinal() || report.GetUsage()["model-a"].GetInput() != 7 {
		t.Fatalf("interrupted result = %v, want stopped with partial usage", report)
	}
	if slots := r.request().GetFreeSlots(); slots["agent"] != 1 {
		t.Fatalf("slots after stop = %v, want agent:1", slots)
	}
	syncOnce(t, r)
	stored := sys.check(t, id, measures.StateSettled)
	if stored.Settlement != measures.SettlementFenced || stored.Outcome != measures.OutcomeStopped ||
		stored.UsageFinal || stored.Usage["model-a"].Input != 7 {
		t.Fatalf("late stopped result = %+v, want fenced with partial usage", stored)
	}
}
