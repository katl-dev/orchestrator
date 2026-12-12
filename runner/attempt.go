package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/runner/sandbox"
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
	lease, p := a.lease, a.prepared
	id, item := lease.GetAttemptId(), lease.GetWorkItem()

	files := r.layout.reports(item, id)
	scratch := r.layout.scratchDir(item, id)
	out := r.layout.outDir(item, id)
	// A scratch folder left by an interrupted start of this attempt holds
	// nothing the unit may see.
	if err := removeScratch(scratch); err != nil {
		return r.finishAttempt(a, measures.OutcomeFailed)
	}
	defer func() {
		if a.phase != started {
			_ = removeScratch(scratch)
			r.removeServices(id)
		}
	}()
	for _, dir := range []string{out, scratch, r.layout.cacheDir(item)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return r.finishAttempt(a, measures.OutcomeFailed)
		}
	}
	// Preparing a waiting attempt again replaces stdin with the same launch input.
	if err := os.WriteFile(files.stdin, p.launch.Stdin, 0o600); err != nil {
		return r.finishAttempt(a, measures.OutcomeFailed)
	}
	signIns, err := r.signInBinds(p.harnessName, p.launch.Needs)
	if err != nil {
		return r.finishAttempt(a, measures.OutcomeFailed)
	}
	services, err := r.startServices(ctx, lease, p.role)
	if err != nil {
		slog.Warn("start attempt services", "attempt", id, "err", err)
		return r.finishAttempt(a, measures.OutcomeFailed)
	}
	box := sandbox.Box{
		Env: p.env, Tools: r.cfg.Sandbox, Profile: sandbox.Agent,
		Work: p.worktree, WorkWrite: p.role.Access == agent.Write,
		Cache: r.layout.cacheDir(item), Scratch: scratch, Etc: r.layout.etcDir(),
		Mirror: r.layout.mirror(), Launch: p.launchDir, Out: out, Services: services,
		Harness: p.harnessClosure, SignIns: signIns,
		ExtraEnv: p.launch.Env, CacheVariable: lease.GetEnvironment().GetCacheVariable(),
	}
	argv, err := box.Argv(p.launch.Argv)
	if err != nil {
		return r.finishAttempt(a, measures.OutcomeFailed)
	}
	if ctx.Err() != nil {
		return nil
	}
	// Once this row is durable, only adoption can recover it. A failed
	// or interrupted start cannot leave a row eligible for a second start.
	a.phase = started
	if err := r.saveAttempt(a); err != nil {
		r.removeServices(id)
		return err
	}
	r.reserve(a, 1)
	// The sandbox clears the environment, so nothing passes through the unit.
	_ = r.units.start(ctx, unitSpec{
		Name: unitPrefix + id, Slice: attemptSlice, Dir: p.launchDir, Argv: argv,
		Stdin: files.stdin, Stdout: files.stream, Stderr: files.log,
		Limits: r.cfg.Limits, Runtime: r.runtimeLimit, Needs: p.launch.Needs,
	})
	// Even when start returns an error, the manager may have received the
	// request. The watcher resolves the outcome from the unit and its files.
	r.watch(ctx, a, p.harness, p.model, false)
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
	return r.endAttempt(a, &apiv1.AttemptResult{Outcome: string(outcome), UsageSequence: 1})
}

// endAttempt records the result of an attempt that ends before its unit starts.
func (r *Runner) endAttempt(a *attempt, result *apiv1.AttemptResult) error {
	a.phase = ended
	a.result = result
	return r.saveAttempt(a)
}

func (r *Runner) adopt(ctx context.Context) error {
	if r.units == nil {
		return nil
	}
	if err := sweepHostUnits(ctx, r.units); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	names, err := r.units.list(ctx, unitPrefix)
	if err != nil {
		return err
	}
	for _, name := range names {
		id := name[len(unitPrefix):]
		a := r.attempts[id]
		if a != nil && a.phase == started {
			continue
		}
		// The loaded unit name identifies units left by an interrupted sweep.
		if err := r.units.stop(ctx, name); err != nil {
			return err
		}
		if err := r.units.release(ctx, name); err != nil {
			return err
		}
		if a == nil {
			r.removeServices(id)
		}
	}

	for _, a := range r.attempts {
		services := ""
		if a.phase == started && len(r.cfg.Services) != 0 {
			role, err := roles.Load(a.lease.GetRole())
			if err != nil {
				return err
			}
			services, err = r.startServices(ctx, a.lease, role)
			if err != nil {
				return err
			}
		}
		if services == "" {
			r.removeServices(a.lease.GetAttemptId())
		}
		replay := a.phase == ended && a.eventsAcked < a.eventsTotal
		if a.phase != started && !replay {
			continue
		}
		_, harness, model, err := r.attemptHarness(a.lease)
		if err != nil {
			return err
		}
		if !replay {
			r.reserve(a, 1)
			if a.stopRequested {
				if err := r.units.stop(ctx, unitPrefix+a.lease.GetAttemptId()); err != nil {
					return err
				}
			}
		}
		r.watch(ctx, a, harness, model, replay)
	}
	return nil
}

// watch starts with mu held. Decoding and file polling run outside it.
func (r *Runner) watch(ctx context.Context, a *attempt, harness agent.Harness, model string, replay bool) {
	latest := a.usageLatest
	r.running.Go(func() {
		if err := r.decodeAttempt(ctx, a, harness, model, latest, replay); err != nil && ctx.Err() == nil {
			select {
			case r.failures <- fmt.Errorf("watch attempt %s: %w", a.lease.GetAttemptId(), err):
			default:
			}
		}
	})
}

func (r *Runner) decodeAttempt(ctx context.Context, a *attempt, harness agent.Harness, model string, latest *apiv1.UsageSnapshot, replay bool) error {
	id := a.lease.GetAttemptId()
	files := r.layout.reports(a.lease.GetWorkItem(), id)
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
	var sequence int64
	var writeErr error
	decodeErr := harness.Decode(nil, follow, func(event agent.Event) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := json.Marshal(event)
		if err != nil {
			return err
		}
		if len(data) > maxEventData {
			data = fmt.Appendf(nil, `{"Kind":%q,"Truncated":true}`, event.Kind)
		}
		sequence++
		usage.Add(event)
		switch event.Kind {
		case agent.EventResult:
			result.Body = bytes.Clone(event.Result)
		case agent.EventEnd:
			end = event.End
		}

		r.mu.Lock()
		defer r.mu.Unlock()
		if r.attempts[id] != a {
			return nil
		}
		if sequence > a.eventsAcked {
			a.pending = append(a.pending, &apiv1.AttemptEvent{Sequence: sequence, Kind: string(event.Kind), Data: data})
		}
		if !replay && event.Kind == agent.EventUsage {
			cost := agent.Cost(prices, usage.Tokens)
			if cost-lastCost >= r.cfg.UsageStep {
				lastCost = cost
				a.usageLatest = encodeUsage(usage, max(a.usageLatest.GetSequence(), a.usageHeld)+1)
				writeErr = r.saveAttempt(a)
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
	if replay {
		if sequence != a.eventsTotal {
			return fmt.Errorf("replayed %d events, expected %d", sequence, a.eventsTotal)
		}
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}
	r.removeServices(id)
	// The unit has exited, so its scratch folder is no one's. A leftover must
	// not keep the result from being recorded; the disk reconcile owns it.
	if err := removeScratch(r.layout.scratchDir(a.lease.GetWorkItem(), id)); err != nil {
		slog.Warn("remove attempt scratch", "attempt", id, "err", err)
	}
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
		result.Usage = encodeTokens(usage.Tokens)
		result.UsageSequence = max(a.usageLatest.GetSequence(), a.usageHeld) + 1
		if decodeErr == nil {
			switch end {
			case agent.EndDone:
				result.Outcome = string(measures.OutcomeDone)
			case agent.EndLimit, agent.EndTimeout:
				result.Outcome = string(measures.OutcomeStopped)
			}
			switch end {
			case agent.EndDone, agent.EndFailed, agent.EndLimit, agent.EndTimeout:
				result.UsageFinal = len(usage.Tokens) != 0
			}
		}
		if a.stopRequested || follow.timedOut {
			result.Outcome = string(measures.OutcomeStopped)
			result.UsageFinal = false
		}
		a.phase, a.result = ended, result
		a.eventsTotal, a.logTotal = sequence, logSize
		if err := r.saveAttempt(a); err != nil {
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
		Sequence: sequence, Usage: encodeTokens(usage.Tokens),
		Compactions: int32(usage.Compactions), CompactionsObserved: usage.CompactionsObserved,
		Loads: loads, LoadsObserved: usage.LoadsObserved,
	}
}

func encodeTokens(byModel map[string]agent.Tokens) map[string]*apiv1.Tokens {
	tokens := make(map[string]*apiv1.Tokens, len(byModel))
	for model, t := range byModel {
		tokens[model] = &apiv1.Tokens{
			Input: t.Input, Output: t.Output, CacheRead: t.CacheRead,
			CacheWriteShort: t.CacheWriteShort, CacheWriteLong: t.CacheWriteLong,
			CacheWriteUnstated: t.CacheWriteUnstated,
		}
	}
	return tokens
}

type followReader struct {
	ctx               context.Context
	units             units
	name, path        string
	poll              time.Duration
	file              *os.File
	err               error
	stopped, timedOut bool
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
			r.stopped, r.timedOut = true, state.TimedOut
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
