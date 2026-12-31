package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

const maxEventData = 256 << 10

func (r *Runner) attemptHarness(lease *apiv1.Lease) (agent.Profile, agent.Harness, string, error) {
	profile, err := agent.ParseProfile(lease.GetProfile())
	if err != nil {
		return profile, nil, "", err
	}
	if r.cfg.Agent == nil {
		return profile, nil, "", errors.New("agent configuration is missing")
	}
	harness := r.cfg.Harnesses[profile.Harness]
	model := r.cfg.Agent.Models[profile.ModelAlias()]
	if harness == nil || model == "" {
		return profile, nil, "", fmt.Errorf("profile %q has no local harness or model", lease.GetProfile())
	}
	return profile, harness, model, nil
}

// startAttempt launches the prepared attempt in a sandbox with mu held.
func (r *Runner) startAttempt(ctx context.Context, a *attempt) error {
	lease, p := a.turnLease(), a.prepared
	id, item := lease.GetAttemptId(), lease.GetWorkItem()
	fixer := p.rebaseTurn != nil && p.rebaseTurn.role == fixerRole
	failLaunch := func(cause apitransport.TerminalCause) error {
		if fixer {
			if ctx.Err() != nil {
				return nil
			}
			return r.finishPrepare(a, p.rebaseTurn.pushWithoutFix())
		}
		return r.finishAttemptWithCause(a, measures.OutcomeFailed, cause)
	}

	files := r.layout.reports(item, id)
	var turn *deliveryTurn
	if a.delivery != nil || p.rebaseTurn != nil {
		turn = &deliveryTurn{eventsBase: a.eventsTotal, resume: p.resume, usageBase: a.latestTurnUsage()}
		files.stream = turn.streamPath(files.stream)
	}
	scratch := r.layout.scratchDir(item, id)
	out := r.layout.outDir(item, id)
	defer func() {
		if a.phase != started {
			r.removeServices(id)
			r.running.Go(func() { r.layout.cleanup(scratch) })
		}
	}()
	cache, mirror, cacheVariable := r.layout.cacheDir(item), r.layout.mirror(), lease.GetEnvironment().GetCacheVariable()
	var records string
	dirs := []string{out, scratch}
	if usesWorld(p.role) {
		cache, mirror, cacheVariable = "", "", ""
		w, err := r.callerWorld(ctx, id)
		if err != nil && !errors.Is(err, errNoCallerWorld) {
			slog.Warn("find world records", "attempt", id, "err", err)
			return failLaunch(apitransport.CauseUnavailable)
		}
		records = r.worldCallDir(w, item, id)
		dirs = append(dirs, records)
	} else {
		dirs = append(dirs, cache)
		if p.role.AllowsWorlds() {
			records = r.layout.worldReportsDir(item, id)
			dirs = append(dirs, records)
		}
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return failLaunch(apitransport.CauseUnavailable)
		}
	}
	if a.phase == waiting && a.readRepair == nil {
		inputs := make(map[string][]byte, len(lease.GetFiles())+len(p.inputs))
		maps.Copy(inputs, lease.GetFiles())
		maps.Copy(inputs, p.inputs)
		for name, data := range inputs {
			err := publishOutputFile(out, name, func(w io.Writer) error {
				_, err := w.Write(data)
				return err
			})
			if err != nil {
				slog.Warn("write lease file", "attempt", id, "file", name, "err", err)
				return failLaunch(apitransport.CauseUnavailable)
			}
		}
	}
	// Preparing a waiting attempt again replaces stdin with the same launch input.
	if err := os.WriteFile(files.stdin, p.launch.Stdin, 0o600); err != nil {
		return failLaunch(apitransport.CauseUnavailable)
	}
	signIns, err := r.signInBinds(p.harnessName, p.launch.Needs)
	if err != nil {
		return failLaunch(apitransport.CauseUnavailable)
	}
	signIn := a.signIn
	signIn.declared = true
	signIn.harness, signIn.needs, signIn.binds = p.harness, p.launch.Needs, signIns
	err = signIn.read()
	// A fixer that could not read its sign-in has not used it. Keep the
	// previous declaration to screen the rebase produced before this launch.
	if err == nil || !fixer {
		a.signIn = signIn
	}
	if err != nil {
		return failLaunch(apitransport.CauseUnavailable)
	}
	if records != "" {
		if err := r.saveWorldRecords(ctx, id, records); err != nil {
			return fmt.Errorf("save world records mount: %w", err)
		}
	}
	services, err := r.startServices(ctx, lease, p.role)
	if err != nil {
		slog.Warn("start attempt services", "attempt", id, "err", err)
		return failLaunch(apitransport.CauseUnavailable)
	}
	box := sandbox.Box{
		Env:            p.env,
		Tools:          r.cfg.Sandbox,
		Profile:        sandbox.Agent,
		Work:           p.worktree,
		WorkWrite:      p.role.Access == agent.Write,
		Cache:          cache,
		Scratch:        scratch,
		Etc:            r.layout.etcDir(),
		Mirror:         mirror,
		Launch:         p.launchDir,
		Out:            out,
		Services:       services,
		Harness:        p.harnessClosure,
		SignIns:        signIns,
		ExtraEnv:       p.launch.Env,
		CacheVariable:  cacheVariable,
		RunnerBin:      r.executable,
		RunnerCommands: []string{sandboxlayout.TrackerCommand},
	}
	if records != "" {
		box.RunnerCommands = append(box.RunnerCommands, sandboxlayout.WorldCommand)
		box.WorldRecords = records
	}
	if p.role.AllowsRequests() {
		box.Requests = r.layout.requestsDir(lease)
		if err := os.MkdirAll(box.Requests, 0o700); err != nil {
			return failLaunch(apitransport.CauseUnavailable)
		}
		box.RequestClient = r.executable
		box.ExtraEnv = append(slices.Clone(box.ExtraEnv), sandboxlayout.RequestWaitEnv+"="+p.harness.Capabilities().RequestWait().String())
	}
	argv, err := box.Argv(p.launch.Argv)
	if err != nil {
		return failLaunch(apitransport.CauseExecution)
	}
	if ctx.Err() != nil {
		return nil
	}
	// Once this row is durable, only adoption can recover it. A failed
	// or interrupted start cannot leave a row eligible for a second start.
	if err := r.saveSignInPaths(a); err != nil {
		return err
	}
	// A repair reuses the attempt ID after the previous turn event is durable.
	if err := r.clearLaunchFailure(id); err != nil {
		return fmt.Errorf("clear launch failure: %w", err)
	}
	if err := r.recordStartedTurn(a, turn); err != nil {
		r.removeServices(id)
		return err
	}
	r.reserve(a, 1)
	limits := p.role.Limits
	runtime := limits.TurnRuntime
	launchTimeout := hostManagerTimeout
	if runtime > 0 {
		launchTimeout = min(launchTimeout, runtime)
		runtime += limits.RequestRuntime
	}
	// The unit can run before the manager replies. Charge that wait to this
	// turn and let the watcher take over by the time its runtime is spent.
	call, cancel := context.WithTimeout(ctx, launchTimeout)
	clock := newTurnClock(limits)
	// The sandbox clears the environment, so nothing passes through the unit.
	startErr := r.units.start(call, unitSpec{
		Name:    unitPrefix + id,
		Slice:   attemptSlice,
		Dir:     p.launchDir,
		Argv:    argv,
		Stdin:   files.stdin,
		Stdout:  files.stream,
		Stderr:  files.log,
		Limits:  r.cfg.Limits,
		Runtime: runtime,
		Needs:   p.launch.Needs,
	})
	cancel()
	// Even when start returns an error, the manager may have received the
	// request. The watcher resolves the outcome from the unit and its files.
	a.clock = clock
	a.launchFailed = startErr != nil
	var saveErr error
	// Runner shutdown is not evidence of a harness failure. The launch
	// deadline can still expire while the runner is live.
	if a.launchFailed && ctx.Err() == nil {
		saveErr = r.saveLaunchFailure(id)
	}
	r.watch(ctx, a, p.harness, p.model, false)
	if saveErr != nil {
		return fmt.Errorf("save launch failure: %w", saveErr)
	}
	return nil
}

// signInBinds maps the sign-in paths an adapter declares to the harness's
// directory under the runner's root, which it creates when missing.
func (r *Runner) signInBinds(harness string, needs agent.SandboxNeeds) ([]sandbox.Bind, error) {
	binds, err := sandbox.CredentialBinds(needs, r.layout.signIns(harness))
	if err != nil {
		return nil, err
	}
	for _, bind := range binds {
		if err := os.MkdirAll(bind.Host, 0o700); err != nil {
			return nil, err
		}
	}
	return binds, nil
}

func (r *Runner) finishAttempt(a *attempt, outcome measures.Outcome) error {
	cause := apitransport.CauseUnavailable
	if outcome == measures.OutcomeStopped {
		cause = apitransport.CauseLease
	}
	return r.finishAttemptWithCause(a, outcome, cause)
}

func (r *Runner) finishAttemptWithCause(a *attempt, outcome measures.Outcome, cause apitransport.TerminalCause) error {
	result := &apiv1.AttemptResult{Outcome: string(outcome), UsageSequence: 1}
	if a.delivery != nil && a.delivery.result != nil {
		result = deliveryResult(a.delivery.result, outcome, "")
	} else if a.readRepair != nil {
		result = deliveryResult(a.readRepair.result, outcome, "")
	}
	return r.endWithCause(a, result, cause)
}

// endAttempt records the result under the attempt's existing durable identity.
func (r *Runner) endAttempt(a *attempt, result *apiv1.AttemptResult) error {
	result, _ = r.screenEndedResult(a, result)
	return r.saveEndedAttempt(a, result)
}

func (r *Runner) endWithCause(a *attempt, result *apiv1.AttemptResult, cause apitransport.TerminalCause) error {
	result, _ = r.screenEndedResult(a, result)
	return r.saveEndedReport(a, result, apitransport.TerminalReport{Cause: cause})
}

func (r *Runner) screenEndedResult(a *attempt, result *apiv1.AttemptResult) (*apiv1.AttemptResult, bool) {
	if a.adoptedDelivery {
		result = deliveryResult(result, measures.OutcomeStopped, "")
		result.UsageFinal = false
	}
	result, valid := r.screenResult(a, result)
	if valid && a.adoptedDelivery {
		dropEnvironmentRequest(result)
	}
	return result, valid
}

func (r *Runner) refuseResult(a *attempt, result *apiv1.AttemptResult, invalid *roles.Invalid) error {
	result, valid := r.screenEndedResult(a, deliveryResult(result, measures.OutcomeFailed, ""))
	if !valid {
		return r.refuseWithheldResult(a, result)
	}
	report := apitransport.TerminalReport{Cause: apitransport.CauseRefusal}
	for _, problem := range invalid.Problems {
		report.Problems = append(report.Problems, apitransport.ValidationProblem{Path: problem.Path, Message: problem.Message})
	}
	return r.saveEndedReport(a, result, report)
}

func (r *Runner) refuseWithheldResult(a *attempt, result *apiv1.AttemptResult) error {
	return r.saveEndedReport(a, result, apitransport.TerminalReport{
		Cause:         apitransport.CauseRefusal,
		EventOmission: apitransport.EventOmission{Redacted: apitransport.RedactedCredential},
	})
}

func (r *Runner) saveEndedAttempt(a *attempt, result *apiv1.AttemptResult) error {
	var cause apitransport.TerminalCause
	switch {
	case a.stopRequested:
		cause = apitransport.CauseLease
	case result.GetEnvironmentError() != "":
		cause = apitransport.CauseEnvironment
	case result.GetNeed() == measures.NeedRoundLimit:
		cause = apitransport.CauseLimit
	case result.GetOutcome() == string(measures.OutcomeFailed):
		cause = apitransport.CauseUnavailable
	}
	return r.saveEndedReport(a, result, apitransport.TerminalReport{Cause: cause})
}

func (r *Runner) saveEndedReport(a *attempt, result *apiv1.AttemptResult, report apitransport.TerminalReport) error {
	if a.lease.GetRole() == "journey-runner" && a.reportable() {
		if err := r.stageWorldCalls(a); err != nil {
			slog.Warn("stage world call record", "attempt", a.lease.GetAttemptId(), "err", err)
		}
	}
	updated := *a
	updated.phase, updated.result = ended, result
	if report.Cause != "" && a.lease.GetKind() == apitransport.KindRole {
		if a.replayingEvents {
			return errors.New("terminal report before event replay finished")
		}
		// The final event and ended row commit together. Adoption replays
		// the durable sequence without repeating validation or its report.
		tx, err := r.db.Begin()
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if err := r.runnerEvent(tx, &updated, apitransport.EventTerminal, report); err != nil {
			return err
		}
		updated.eventsTotal = updated.eventSequence
		if err := writeAttempt(tx, &updated); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	} else if err := r.saveAttempt(&updated); err != nil {
		return err
	}
	a.phase, a.result = updated.phase, updated.result
	a.pending, a.eventsTotal, a.eventSequence = updated.pending, updated.eventsTotal, updated.eventSequence
	r.cleanEndedArtifacts(a)
	return nil
}

func (r *Runner) adopt(ctx context.Context) error {
	if r.units == nil {
		return nil
	}
	if err := sweepHostUnits(ctx, r.units, &r.layout); err != nil {
		return err
	}
	if err := r.adoptWorlds(ctx); err != nil {
		return err
	}
	for _, prefix := range []string{fetchPrefix, checkPrefix} {
		if err := sweepCommandUnits(ctx, r.units, prefix); err != nil {
			return err
		}
	}
	r.layout.removeAbandonedChecks(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	names, err := r.units.list(ctx, unitPrefix)
	if err != nil {
		return err
	}
	for _, name := range names {
		id, isTurn := strings.CutPrefix(name, unitPrefix)
		a := r.attempts[id]
		if isTurn && a != nil && a.phase == started {
			continue
		}
		// The loaded unit name identifies units left by an interrupted sweep.
		if err := r.units.stop(ctx, name); err != nil {
			return err
		}
		if err := r.units.release(ctx, name); err != nil {
			return err
		}
		if isTurn && a == nil {
			r.removeServices(id)
		}
	}

	for _, a := range r.attempts {
		lease := a.turnLease()
		services := ""
		var limits roles.Limits
		if a.phase == started {
			role, err := r.loadRole(lease.GetRole())
			if err != nil {
				return err
			}
			limits = role.Limits
			if role.Access == agent.Write && a.turn == nil {
				a.turn = &deliveryTurn{}
			}
			if role.AllowsRequests() {
				if err := os.MkdirAll(r.layout.requestsDir(lease), 0o700); err != nil {
					return err
				}
			}
			services, err = r.startServices(ctx, lease, role)
			if err != nil {
				return err
			}
		}
		if services == "" {
			release := r.removeServices(lease.GetAttemptId())
			if a.phase == waiting {
				a.serviceRelease = release
			}
		}
		replay := (a.phase == ended || a.waitingAfterTurn()) && a.eventsAcked < a.eventsTotal
		if replay {
			stored, err := r.storedRunnerEvents(a.lease.GetAttemptId(), a.eventsAcked)
			if err != nil {
				return err
			}
			a.eventSequence = a.eventsAcked
			if len(stored) > 0 && stored[0].GetSequence() == a.eventsAcked+1 &&
				int64(len(stored)) == a.eventsTotal-a.eventsAcked && stored[len(stored)-1].GetSequence() == a.eventsTotal {
				for _, event := range stored {
					a.appendEvent(event)
				}
				if a.phase == ended {
					continue
				}
				// The stream is fully replayed. Restore sign-in screening
				// for any preparation that continues this attempt.
				replay = false
			}
		}
		if a.phase != started && !replay && a.rebaseTurn == nil && a.readRepair == nil {
			continue
		}
		profile, harness, model, err := r.attemptHarness(lease)
		if err != nil {
			if a.readRepair != nil && !replay {
				// Preparation reports the failure using the parked answer.
				continue
			}
			return err
		}
		r.restoreSignIn(a, profile, harness)
		if a.phase != started && !replay {
			continue
		}
		if !replay {
			r.reserve(a, 1)
			if a.stopRequested {
				if err := r.units.stop(ctx, unitPrefix+lease.GetAttemptId()); err != nil {
					return err
				}
			}
			a.clock = newTurnClock(limits)
		}
		a.replayingEvents = true
		r.watch(ctx, a, harness, model, replay)
	}
	return nil
}

// pauseTurn grants a hold on the caller's current turn, if it has request time.
func (r *Runner) pauseTurn(attemptID string) *turnHold {
	r.mu.Lock()
	a := r.attempts[attemptID]
	var clock *turnClock
	if a != nil {
		clock = a.clock
	}
	r.mu.Unlock()
	if clock == nil {
		return nil
	}
	return clock.pause()
}

// watch starts with mu held. Decoding and file polling run outside it.
func (r *Runner) watch(ctx context.Context, a *attempt, harness agent.Harness, model string, replay bool) {
	latest, turn, clock := a.latestTurnUsage(), a.turn, a.clock
	a.eventSequence = 0
	if turn != nil {
		a.eventSequence = turn.eventsBase
	}
	var endClock func() turnTiming
	if clock != nil {
		enforce, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		name := unitPrefix + a.lease.GetAttemptId()
		r.running.Go(func() {
			defer close(done)
			r.enforceTurn(enforce, name, clock)
		})
		endClock = func() turnTiming {
			clock.end()
			cancel()
			<-done
			return clock.timing()
		}
	}
	r.running.Go(func() {
		if err := r.decodeAttempt(ctx, a, harness, model, latest, turn, replay, endClock); err != nil && ctx.Err() == nil {
			select {
			case r.failures <- fmt.Errorf("watch attempt %s: %w", a.lease.GetAttemptId(), err):
			default:
			}
		}
	})
}

// Deliberate duplication: Attempt.runTurn in agent/standalone/process.go also
// stops a turn at its runtime limit. The runner accounts for request pauses
// and stops an adoptable systemd unit. Share the clock if standalone turns
// gain request pauses and need the same budget accounting.
func (r *Runner) enforceTurn(ctx context.Context, name string, clock *turnClock) {
	select {
	case <-ctx.Done():
		return
	case <-clock.expired:
	}
	_ = retryObservation(ctx, func() error {
		call, cancel := context.WithTimeout(ctx, hostManagerTimeout)
		state, err := r.units.state(call, name)
		cancel()
		if err != nil || !state.Active || ctx.Err() != nil {
			return err
		}
		clock.markLimitReached()
		// After an uncertain stop, observe the unit before repeating it.
		call, cancel = context.WithTimeout(ctx, hostManagerTimeout)
		defer cancel()
		return r.units.stop(call, name)
	})
}

func (r *Runner) decodeAttempt(ctx context.Context, a *attempt, harness agent.Harness, model string, latest *apiv1.UsageSnapshot, turn *deliveryTurn, replay bool, endClock func() turnTiming) error {
	closedRequests := false
	if endClock != nil {
		defer func() {
			if !closedRequests {
				endClock()
				_ = r.closeRequests(a)
			}
		}()
	}
	id := a.lease.GetAttemptId()
	files := r.layout.reports(a.lease.GetWorkItem(), id)
	var base int64
	var resume *agent.Session
	if turn != nil {
		base, resume = turn.eventsBase, turn.resume
		files.stream = turn.streamPath(files.stream)
	}
	r.mu.Lock()
	adopted, roleName := a.replayingEvents, a.turnLease().GetRole()
	r.mu.Unlock()
	var stored []*apiv1.AttemptEvent
	if adopted {
		var err error
		stored, err = r.storedRunnerEvents(id, base)
		if err != nil {
			return err
		}
	}
	// A crash after the turn event was written can leave the attempt started.
	// In that case the durable event already closes this turn.
	var recordedTiming turnEvent
	recordedTurn := slices.IndexFunc(stored, func(event *apiv1.AttemptEvent) bool {
		if event.Kind != apitransport.EventTurn {
			return false
		}
		// Older reports have only LimitReached. The observation survives
		// loss of the original clock on adoption.
		_ = json.Unmarshal(event.Data, &recordedTiming)
		return true
	})
	r.mu.Lock()
	stored = a.replayRunnerEvents(stored)
	err := r.finishEventReplay(a, stored)
	r.mu.Unlock()
	if err != nil {
		return err
	}
	follow := &followReader{ctx: ctx, units: r.units, name: unitPrefix + id, path: files.stream, poll: r.poll, stopped: replay}
	defer func() {
		if follow.file != nil {
			_ = follow.file.Close()
		}
	}()

	usage := agent.NewUsageReport(harness.Capabilities(), model)
	prices := r.cfg.Agent.Prices
	previous, valid := apitransport.DecodeTokens(latest.GetUsage())
	if !valid {
		return errors.New("persisted usage has negative token counts")
	}
	lastCost := agent.Cost(prices, previous)
	result := &apiv1.AttemptResult{Outcome: string(measures.OutcomeFailed)}
	var end agent.EndReason
	var session *agent.Session
	var writeErr error
	var observedEvent bool
	var resultWithheld bool
	decodeErr := harness.Decode(resume, follow, func(event agent.Event) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := json.Marshal(event)
		if err != nil {
			return err
		}
		observedEvent = true
		usage.Add(event)
		switch event.Kind {
		case agent.EventResult:
			result.Body = bytes.Clone(event.Result)
			resultWithheld = false
		case agent.EventEnd:
			end, session = event.End, event.Resume
		}

		r.mu.Lock()
		defer r.mu.Unlock()
		if r.attempts[id] != a {
			return nil
		}
		sequence := a.eventSequence + 1
		switch {
		case len(stored) > 0 && stored[0].GetSequence() == sequence:
			held := stored[0]
			if held.GetKind() != string(event.Kind) {
				writeErr = fmt.Errorf("withheld event kind differs at sequence %d", sequence)
				return writeErr
			}
			stored = stored[1:]
			a.appendEvent(held)
			switch event.Kind {
			case agent.EventResult:
				resultWithheld = true
			case agent.EventEnd:
				session = nil
			}
		default:
			var withheld bool
			if sequence > a.eventsAcked {
				data, withheld, writeErr = r.eventData(a, string(event.Kind), data, "")
				if writeErr != nil {
					return writeErr
				}
			}
			decoded := &apiv1.AttemptEvent{Sequence: sequence, Kind: string(event.Kind), Data: data}
			if withheld {
				// Keep only the omission marker at the original sequence.
				// Replay uses that marker even after credentials rotate.
				if writeErr = r.persistRunnerEvent(r.db, a, decoded); writeErr != nil {
					return writeErr
				}
				if event.Kind == agent.EventResult {
					resultWithheld = true
				}
			} else {
				a.appendEvent(decoded)
			}
		}
		stored = a.replayRunnerEvents(stored)
		if writeErr = r.finishEventReplay(a, stored); writeErr != nil {
			return writeErr
		}
		if !replay && event.Kind == agent.EventUsage {
			total := usage
			if turn != nil {
				total = turn.totalUsage(usage)
			}
			cost := agent.Cost(prices, total.Tokens)
			if cost-lastCost >= r.cfg.UsageStep {
				lastCost = cost
				writeErr = r.saveRunningUsage(a, total)
				return writeErr
			}
		}
		return nil
	})
	if ctx.Err() != nil {
		return nil
	}
	if writeErr != nil {
		return writeErr
	}
	if follow.err != nil {
		return follow.err
	}
	// Some adapters return after an end event. Keep the slot until the unit
	// actually exits and the stderr file has reached its final length.
	if _, err := io.Copy(io.Discard, follow); err != nil {
		return err
	}
	r.mu.Lock()
	stored = a.replayRunnerEvents(stored)
	err = r.finishEventReplay(a, stored)
	sequence, totalEvents, acked := a.eventSequence, a.eventsTotal, a.eventsAcked
	r.mu.Unlock()
	if err != nil {
		return err
	}
	if len(stored) != 0 || sequence < max(acked, totalEvents) {
		return fmt.Errorf("event replay has a gap after %d", sequence)
	}
	if replay {
		if sequence != totalEvents {
			return fmt.Errorf("replayed %d events, expected %d", sequence, totalEvents)
		}
		return nil
	}
	// A fix turn reuses the unit name. Wait for the enforcer to finish before
	// releasing the unit or making the next turn eligible to start.
	timing := endClock()
	closedRequests = true
	if err := r.closeRequests(a); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return nil
	}
	if err := r.closeDevelopmentWorld(ctx, a.lease.GetAttemptId()); err != nil && !errors.Is(err, errNoDevelopmentWorld) {
		var stop *commandStopError
		if errors.As(err, &stop) {
			return err
		}
		slog.Warn("close development world", "attempt", id, "err", err)
	}
	// Wait for the release before publishing the result. The remover reports
	// cleanup failures separately from the attempt's outcome.
	if release := r.removeServices(id); release != nil {
		for range release {
		}
	}
	if roleName == "journey-runner" && decodeErr == nil && end == agent.EndDone && !follow.failed && !resultWithheld {
		r.disposeJourneyWorld(ctx, a, result.GetBody())
	}
	// The unit has exited and released its scratch. Record the result even
	// when the remover has to retry the release.
	r.layout.cleanup(r.layout.scratchDir(a.lease.GetWorkItem(), id))
	logSize, err := fileSize(files.log)
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil {
		return nil
	}
	if r.attempts[id] == a {
		// Use a withheld body only for local validation. The durable marker
		// still applies after the credential that triggered it rotates.
		a.resultWithheld = resultWithheld
		defer func() { a.resultWithheld = false }()
		cause := apitransport.CauseUnavailable
		if end == agent.EndFailed || follow.failed || (a.launchFailed && !observedEvent) {
			cause = apitransport.CauseExecution
		}
		switch end {
		case agent.EndDone:
			if cause != apitransport.CauseExecution && decodeErr == nil && agent.HasResult(result.GetBody()) {
				cause = ""
				result.Outcome = string(measures.OutcomeDone)
			}
		case agent.EndLimit:
			cause = apitransport.CauseLimit
			result.Outcome = string(measures.OutcomeStopped)
		case agent.EndTimeout:
			cause = apitransport.CauseTimeout
			result.Outcome = string(measures.OutcomeStopped)
		}
		if decodeErr == nil && (a.rebaseTurn == nil || !follow.failed) {
			switch end {
			case agent.EndDone, agent.EndFailed, agent.EndLimit, agent.EndTimeout, agent.EndUnavailable:
				result.UsageFinal = len(usage.Tokens) != 0
			}
		}
		limitReached := follow.timedOut || timing.limitReached || recordedTiming.LimitReached
		if recordedTiming.Cause != "" {
			cause = recordedTiming.Cause
			switch cause {
			case apitransport.CauseLease, apitransport.CauseTimeout, apitransport.CauseLimit:
				result.Outcome = string(measures.OutcomeStopped)
			default:
				result.Outcome = string(measures.OutcomeFailed)
			}
		}
		slog.Info("turn ended", "attempt", id, "role", roleName,
			"runtime", timing.runtime, "request_time", timing.requestTime, "limit_reached", limitReached)
		if a.stopRequested || limitReached {
			cause = apitransport.CauseTimeout
			if a.stopRequested {
				cause = apitransport.CauseLease
			}
			result.Outcome = string(measures.OutcomeStopped)
			result.UsageFinal = false
		}
		if recordedTurn < 0 {
			if err := r.runnerEvent(r.db, a, apitransport.EventTurn, turnEvent{
				RuntimeMillis: timing.runtime.Milliseconds(),
				RequestMillis: timing.requestTime.Milliseconds(),
				LimitReached:  limitReached,
				Cause:         cause,
			}); err != nil {
				return err
			}
		}
		a.eventsTotal, a.logTotal = a.eventSequence, logSize
		total := usage
		if turn != nil {
			total = turn.totalUsage(usage)
		}
		var err error
		if a.rebaseTurn != nil {
			err = r.rebaseTurnEnded(a, result, session, total)
		} else {
			result.Usage = encodeTokens(total.Tokens)
			result.UsageSequence = max(a.usageLatest.GetSequence(), a.usageHeld) + 1
			role, loadErr := r.loadRole(roleName)
			switch {
			case loadErr != nil:
				slog.Warn("could not load the result template", "attempt", id)
				if cause != "" {
					err = r.endWithCause(a, result, cause)
				} else {
					err = r.endAttempt(a, deliveryResult(result, measures.OutcomeFailed, ""))
				}
			case role.Access == agent.ReadOnly:
				err = r.readTurnEnded(a, result, session, total, cause)
			default:
				err = r.deliveryTurnEnded(ctx, a, result, session, total, cause)
			}
		}
		if err != nil {
			return err
		}
	}
	// Persist the outcome before discarding the manager's timeout status.
	if ctx.Err() == nil {
		if err := r.units.release(ctx, unitPrefix+id); err != nil {
			return err
		}
	}
	r.reserve(a, -1)
	return r.startWaiting(ctx)
}

func encodeUsage(usage *agent.UsageReport, sequence int64) *apiv1.UsageSnapshot {
	loads := make(map[string]*apiv1.TokensByModel, len(usage.Loads))
	for kind, byModel := range usage.Loads {
		loads[string(kind)] = &apiv1.TokensByModel{Tokens: encodeTokens(byModel)}
	}
	return &apiv1.UsageSnapshot{
		Sequence:            sequence,
		Usage:               encodeTokens(usage.Tokens),
		Compactions:         int32(usage.Compactions),
		CompactionsObserved: usage.CompactionsObserved,
		Loads:               loads,
		LoadsObserved:       usage.LoadsObserved,
	}
}

func encodeTokens(byModel map[string]agent.Tokens) map[string]*apiv1.Tokens {
	tokens := make(map[string]*apiv1.Tokens, len(byModel))
	for model, t := range byModel {
		tokens[model] = &apiv1.Tokens{
			Input:              t.Input,
			Output:             t.Output,
			CacheRead:          t.CacheRead,
			CacheWriteShort:    t.CacheWriteShort,
			CacheWriteLong:     t.CacheWriteLong,
			CacheWriteUnstated: t.CacheWriteUnstated,
		}
	}
	return tokens
}

type followReader struct {
	ctx                       context.Context
	units                     units
	name, path                string
	poll                      time.Duration
	file                      *os.File
	err                       error
	stopped, timedOut, failed bool
}

func (r *followReader) Read(p []byte) (int, error) {
	for r.ctx.Err() == nil {
		if r.file == nil {
			f, err := os.Open(r.path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				r.err = err
				return 0, err
			}
			r.file = f
		}
		if r.file != nil {
			n, err := r.file.Read(p)
			if err != nil && !errors.Is(err, io.EOF) {
				r.err = err
			}
			if n != 0 || !errors.Is(err, io.EOF) {
				return n, err
			}
		}
		if r.stopped {
			return 0, io.EOF
		}
		state, err := r.units.state(r.ctx, r.name)
		if err != nil {
			r.err = err
			return 0, err
		}
		if !state.Active {
			// The unit may have written more bytes after the preceding EOF.
			r.stopped, r.timedOut, r.failed = true, state.TimedOut, state.Failed || state.ExitStatus != 0
			continue
		}
		select {
		case <-r.ctx.Done():
		case <-time.After(r.poll):
		}
	}
	return 0, r.ctx.Err()
}

func fileSize(path string) (int64, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}
