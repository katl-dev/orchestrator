package apiserver

import (
	"context"
	"encoding/json"
	"math"

	"github.com/katl-dev/orchestrator/agent"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func (s service) Sync(ctx context.Context, req *apiv1.SyncRequest) (*apiv1.SyncResponse, error) {
	caller, _ := CallerFromContext(ctx)
	if caller.RunnerName == "" {
		return nil, status.Error(codes.PermissionDenied, "Sync requires a runner token")
	}
	var leases *controlplane.Leases
	if s.leases != nil {
		leases = s.leases()
	}
	if leases == nil {
		return nil, status.Error(codes.Unavailable, "leases are not ready")
	}

	report := controlplane.SyncReport{
		Build: req.GetBuild(), Labels: req.GetLabels(), BuildQueued: req.GetBuildQueued(),
		FreeSlots: make(map[string]int, len(req.GetFreeSlots())),
	}
	for name, count := range req.GetFreeSlots() {
		report.FreeSlots[name] = int(count)
	}
	for _, attempt := range req.GetAttempts() {
		report.Attempts = append(report.Attempts, controlplane.AttemptReport{
			ID: attempt.GetAttemptId(), Generation: attempt.GetGeneration(),
			Result: decodeResult(attempt.GetResult()),
		})
	}
	for _, raw := range req.GetPlanUsage() {
		if reading, ok := decodePlanUsage(raw); ok {
			report.Readings = append(report.Readings, reading)
		}
	}
	remaining := apitransport.MaxMessageSize
	firstGrant := true
	report.AdmitGrant = func(answer controlplane.SyncAnswer, grant controlplane.LeaseGrant) bool {
		if firstGrant {
			remaining -= proto.Size(encodeAnswer(answer))
			firstGrant = false
		}
		size := proto.Size(&apiv1.SyncResponse{Granted: []*apiv1.Lease{encodeLease(grant)}})
		if size > remaining {
			return false
		}
		remaining -= size
		return true
	}
	answer, err := leases.Sync(ctx, caller.RunnerName, report)
	if err != nil {
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, status.Errorf(codes.Internal, "sync runner: %v", err)
	}

	return encodeAnswer(answer), nil
}

func decodePlanUsage(raw *apiv1.PlanUsageReading) (controlplane.PlanUsageReading, bool) {
	observed := raw.GetObservedAt()
	if observed.CheckValid() != nil || len(raw.GetLimits()) == 0 {
		return controlplane.PlanUsageReading{}, false
	}
	reading := controlplane.PlanUsageReading{Pool: raw.GetPool(), ObservedAt: observed.AsTime()}
	for _, limit := range raw.GetLimits() {
		window := agent.Window(limit.GetWindow())
		switch window {
		case agent.WindowSession, agent.WindowWeekly, agent.WindowOther:
		default:
			return controlplane.PlanUsageReading{}, false
		}
		used := limit.GetUsed()
		if used < 0 || used > 100 || math.IsNaN(used) {
			return controlplane.PlanUsageReading{}, false
		}
		row := agent.LimitRow{Window: window, Scope: limit.GetScope(), Used: used}
		if reset := limit.GetResetsAt(); reset != nil {
			if reset.CheckValid() != nil {
				return controlplane.PlanUsageReading{}, false
			}
			row.ResetsAt = reset.AsTime()
		}
		reading.Usage.Limits = append(reading.Usage.Limits, row)
	}
	return reading, true
}

func encodeAnswer(answer controlplane.SyncAnswer) *apiv1.SyncResponse {
	response := &apiv1.SyncResponse{Stop: answer.Stop, Acknowledged: answer.Acknowledged, UsageSequence: answer.UsageSequences, ReadPlanUsage: answer.ReadPlanUsage}
	for _, lease := range answer.Granted {
		response.Granted = append(response.Granted, encodeLease(lease))
	}
	for _, renewal := range answer.Renewed {
		response.Renewed = append(response.Renewed, &apiv1.Renewal{
			AttemptId: renewal.ID, TimeLeftMillis: renewal.TimeLeft.Milliseconds(),
		})
	}
	return response
}

func encodeLease(lease controlplane.LeaseGrant) *apiv1.Lease {
	slots := make(map[string]int32, len(lease.Slots))
	for name, count := range lease.Slots {
		slots[name] = int32(count)
	}
	fix := make([]*apiv1.Command, 0, len(lease.Fix))
	for _, args := range lease.Fix {
		fix = append(fix, encodeCommand(args))
	}
	return &apiv1.Lease{
		AttemptId: lease.ID, Generation: lease.Generation, WorkItem: lease.WorkItem,
		Role: lease.Role, Profile: lease.Profile, Brief: lease.Brief, Slots: slots,
		TimeLeftMillis: lease.TimeLeft.Milliseconds(), StartHead: lease.StartHead,
		Prepare: encodeCommand(lease.Prepare), Refresh: encodeCommand(lease.Refresh), Fix: fix,
		Context: encodeCommand(lease.Context), Focused: encodeCommand(lease.Focused), Check: encodeCommand(lease.Check),
		CommandTimeoutMillis: lease.Timeout.Milliseconds(), Flakes: lease.Flakes,
		Environment: &apiv1.Environment{
			Shell: lease.Environment.Shell, Systems: lease.Environment.Systems,
			CacheVariable: lease.Environment.CacheVariable, Paths: lease.Environment.Paths,
		},
		ConfigCommit: lease.ConfigCommit, RoundLimit: int32(lease.Rounds),
	}
}

func encodeCommand(args []string) *apiv1.Command {
	if len(args) == 0 {
		return nil
	}
	return &apiv1.Command{Args: args}
}

func decodeResult(result *apiv1.AttemptResult) *controlplane.AttemptResult {
	if result == nil {
		return nil
	}
	outcome, body := measures.Outcome(result.GetOutcome()), result.GetBody()
	sequence := result.GetUsageSequence()
	if !outcome.Valid() || (len(body) != 0 && !json.Valid(body)) ||
		sequence < 0 || (result.GetUsageFinal() && sequence == 0) {
		// Treat this entry as a heartbeat. The runner can report a corrected
		// result without delaying the rest of the batch.
		return nil
	}
	usage, valid := apitransport.DecodeTokens(result.GetUsage())
	if !valid {
		return nil
	}
	return &controlplane.AttemptResult{
		Outcome: outcome, Need: result.GetNeed(), Verdict: result.GetVerdict(),
		Usage: usage, UsageSequence: sequence, UsageFinal: result.GetUsageFinal(), Body: body,
	}
}
