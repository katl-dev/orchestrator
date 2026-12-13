package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/runner/sandbox"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type probeTestClient struct {
	apiv1.APIClient
	sync func(*apiv1.SyncRequest) (*apiv1.SyncResponse, error)
}

func (c *probeTestClient) Ping(context.Context, *apiv1.PingRequest, ...grpc.CallOption) (*apiv1.PingResponse, error) {
	return &apiv1.PingResponse{RunnerName: "a"}, nil
}

func (c *probeTestClient) Sync(_ context.Context, req *apiv1.SyncRequest, _ ...grpc.CallOption) (*apiv1.SyncResponse, error) {
	return c.sync(req)
}

func TestRunnerProbeReadingSurvivesFailedSync(t *testing.T) {
	// The fake yields no reading on early EOF. Also reject probes occupying
	// slots, duplicate or unsupported units, and retiring readings on failure.
	reset := time.Now().UTC().Add(time.Hour)
	fakeHarness := buildHarness(t)
	harness := fakeHarness.WithPlanUsage(agent.PlanUsage{Limits: []agent.LimitRow{
		{Window: agent.WindowWeekly, Scope: "family", Used: 42, ResetsAt: reset},
		{Window: agent.WindowSession, Used: 0},
	}})
	client := &probeTestClient{}
	cfg := runnerConfig(t, client, "token", harness)
	cfg.Harnesses["unsupported"] = fakeHarness
	cfg.Agent.Pools = map[string]agent.Pool{
		"pool":        {Harness: "test"},
		"unsupported": {Harness: "unsupported"},
	}
	r := testRunner(t, cfg)
	seedEnvironment(t, r, "tree")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	before := time.Now()
	client.sync = func(req *apiv1.SyncRequest) (*apiv1.SyncResponse, error) {
		if len(req.GetPlanUsage()) != 0 {
			t.Fatal("unexpected initial reading")
		}
		return &apiv1.SyncResponse{ReadPlanUsage: []string{"pool", "pool", "unsupported", "unknown"}}, nil
	}
	if err := r.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if free := requestOnce(t, r).GetFreeSlots()["agent"]; free != 1 {
		t.Fatalf("probe left %d free agent slots, want 1", free)
	}
	waitForAttempts(t, r)
	verify := func(req *apiv1.SyncRequest) {
		t.Helper()
		readings := req.GetPlanUsage()
		if len(readings) != 1 {
			t.Fatalf("readings = %v, want one", readings)
		}
		got := readings[0]
		observed := got.GetObservedAt().AsTime()
		if got.GetPool() != "pool" || observed.Before(before) || observed.After(time.Now()) || len(got.GetLimits()) != 2 {
			t.Fatalf("unexpected reading %v", got)
		}
		weekly, session := got.GetLimits()[0], got.GetLimits()[1]
		if weekly.GetWindow() != "weekly" || weekly.GetScope() != "family" || weekly.GetUsed() != 42 ||
			!weekly.GetResetsAt().AsTime().Equal(reset) || session.GetWindow() != "session" ||
			session.GetUsed() != 0 || session.GetResetsAt() != nil {
			t.Fatalf("unexpected reading limits %v", got.GetLimits())
		}
	}
	client.sync = func(req *apiv1.SyncRequest) (*apiv1.SyncResponse, error) {
		verify(req)
		return nil, status.Error(codes.Unavailable, "retry")
	}
	if err := r.sync(ctx); status.Code(err) != codes.Unavailable {
		t.Fatalf("failed sync = %v, want unavailable", err)
	}
	client.sync = func(req *apiv1.SyncRequest) (*apiv1.SyncResponse, error) {
		verify(req)
		return &apiv1.SyncResponse{}, nil
	}
	if err := r.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if got := requestOnce(t, r).GetPlanUsage(); len(got) != 0 {
		t.Fatalf("resent acknowledged readings: %v", got)
	}
	u := r.units.(*processUnits)
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.starts) != 1 || len(u.processes) != 0 {
		t.Fatalf("probe units started %v, still loaded %v", u.starts, u.processes)
	}
	for name, count := range u.starts {
		if count != 1 {
			t.Fatalf("unit %s started %d times", name, count)
		}
	}
}

// seedEnvironment stores a realised shell the way a previous Prepare would.
func seedEnvironment(t *testing.T, r *Runner, tree string) sandbox.Env {
	t.Helper()
	id, path, closure := shellFixture(t)
	if err := os.MkdirAll(r.layout.envTemp(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(id, r.layout.envProfile(tree)); err != nil {
		t.Fatal(err)
	}
	env := sandbox.Env{ID: id, Vars: map[string]string{"PATH": path, "SHELL_VAR": "from the shell", "TREE": tree}, Closure: closure}
	if err := r.storeEnvironment(t.Context(), tree, "default", env); err != nil {
		t.Fatal(err)
	}
	return env
}

func probeRunner(t *testing.T) (*Runner, *probeTestClient) {
	t.Helper()
	harness := buildHarness(t).WithPlanUsage(agent.PlanUsage{Limits: []agent.LimitRow{{Window: agent.WindowSession, Used: 7}}}).
		WithProbeSandbox([]string{"PROBE_VAR=probe"}, agent.SandboxNeeds{CredentialPaths: []string{"/home/agent/.fake/auth.json"}})
	client := &probeTestClient{}
	cfg := runnerConfig(t, client, "token", harness)
	cfg.Agent.Pools = map[string]agent.Pool{"pool": {Harness: "test"}}
	return testRunner(t, cfg), client
}

func TestProbeRunsInTheSandboxWithOnlyItsDeclaredSignIn(t *testing.T) {
	// The probe holds the adapter's sign-in and variables and nothing of the
	// runner's: not its environment, and not other harnesses' sign-ins.
	t.Setenv("HOST_CANARY", "from the runner")
	r, client := probeRunner(t)
	seedEnvironment(t, r, "tree")
	var readings []*apiv1.PlanUsageReading
	// Only the first sync asks for a probe, so none starts while the test reads the units.
	asked := false
	client.sync = func(req *apiv1.SyncRequest) (*apiv1.SyncResponse, error) {
		readings = append(readings, req.GetPlanUsage()...)
		if asked {
			return &apiv1.SyncResponse{}, nil
		}
		asked = true
		return &apiv1.SyncResponse{ReadPlanUsage: []string{"pool"}}, nil
	}
	ctx := t.Context()
	if err := r.sync(ctx); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, r)
	if err := r.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if len(readings) == 0 || readings[0].GetPool() != "pool" || readings[0].GetLimits()[0].GetUsed() != 7 {
		t.Fatalf("readings = %v, want the probe's reading through the sandbox", readings)
	}

	u := r.units.(*processUnits)
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.specs) != 1 {
		t.Fatalf("started units %v, want one", u.specs)
	}
	for _, spec := range u.specs {
		argv := spec.Argv
		if len(spec.Env) != 0 || !slices.Contains(argv, "--clearenv") {
			t.Fatalf("unit passes environment %q or is not sandboxed: %q", spec.Env, argv)
		}
		vars := setenvPairs(t, argv)
		if vars["PROBE_VAR"] != "probe" || vars["HOME"] != "/home/agent" || vars["SHELL_VAR"] != "from the shell" || vars["HOST_CANARY"] != "" {
			t.Errorf("sandbox variables = %v", vars)
		}
		if slices.Contains(argv, "from the runner") {
			t.Errorf("the runner's environment reached the sandbox: %q", argv)
		}
		var signIns [][2]string
		for i, arg := range argv {
			if arg == "--bind" && strings.HasPrefix(argv[i+1], filepath.Join(r.layout.root, "signin")) {
				signIns = append(signIns, [2]string{argv[i+1], argv[i+2]})
			}
		}
		if want := [][2]string{{filepath.Join(r.layout.signIns("test"), ".fake"), "/home/agent/.fake"}}; !slices.Equal(signIns, want) {
			t.Errorf("sign-in binds = %v, want %v", signIns, want)
		}
		work := slices.Index(argv, "/work")
		if work < 2 || argv[work-2] != "--ro-bind" || strings.HasPrefix(argv[work-1], r.layout.worktree("")) {
			t.Errorf("/work is not an empty read-only folder in %q", argv)
		}
		if slices.Contains(argv, "/cache") || slices.Contains(argv, "/launch") || slices.Contains(argv, "/out") {
			t.Errorf("the probe mounts a folder of an attempt: %q", argv)
		}
	}
}

func TestProbeWaitsForAnEnvironment(t *testing.T) {
	// With no environment to run in, the runner reports no reading and starts nothing.
	r, client := probeRunner(t)
	asked := false
	client.sync = func(req *apiv1.SyncRequest) (*apiv1.SyncResponse, error) {
		if len(req.GetPlanUsage()) != 0 {
			t.Fatalf("unexpected reading %v", req.GetPlanUsage())
		}
		if asked {
			return &apiv1.SyncResponse{}, nil
		}
		asked = true
		return &apiv1.SyncResponse{ReadPlanUsage: []string{"pool"}}, nil
	}
	if err := r.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, r)
	if err := r.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if starts := r.units.(*processUnits).starts; len(starts) != 0 {
		t.Fatalf("units started without an environment: %v", starts)
	}
}

func TestNewestEnvironmentSkipsProfilesThatNoLongerResolve(t *testing.T) {
	r, _ := probeRunner(t)
	seedEnvironment(t, r, "old")
	seedEnvironment(t, r, "new")
	for _, want := range []string{"new", "old"} {
		got, tree, err := r.newestEnvironment(t.Context())
		if err != nil || tree != want || got.Vars["TREE"] != want {
			t.Fatalf("newest environment = %v for %q, %v; want tree %s", got, tree, err, want)
		}
		if err := os.Remove(r.layout.envProfile(want)); err != nil {
			t.Fatal(err)
		}
	}
	if _, tree, err := r.newestEnvironment(t.Context()); tree != "" || err != nil {
		t.Fatalf("with no profile left, got tree=%q err=%v", tree, err)
	}
}

func TestNewestEnvironmentIsTheOneStoredLast(t *testing.T) {
	// Storing a tree again moves it ahead of trees stored since.
	r, _ := probeRunner(t)
	old := seedEnvironment(t, r, "old")
	seedEnvironment(t, r, "new")
	if err := r.storeEnvironment(t.Context(), "old", "default", old); err != nil {
		t.Fatal(err)
	}
	got, tree, err := r.newestEnvironment(t.Context())
	if err != nil || tree != "old" || got.Vars["TREE"] != "old" {
		t.Fatalf("newest environment = %v for %q, %v; want the re-stored tree", got, tree, err)
	}
}
