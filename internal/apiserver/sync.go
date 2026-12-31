package apiserver

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"math"
	"slices"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/spreadread"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/target"
)

func (s service) Sync(ctx context.Context, req *apiv1.SyncRequest) (*apiv1.SyncResponse, error) {
	runner, leases, err := s.runnerLease(ctx, "Sync")
	if err != nil {
		return nil, err
	}

	report := controlplane.SyncReport{
		Build:                      req.GetBuild(),
		Labels:                     req.GetLabels(),
		BuildQueued:                req.GetBuildQueued(),
		SupportsGateBase:           req.GetSupportsGateBase(),
		SupportsStructuralSpread:   req.GetSupportsStructuralSpread(),
		SupportsScreenedWorldCalls: req.GetSupportsScreenedWorldCalls(),
		FreeSlots:                  make(map[string]int, len(req.GetFreeSlots())),
		EnvironmentError:           req.GetEnvironmentError(),
		TotalSlots:                 make(map[string]int, len(req.GetTotalSlots())),
		DiskBytes:                  req.GetDiskBytes(),
		CredentialMatches:          req.GetCredentialMatches(),
		DiskOrphans:                req.GetDiskOrphans(),
		WorkItems:                  req.GetWorkItems(),
	}
	for _, failure := range req.GetRemovalFailures() {
		report.RemovalFailures = append(report.RemovalFailures, controlplane.RemovalFailure{
			Path:      failure.GetPath(),
			Reason:    failure.GetReason(),
			Leftovers: failure.GetLeftovers(),
		})
	}
	for name, count := range req.GetFreeSlots() {
		report.FreeSlots[name] = int(count)
	}
	for name, count := range req.GetTotalSlots() {
		report.TotalSlots[name] = int(count)
	}
	for _, attempt := range req.GetAttempts() {
		decoded := controlplane.AttemptReport{
			ID:         attempt.GetAttemptId(),
			Generation: attempt.GetGeneration(),
			Result:     decodeResult(attempt.GetResult()),
		}
		for _, turn := range attempt.GetTurns() {
			if usage, valid := decodeUsage(turn.GetUsage()); valid {
				decoded.Turns = append(decoded.Turns, controlplane.TurnUsage{
					Role:  turn.GetRole(),
					Usage: usage,
					Final: turn.GetFinal(),
				})
			}
		}
		report.Attempts = append(report.Attempts, decoded)
	}
	for _, push := range req.GetPushes() {
		if decoded, ok := decodePush(push); ok {
			report.Pushes = append(report.Pushes, decoded)
		}
	}
	for _, raw := range req.GetPlanUsage() {
		if reading, ok := decodePlanUsage(raw); ok {
			report.Readings = append(report.Readings, reading)
		}
	}
	for _, record := range req.GetMachineRecords() {
		report.MachineRecords = append(report.MachineRecords, controlplane.MachineReport{
			Digest: record.GetDigest(),
			Record: record.GetRecord(),
		})
	}
	limit := apitransport.MaxMessageSize
	if req.GetPushWanted() {
		limit -= pushTokenReserve
	}
	report.AdmitGrant = func(answer controlplane.SyncAnswer, grant *controlplane.LeaseGrant) bool {
		remaining := limit - proto.Size(encodeAnswer(answer))
		answer.Granted = nil
		alone := limit - proto.Size(encodeAnswer(answer))
		encoded := encodeLease(*grant)
		reply := &apiv1.SyncResponse{Granted: []*apiv1.Lease{encoded}}
		size := proto.Size(reply)
		if size > remaining {
			if size <= alone || !grant.TrimFileTails || len(grant.Files) == 0 {
				return false
			}
			// Trim for a reply holding this lease alone, so earlier grants defer it without shortening it.
			if !apitransport.FitLeaseFiles(grant.Files, func(files map[string][]byte) bool {
				encoded.Files = files
				return proto.Size(reply) <= alone
			}, grant.WholeFiles...) {
				return false
			}
			encoded.Files = grant.Files
			size = proto.Size(reply)
			if size > remaining {
				return false
			}
		}
		return true
	}
	answer, err := leases.Sync(ctx, runner, report)
	if err != nil {
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, status.Errorf(codes.Internal, "sync runner: %v", err)
	}

	response := encodeAnswer(answer)
	if req.GetPushWanted() && s.pushTokens == nil {
		slog.Warn("runner asked for a push token but no runner App is configured", "runner", runner)
	}
	if req.GetPushWanted() && s.pushTokens != nil {
		response.PushToken = s.mintPushToken(ctx, runner)
	}
	return response, nil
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
	response := &apiv1.SyncResponse{
		Stop:                       answer.Stop,
		Acknowledged:               answer.Acknowledged,
		UsageSequence:              answer.UsageSequences,
		ReadPlanUsage:              answer.ReadPlanUsage,
		MachineRecordsAcknowledged: answer.MachineRecordsAcknowledged,
		Released:                   answer.Released,
		AcceptsTerminalEvents:      true,
	}
	for _, ack := range answer.PushAcks {
		response.PushesAcknowledged = append(response.PushesAcknowledged, &apiv1.PushAck{
			AttemptId: ack.AttemptID,
			Number:    ack.Number,
			Moved:     ack.Moved,
		})
	}
	if answer.Environment != nil {
		response.Environment = encodeEnvironment(*answer.Environment)
		response.CommandTimeoutMillis = answer.CommandTimeout.Milliseconds()
		response.ConfigCommit = answer.ConfigCommit
		response.RejectedConfigCommit = answer.RejectedConfigCommit
	}
	for _, lease := range answer.Granted {
		response.Granted = append(response.Granted, encodeLease(lease))
	}
	for _, renewal := range answer.Renewed {
		response.Renewed = append(response.Renewed, &apiv1.Renewal{
			AttemptId:      renewal.ID,
			TimeLeftMillis: renewal.TimeLeft.Milliseconds(),
		})
	}
	return response
}

// LeaseFits reports whether an assembled lease, including its target fields,
// fits in a sync response with room for the push token and the rest of the
// answer, including sync environment settings, timeout and config commits.
func LeaseFits(lease controlplane.LeaseGrant) bool {
	reply := &apiv1.SyncResponse{Granted: []*apiv1.Lease{encodeLease(lease)}}
	return proto.Size(reply) <= apitransport.MaxMessageSize-pushTokenReserve-syncAnswerReserve
}

var wireKinds = map[controlplane.LeaseKind]string{
	controlplane.KindRole:   apitransport.KindRole,
	controlplane.KindGate:   apitransport.KindGate,
	controlplane.KindRebase: apitransport.KindRebase,
	controlplane.KindSpread: apitransport.KindSpread,
}

func encodeLease(lease controlplane.LeaseGrant) *apiv1.Lease {
	kind := lease.Kind()
	slots := make(map[string]int32, len(lease.Slots))
	for name, count := range lease.Slots {
		slots[name] = int32(count)
	}
	// This is the one place that decides where an operation runs
	// (target-repository.md#how-a-command-runs). A gate and journeys.build run
	// as host units only when the configuration marks them; journeys.up and
	// journeys.clean always do; no other operation runs as a host unit, and no
	// configuration makes one. Host selects host execution only: the sandbox
	// profile of any other operation belongs to that operation.
	wire := &apiv1.Lease{
		Kind:           wireKinds[kind],
		AttemptId:      lease.ID,
		Generation:     lease.Generation,
		WorkItem:       lease.WorkItem,
		Slots:          slots,
		TimeLeftMillis: lease.TimeLeft.Milliseconds(),
		StartHead:      lease.StartHead,
		ConfigCommit:   lease.ConfigCommit,
	}
	if kind == controlplane.KindSpread {
		wire.SpreadRequest, _ = lease.Inputs.(controlplane.SpreadInputs).Encode()
		return wire
	}
	wire.Prepare, wire.Refresh = encodeCommand(lease.Prepare, false), encodeCommand(lease.Refresh, false)
	wire.CommandTimeoutMillis = lease.Timeout.Milliseconds()
	wire.Environment = encodeEnvironment(lease.Environment)
	if kind == controlplane.KindGate {
		gate := lease.Inputs.(controlplane.GateLease)
		wire.RunGate = encodeGate(gate.Gate)
		wire.GateBase = gate.Base
		return wire
	}
	wire.Role = lease.Role
	wire.Check = encodeCommand(lease.Check, false)
	wire.Flakes = lease.Flakes
	if kind == controlplane.KindRebase {
		rebase := lease.Inputs.(controlplane.RebaseInputs)
		wire.RebaseOnto = rebase.Onto
		for _, turn := range rebase.Turns {
			wire.RebaseTurns = append(wire.RebaseTurns, &apiv1.RebaseTurn{Role: turn.Role, Profile: turn.Profile})
		}
		return wire
	}
	wire.Profile, wire.Brief = lease.Profile, lease.Brief
	wire.ResumeSession, wire.ResumeBrief = lease.Resume, lease.ResumeBrief
	wire.ReviewedHead = lease.ReviewedHead
	for _, args := range lease.Fix {
		wire.Fix = append(wire.Fix, encodeCommand(args, false))
	}
	wire.Context = encodeCommand(lease.Context, false)
	wire.Focused = encodeCommand(lease.Focused, false)
	wire.RoundLimit = int32(lease.Rounds)
	for _, gate := range lease.Gates {
		wire.Gates = append(wire.Gates, encodeGate(gate))
	}
	journeys := lease.Journeys
	wire.JourneyBuild = encodeCommand(journeys.Build, journeys.BuildHost)
	wire.JourneyUp = encodeCommand(journeys.Up, true)
	wire.JourneyClean = encodeCommand(journeys.Clean, true)
	wire.JourneyTimeoutMillis = journeys.Timeout.Milliseconds()
	wire.JourneyRequires = journeys.Requires
	if setup := lease.JourneySetup; setup != nil {
		wire.JourneySetup = &apiv1.JourneySetup{Nodes: int32(setup.Nodes), Config: setup.Config}
	}
	wire.WorldHoldMillis = lease.WorldHold.Milliseconds()
	wire.Files = lease.Files
	wire.ResultContext = encodeResultContext(lease.ResultContext)
	return wire
}

func encodeResultContext(resultContext *controlplane.ResultContext) *apiv1.ResultContext {
	if resultContext == nil {
		return nil
	}
	encoded := &apiv1.ResultContext{
		RequestKind:       resultContext.RequestKind,
		MarkConfigured:    resultContext.MarkConfigured,
		Marked:            resultContext.Marked,
		HasWorkflow:       resultContext.HasWorkflow,
		LaterRound:        resultContext.LaterRound,
		EarlierFindings:   int64(resultContext.EarlierFindings),
		Elsewhere:         make([]*apiv1.ResultContext_Finding, len(resultContext.Elsewhere)),
		FollowUpKeys:      resultContext.FollowUpKeys,
		SpikeDependants:   encodeIssueNumbers(resultContext.SpikeDependants),
		SpikeFiledByLoop:  resultContext.SpikeFiledByLoop,
		RequiredSection:   resultContext.RequiredSection,
		ReleaseCandidates: encodeIssueNumbers(resultContext.ReleaseCandidates),
		ReleaseCapacity:   int64(resultContext.ReleaseCapacity),
		Refusal:           resultContext.Refusal,
	}
	for i, sites := range resultContext.Elsewhere {
		finding := &apiv1.ResultContext_Finding{Sites: make([]*apiv1.ResultContext_Finding_Site, 0, len(sites))}
		for _, site := range sites {
			finding.Sites = append(finding.Sites, &apiv1.ResultContext_Finding_Site{Path: site.Path(), Line: int64(site.Line())})
		}
		if i < len(resultContext.OpenIssues) {
			for _, number := range resultContext.OpenIssues[i] {
				finding.OpenIssues = append(finding.OpenIssues, int64(number))
			}
		}
		encoded.Elsewhere[i] = finding
	}
	if context := resultContext.Architecture; context != nil {
		encoded.Architecture = &apiv1.ResultContext_Architecture{Window: context.Window, Duplicates: context.Duplicates}
		for _, candidate := range context.Candidates {
			wire := &apiv1.ResultContext_Architecture_Candidate{
				Id:      candidate.ID,
				Measure: string(candidate.Measure),
				Sites:   candidate.Sites,
			}
			if len(candidate.WindowSites) != 0 {
				wire.WindowSites = make(map[string]*apiv1.ResultContext_Architecture_Candidate_WindowSite, len(candidate.WindowSites))
				for id, site := range candidate.WindowSites {
					wire.WindowSites[id] = &apiv1.ResultContext_Architecture_Candidate_WindowSite{
						Commit: site.Commit,
						Path:   site.Path,
						File:   site.File,
						Side:   site.Side,
					}
				}
			}
			for _, number := range slices.Sorted(maps.Keys(candidate.Matches)) {
				if candidate.Matches[number] {
					wire.Matches = append(wire.Matches, int64(number))
				}
			}
			encoded.Architecture.Candidates = append(encoded.Architecture.Candidates, wire)
		}
	}
	return encoded
}

func encodeIssueNumbers(numbers []int) []int64 {
	encoded := make([]int64, len(numbers))
	for i, number := range numbers {
		encoded[i] = int64(number)
	}
	return encoded
}

func encodeGate(gate controlplane.LeaseGate) *apiv1.Gate {
	encoded := &apiv1.Gate{
		Name:          gate.Name,
		Command:       encodeCommand(gate.Command, gate.Host),
		TimeoutMillis: gate.Timeout.Milliseconds(),
		Requires:      gate.Requires,
	}
	if gate.Timeout%time.Millisecond != 0 {
		encoded.TimeoutNanos = gate.Timeout.Nanoseconds()
	}
	if gate.Request != nil {
		encoded.Request = &apiv1.GateRequest{Select: gate.Request.Select, Max: int64(gate.Request.Max)}
	}
	return encoded
}

func encodeEnvironment(environment target.Environment) *apiv1.Environment {
	return &apiv1.Environment{
		Shell:         environment.Shell,
		Systems:       environment.Systems,
		CacheVariable: environment.CacheVariable,
		Paths:         environment.Paths,
	}
}

func encodeCommand(args []string, host bool) *apiv1.Command {
	if len(args) == 0 {
		return nil
	}
	return &apiv1.Command{Args: args, Host: host}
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
	var gate *controlplane.GateResult
	var rebase *controlplane.RebaseResult
	var spread *spreadread.Report
	var kind controlplane.LeaseKind
	if result.GetSpread() != nil && result.GetKind() != apitransport.KindSpread {
		return nil
	}
	switch result.GetKind() {
	case apitransport.KindSpread:
		kind = controlplane.KindSpread
		if result.GetGate() != nil || result.GetRebase() != nil {
			return nil
		}
		if raw := result.GetSpread(); raw != nil {
			if outcome != measures.OutcomeDone || raw.GetSize() < 0 || raw.GetSize() > math.MaxInt {
				return nil
			}
			spread = &spreadread.Report{
				ID:         raw.GetReadId(),
				Digest:     raw.GetDigest(),
				Size:       int(raw.GetSize()),
				Data:       raw.GetData(),
				Incomplete: raw.GetIncomplete(),
			}
			if !spread.Valid() {
				return nil
			}
		} else if outcome == measures.OutcomeDone {
			return nil
		}
	case apitransport.KindGate:
		if result.GetRebase() != nil {
			return nil
		}
		if raw := result.GetGate(); raw != nil {
			gate = decodeGateResult(raw)
			if gate == nil || outcome != measures.OutcomeDone || result.GetEnvironmentError() != "" {
				return nil
			}
		}
	case apitransport.KindRebase:
		if result.GetGate() != nil {
			return nil
		}
		if raw := result.GetRebase(); raw != nil {
			rebase = decodeRebaseResult(raw)
			if rebase == nil || outcome != measures.OutcomeDone || result.GetEnvironmentError() != "" {
				return nil
			}
		}
	default:
		// Role results and failures to prepare an unknown kind have no sub-result.
		if result.GetGate() != nil || result.GetRebase() != nil {
			return nil
		}
	}
	return &controlplane.AttemptResult{
		Outcome:          outcome,
		Need:             result.GetNeed(),
		Verdict:          result.GetVerdict(),
		Usage:            usage,
		UsageSequence:    sequence,
		UsageFinal:       result.GetUsageFinal(),
		Body:             body,
		EnvironmentError: result.GetEnvironmentError(),
		Kind:             kind,
		Gate:             gate,
		Rebase:           rebase,
		Spread:           spread,
		Session:          result.GetSession(),
	}
}

func decodeGateResult(raw *apiv1.GateResult) *controlplane.GateResult {
	gate := &controlplane.GateResult{Status: raw.GetStatus(), Environment: raw.GetEnvironment()}
	switch gate.Status {
	case "pass", "fail":
		if gate.Environment == "" || raw.GetError() != "" || len(raw.GetReport()) > target.MaxGateReportBytes {
			return nil
		}
		exit := 0
		if gate.Status == "fail" {
			exit = 1
		}
		report, err := target.ParseCheckReport(raw.GetReport(), exit)
		if err != nil {
			return nil
		}
		gate.Report, err = json.Marshal(report)
		if err != nil {
			return nil
		}
	case "error":
		if raw.GetError() == "" || len(raw.GetReport()) != 0 {
			return nil
		}
		gate.Error = raw.GetError()
	default:
		return nil
	}
	return gate
}

func decodeRebaseResult(raw *apiv1.RebaseResult) *controlplane.RebaseResult {
	result := &controlplane.RebaseResult{Status: raw.GetStatus()}
	if raw.GetFixerFolded() && result.Status != "pushed" {
		return nil
	}
	commit, log, report := raw.GetCommit(), raw.GetLog(), raw.GetReport()
	hasConflicts := len(raw.GetConflicts()) != 0 || raw.GetOmitted() != 0
	switch result.Status {
	case "pushed":
		if commit == "" || log != "" || report != "" || hasConflicts {
			return nil
		}
		result.Commit = commit
		result.FixerFolded = raw.GetFixerFolded()
	case "conflict":
		if commit == "" || log != "" || report != "" || !hasConflicts || raw.GetOmitted() < 0 {
			return nil
		}
		result.Commit, result.Omitted = commit, raw.GetOmitted()
		for _, conflict := range raw.GetConflicts() {
			if conflict.GetPath() == "" {
				return nil
			}
			result.Conflicts = append(result.Conflicts, controlplane.RebaseConflict{
				Path:      conflict.GetPath(),
				Text:      conflict.GetText(),
				Truncated: conflict.GetTruncated(),
			})
		}
	case "environment":
		if commit != "" || log == "" || report != "" || hasConflicts {
			return nil
		}
		result.Log = log
	case "checks":
		if commit != "" || log != "" || report == "" || hasConflicts {
			return nil
		}
		result.Report = report
	default:
		return nil
	}
	return result
}

// decodePush drops a report that cannot name a push. The runner resends it,
// so a corrected report is not delayed behind it.
func decodePush(raw *apiv1.PushReport) (controlplane.PushReport, bool) {
	kind := controlplane.PushKind(raw.GetKind())
	if raw.GetAttemptId() == "" || raw.GetNumber() < 1 || raw.GetCommit() == "" ||
		(kind != controlplane.PushPassing && kind != controlplane.PushSalvage) {
		return controlplane.PushReport{}, false
	}
	return controlplane.PushReport{
		Generation: raw.GetGeneration(),
		Push: controlplane.Push{
			AttemptID:   raw.GetAttemptId(),
			Number:      raw.GetNumber(),
			Commit:      raw.GetCommit(),
			Replaces:    raw.GetReplaces(),
			Kind:        kind,
			Environment: raw.GetEnvironment(),
		},
	}, true
}

const (
	// pushTokenTimeout caps a mint. The runner's whole call has its own
	// deadline, and the lease decisions already committed in this reply are
	// lost if it passes first, so a mint is also held to half of what is left.
	pushTokenTimeout = 10 * time.Second
	// pushTokenReserve is room in the reply for a token, which is added after
	// the grants are sized.
	pushTokenReserve = 4 << 10
	// syncAnswerReserve covers the rest of the answer, including the sync
	// environment, timeout and config commits. The lease holds its target fields.
	syncAnswerReserve = 64 << 10
)

// mintPushToken runs outside the lease lock. A failure leaves the runner with
// no token, and it asks again with its next sync.
func (s service) mintPushToken(ctx context.Context, runner string) *apiv1.PushToken {
	budget := pushTokenTimeout
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/2)
	}
	if budget <= 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	token, expires, err := s.pushTokens(ctx)
	if err != nil {
		slog.Warn("mint runner push token", "runner", runner, "error", err)
		return nil
	}
	return &apiv1.PushToken{Token: token, TimeLeftMillis: time.Until(expires).Milliseconds()}
}
