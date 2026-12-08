package runner

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/measures"
)

func (r *Runner) runAttempt(ctx, attemptCtx context.Context, a *attempt) {
	defer r.running.Done()
	result := r.execute(attemptCtx, a.lease)

	r.mu.Lock()
	defer r.mu.Unlock()
	if attemptCtx.Err() != nil {
		result.Outcome = string(measures.OutcomeStopped)
	}
	a.cancel()
	a.cancel = nil
	a.result = result
	for slot, count := range a.lease.GetSlots() {
		r.held[slot] -= int(count)
	}
	r.startWaiting(ctx)
}

func (r *Runner) execute(ctx context.Context, lease *apiv1.Lease) *apiv1.AttemptResult {
	result := &apiv1.AttemptResult{Outcome: string(measures.OutcomeFailed), UsageSequence: 1}
	profile, err := agent.ParseProfile(lease.GetProfile())
	if err != nil || r.cfg.Agent == nil {
		return result
	}
	harness := r.cfg.Harnesses[profile.Harness]
	modelID := r.cfg.Agent.Models[profile.ModelAlias()]
	if harness == nil || modelID == "" || !pathComponent(profile.Harness) || !pathComponent(lease.GetRole()) {
		return result
	}

	dir := filepath.Join(r.cfg.Root, "roles", profile.Harness, lease.GetRole())
	// Attempts of the same role reuse the launch directory.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return result
	}
	launch, err := harness.Prepare(agent.Spec{
		Profile: profile, ModelID: modelID, Brief: lease.GetBrief(), LaunchDir: dir,
		Access: agent.ReadOnly, ResultSchema: []byte(`{"type":"object"}`),
	})
	if err != nil || len(launch.Argv) == 0 {
		return result
	}

	// The adapter supplies the launch environment. A non-nil empty slice
	// also prevents os/exec from inheriting the runner's credentials.
	cmd := exec.CommandContext(ctx, launch.Argv[0], launch.Argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append([]string{}, launch.Env...)
	cmd.Stdin = bytes.NewReader(launch.Stdin)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return result
	}
	if err := cmd.Start(); err != nil {
		return result
	}

	var end agent.EndReason
	usage := agent.NewUsageReport(harness.Capabilities(), modelID)
	err = harness.Decode(nil, stdout, func(event agent.Event) error {
		usage.Add(event)
		switch event.Kind {
		case agent.EventResult:
			result.Body = bytes.Clone(event.Result)
		case agent.EventEnd:
			end = event.End
		}
		return nil
	})
	if err != nil {
		_ = cmd.Process.Kill()
	} else {
		// Wait closes the pipe, so finish reading before reaping the child.
		_, err = io.Copy(io.Discard, stdout)
	}
	_ = cmd.Wait()

	result.Usage = make(map[string]*apiv1.Tokens, len(usage.Tokens))
	for model, tokens := range usage.Tokens {
		result.Usage[model] = &apiv1.Tokens{
			Input: tokens.Input, Output: tokens.Output, CacheRead: tokens.CacheRead,
			CacheWriteShort: tokens.CacheWriteShort, CacheWriteLong: tokens.CacheWriteLong,
			CacheWriteUnstated: tokens.CacheWriteUnstated,
		}
	}
	if err == nil {
		switch end {
		case agent.EndDone:
			result.Outcome = string(measures.OutcomeDone)
		case agent.EndLimit, agent.EndTimeout:
			result.Outcome = string(measures.OutcomeStopped)
		}
	}
	return result
}

func pathComponent(name string) bool {
	return filepath.IsLocal(name) && filepath.Base(name) == name && name != "."
}
