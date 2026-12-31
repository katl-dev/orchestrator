package apiserver_test

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/internal/apiserver"
)

func TestSyncPlanUsageRoundTrip(t *testing.T) {
	// Reject partial admission of a malformed reading and a hook failure
	// that prevents a valid reading or the answer from being delivered.
	store := testSyncStore(t)
	readings := make(chan controlplane.PlanUsageReading, 8)
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{
		ReadingsDue: func(runner string, labels []string) []string {
			if runner == "runner" && slices.Equal(labels, []string{"harness"}) {
				return []string{"due"}
			}
			return nil
		},
		RecordReading: func(_ context.Context, pool string, at time.Time, usage agent.PlanUsage) error {
			readings <- controlplane.PlanUsageReading{Pool: pool, ObservedAt: at, Usage: usage}
			if pool == "hook-error" {
				return errors.New("reject reading")
			}
			return nil
		},
	})
	server, err := apiserver.NewServer("operator-token", map[string]string{"runner": "runner-token"},
		func() (*controlplane.Store, error) { return store, nil }, func() *controlplane.Leases { return leases })
	if err != nil {
		t.Fatal(err)
	}
	client := testClient(t, server)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer runner-token")

	observed := timestamppb.Now()
	reset := timestamppb.New(observed.AsTime().Add(time.Hour))
	valid := &apiv1.PlanUsageLimit{Window: "weekly", Scope: "family", Used: 30, ResetsAt: reset}
	req := &apiv1.SyncRequest{
		Labels: []string{"harness"},
		PlanUsage: []*apiv1.PlanUsageReading{
			{Pool: "hook-error", ObservedAt: observed, Limits: []*apiv1.PlanUsageLimit{valid}},
			{Pool: "missing-time", Limits: []*apiv1.PlanUsageLimit{valid}},
			{Pool: "valid", ObservedAt: observed, Limits: []*apiv1.PlanUsageLimit{valid, {Window: "session"}}},
		},
	}
	for _, bad := range []*apiv1.PlanUsageLimit{
		{Window: "weekly", Used: 101},
		{Window: "weekly", Used: math.NaN()},
		{Window: "unknown"},
	} {
		req.PlanUsage = append(req.PlanUsage, &apiv1.PlanUsageReading{
			Pool:       "bad-row",
			ObservedAt: observed,
			Limits:     []*apiv1.PlanUsageLimit{valid, bad},
		})
	}
	reply, err := client.Sync(ctx, req)
	if err != nil || !slices.Equal(reply.GetReadPlanUsage(), []string{"due"}) {
		t.Fatalf("Sync = %v, %v, want probe request for due", reply, err)
	}
	if len(readings) != 2 {
		t.Fatalf("%d readings reached the hook, want 2", len(readings))
	}
	if first := <-readings; first.Pool != "hook-error" {
		t.Fatalf("first reading pool = %q", first.Pool)
	}
	got := <-readings
	want := []agent.LimitRow{
		{Window: agent.WindowWeekly, Scope: "family", Used: 30, ResetsAt: reset.AsTime()},
		{Window: agent.WindowSession},
	}
	if got.Pool != "valid" || !got.ObservedAt.Equal(observed.AsTime()) || !slices.Equal(got.Usage.Limits, want) {
		t.Fatalf("decoded reading = %+v, want valid at %s with limits %+v", got, observed.AsTime(), want)
	}
}
