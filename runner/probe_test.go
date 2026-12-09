package runner

import (
	"context"
	"testing"
	"time"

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
	if free := r.request().GetFreeSlots()["agent"]; free != 1 {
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
	if got := r.request().GetPlanUsage(); len(got) != 0 {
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
