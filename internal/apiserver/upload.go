package apiserver

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/pathname"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s service) Upload(ctx context.Context, req *apiv1.UploadRequest) (*apiv1.UploadResponse, error) {
	caller, _ := CallerFromContext(ctx)
	if caller.RunnerName == "" {
		return nil, status.Error(codes.PermissionDenied, "Upload requires a runner token")
	}
	var leases *controlplane.Leases
	if s.leases != nil {
		leases = s.leases()
	}
	if leases == nil {
		return nil, status.Error(codes.Unavailable, "leases are not ready")
	}
	id, generation := req.GetAttemptId(), req.GetGeneration()
	if id == "" || generation < 1 {
		return nil, status.Error(codes.InvalidArgument, "upload requires an attempt and generation")
	}

	response := &apiv1.UploadResponse{}
	var err error
	switch body := req.GetBody().(type) {
	case *apiv1.UploadRequest_Events:
		var events []controlplane.AttemptEvent
		for _, event := range body.Events.GetEvents() {
			kind := agent.EventKind(event.GetKind())
			switch kind {
			case agent.EventSession, agent.EventUsage, agent.EventLoad, agent.EventCompaction, agent.EventResult, agent.EventEnd,
				apitransport.EventRequest, apitransport.EventTurn, apitransport.EventTerminal:
			default:
				return nil, status.Error(codes.InvalidArgument, "unknown attempt event kind")
			}
			if event.GetSequence() < 1 || !json.Valid(event.GetData()) {
				return nil, status.Error(codes.InvalidArgument, "event requires a positive sequence and JSON data")
			}
			if kind == apitransport.EventTerminal {
				var report apitransport.TerminalReport
				if err := json.Unmarshal(event.GetData(), &report); err != nil || !report.Cause.Valid() {
					return nil, status.Error(codes.InvalidArgument, "terminal event requires a known cause")
				}
			}
			events = append(events, controlplane.AttemptEvent{Sequence: event.GetSequence(), Kind: kind, Data: event.GetData()})
		}
		response.EventsEnd, err = leases.RecordEvents(ctx, caller.RunnerName, id, generation, events)
	case *apiv1.UploadRequest_Log:
		if body.Log == nil || body.Log.GetOffset() < 0 {
			return nil, status.Error(codes.InvalidArgument, "log requires a nonnegative offset")
		}
		response.LogEnd, err = leases.RecordLog(ctx, caller.RunnerName, id, generation, body.Log.GetOffset(), body.Log.GetData())
	case *apiv1.UploadRequest_WorldCall:
		chunk := body.WorldCall
		if chunk.GetNumber() < 1 || chunk.GetSize() < 1 || chunk.GetOffset() < 0 {
			return nil, status.Error(codes.InvalidArgument, "world call requires a positive number and size and a nonnegative offset")
		}
		response.WorldCallEnd, err = leases.RecordWorldCall(ctx, caller.RunnerName, id, generation,
			chunk.GetNumber(), chunk.GetSize(), chunk.GetOffset(), chunk.GetData())
	case *apiv1.UploadRequest_Usage:
		snapshot, valid := decodeUsage(body.Usage)
		if !valid {
			return nil, status.Error(codes.InvalidArgument, "usage requires a positive sequence and nonnegative counts")
		}
		response.UsageSequence, err = leases.RecordUsage(ctx, caller.RunnerName, id, generation, snapshot)
	case *apiv1.UploadRequest_RoundFiles:
		files := body.RoundFiles.GetFiles()
		if body.RoundFiles.GetRound() < 1 || len(files) == 0 {
			return nil, status.Error(codes.InvalidArgument, "round files require a positive round and at least one file")
		}
		for name := range files {
			if !pathname.ValidComponent(name) {
				return nil, status.Error(codes.InvalidArgument, "round file names must be a single path component")
			}
		}
		response.RoundFilesEnd, err = leases.RecordRoundFiles(ctx, caller.RunnerName, id, generation, body.RoundFiles.GetRound(), files)
	case *apiv1.UploadRequest_CommandResult:
		result := body.CommandResult
		if result.GetName() == "" || result.GetMachineDigest() == "" {
			return nil, status.Error(codes.InvalidArgument, "command result requires a name and machine digest")
		}
		switch result.GetOutcome() {
		case apitransport.CommandPassed, apitransport.CommandFailed, apitransport.CommandTimedOut:
		default:
			return nil, status.Error(codes.InvalidArgument, "unknown command result outcome")
		}
		response.CommandResultsEnd, err = leases.RecordCommandResult(ctx, caller.RunnerName, id, generation, controlplane.CommandResult{
			Number: result.GetNumber(), Name: result.GetName(), Outcome: result.GetOutcome(),
			ExitStatus: result.GetExitStatus(), MachineDigest: result.GetMachineDigest(), Host: result.GetHost(),
		})
	case *apiv1.UploadRequest_Result:
		result := decodeResult(body.Result)
		if result == nil {
			return nil, status.Error(codes.InvalidArgument, "result is not valid")
		}
		err = leases.RecordResult(ctx, caller.RunnerName, id, generation, *result)
	default:
		return nil, status.Error(codes.InvalidArgument, "upload body is required")
	}

	switch {
	case err == nil:
		return response, nil
	case errors.Is(err, controlplane.ErrUnknownAttempt):
		return nil, status.Error(codes.NotFound, err.Error())
	case errors.Is(err, controlplane.ErrNotHolder):
		return nil, status.Error(codes.PermissionDenied, err.Error())
	case errors.Is(err, controlplane.ErrUploadGap), errors.Is(err, controlplane.ErrResultPushPending):
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	case ctx.Err() != nil:
		return nil, status.FromContextError(ctx.Err()).Err()
	default:
		return nil, status.Errorf(codes.Internal, "record upload: %v", err)
	}
}

func decodeUsage(snapshot *apiv1.UsageSnapshot) (controlplane.UsageSnapshot, bool) {
	usage, valid := apitransport.DecodeTokens(snapshot.GetUsage())
	if !valid || snapshot.GetSequence() < 1 || snapshot.GetCompactions() < 0 {
		return controlplane.UsageSnapshot{}, false
	}
	loads := make(map[agent.LoadKind]map[string]agent.Tokens, len(snapshot.GetLoads()))
	for kind, byModel := range snapshot.GetLoads() {
		tokens, valid := apitransport.DecodeTokens(byModel.GetTokens())
		if !valid {
			return controlplane.UsageSnapshot{}, false
		}
		loads[agent.LoadKind(kind)] = tokens
	}
	return controlplane.UsageSnapshot{
		Sequence: snapshot.GetSequence(), Usage: usage,
		Compactions: int(snapshot.GetCompactions()), CompactionsObserved: snapshot.GetCompactionsObserved(),
		Loads: loads, LoadsObserved: snapshot.GetLoadsObserved(),
	}, true
}
