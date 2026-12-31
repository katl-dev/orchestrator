package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/pathname"
	"github.com/katl-dev/orchestrator/runner/sandbox"
)

const probeRuntime = 2 * time.Minute

// startProbe reserves the pool with mu held. The probe itself uses no attempt
// slot and does not hold the lock while it runs.
func (r *Runner) startProbe(ctx context.Context, pool string) {
	if r.units == nil || r.cfg.Agent == nil || !pathname.ValidComponent(pool) || r.probing[pool] {
		return
	}
	config, exists := r.cfg.Agent.Pools[pool]
	if !exists {
		return
	}
	harness := r.cfg.Harnesses[config.Harness]
	probe, ok := harness.(agent.UsageProbe)
	if !ok || !harness.Capabilities().PlanUsage {
		return
	}
	r.probing[pool] = true
	r.running.Go(func() {
		reading := r.probeUsage(ctx, pool, config.Harness, probe)
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.probing, pool)
		if reading != nil {
			r.readings = append(r.readings, reading)
		}
	})
}

// probeArgv wraps the probe in the Agent profile with the adapter's declared
// sign-in and an empty read-only /work. The probe has no commit, so it runs in
// the newest environment the runner holds; with none, there is no reading and
// the controller asks again after a first attempt has been prepared.
func (r *Runner) probeArgv(ctx context.Context, dir, harness string, launch agent.Launch) ([]string, bool) {
	env, tree, err := r.newestEnvironment(ctx)
	if err != nil || tree == "" {
		return nil, false
	}
	signIns, err := r.signInBinds(harness, launch.Needs)
	if err != nil {
		return nil, false
	}
	work := filepath.Join(dir, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		return nil, false
	}
	scratch := filepath.Join(dir, "tmp")
	if err := os.Mkdir(scratch, 0o700); err != nil {
		return nil, false
	}
	var closure []string
	if root := sandbox.StoreRoot(launch.Argv[0]); root != "" {
		if closure, err = r.closure(ctx, nil, root); err != nil {
			return nil, false
		}
	}
	argv, err := sandbox.Box{
		Env:      env,
		Tools:    r.cfg.Sandbox,
		Profile:  sandbox.Agent,
		Work:     work,
		Scratch:  scratch,
		Etc:      r.layout.etcDir(),
		Harness:  closure,
		SignIns:  signIns,
		ExtraEnv: launch.Env,
	}.Argv(launch.Argv)
	return argv, err == nil
}

func (r *Runner) probeUsage(ctx context.Context, pool, harness string, probe agent.UsageProbe) *apiv1.PlanUsageReading {
	launch, err := probe.ProbeUsage()
	if err != nil || len(launch.Argv) == 0 {
		return nil
	}

	// Each invocation owns its directory. Exclusive creation avoids reusing
	// files from a unit that may still be running after a restart.
	name := fmt.Sprintf("seter-probe-%s-%d", pool, time.Now().UnixNano())
	parent := filepath.Join(r.layout.root, "probe", pool)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil
	}
	dir := filepath.Join(parent, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil
	}
	defer r.layout.cleanup(dir)
	files := reportPaths(dir)

	ctx, cancel := context.WithTimeout(ctx, probeRuntime)
	defer cancel()
	argv, ok := r.probeArgv(ctx, dir, harness, launch)
	if !ok {
		return nil
	}

	var stdin *os.File
	if launch.StdinHold > 0 {
		if err := syscall.Mkfifo(files.stdin, 0o600); err != nil {
			return nil
		}
		// Keep a writer present before the supervisor opens the read end.
		stdin, err = os.OpenFile(files.stdin, os.O_RDWR|syscall.O_NONBLOCK, 0)
		if err != nil {
			return nil
		}
		defer func() { _ = stdin.Close() }()
	} else if err := os.WriteFile(files.stdin, launch.Stdin, 0o600); err != nil {
		// A regular file provides immediate EOF even if the unit opens stdin late.
		return nil
	}

	stopped := false
	defer func() {
		// The start may have reached the supervisor even if its reply was lost.
		// Stop and release are safe to repeat for an absent unit.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if !stopped {
			_ = r.units.stop(cleanup, name)
		}
		_ = r.units.release(cleanup, name)
	}()
	if err := r.units.start(ctx, unitSpec{
		Name:    name,
		Slice:   attemptSlice,
		Dir:     dir,
		Argv:    argv,
		Needs:   launch.Needs,
		Stdin:   files.stdin,
		Stdout:  files.stream,
		Stderr:  files.log,
		Limits:  r.cfg.Limits,
		Runtime: probeRuntime,
	}); err != nil {
		return nil
	}

	var hold <-chan time.Time
	if stdin != nil {
		deadline, _ := ctx.Deadline()
		if err := stdin.SetWriteDeadline(deadline); err != nil {
			return nil
		}
		if _, err := stdin.Write(launch.Stdin); err != nil {
			return nil
		}
		timer := time.NewTimer(launch.StdinHold)
		defer timer.Stop()
		hold = timer.C
	}
	// Deliberate duplication: runCommand in units.go polls a supervised unit
	// without a stdin hold. Share the loop if target commands need that hold.
	poll := time.NewTicker(r.poll)
	defer poll.Stop()
	for {
		state, err := r.units.state(ctx, name)
		if err != nil {
			return nil
		}
		if !state.Active {
			stopped = true
			if hold != nil {
				_ = stdin.Close()
			}
			if state.Failed || state.TimedOut {
				return nil
			}
			break
		}
		select {
		case <-hold:
			_ = stdin.Close()
			hold = nil
		case <-poll.C:
		case <-ctx.Done():
			return nil
		}
	}

	output, err := os.Open(files.stream)
	if err != nil {
		return nil
	}
	defer func() { _ = output.Close() }()
	usage, err := probe.DecodeUsage(output)
	if err != nil || len(usage.Limits) == 0 {
		return nil
	}
	reading := &apiv1.PlanUsageReading{Pool: pool, ObservedAt: timestamppb.Now()}
	for _, row := range usage.Limits {
		limit := &apiv1.PlanUsageLimit{Window: string(row.Window), Scope: row.Scope, Used: row.Used}
		if !row.ResetsAt.IsZero() {
			limit.ResetsAt = timestamppb.New(row.ResetsAt)
		}
		reading.Limits = append(reading.Limits, limit)
	}
	if proto.Size(&apiv1.SyncRequest{PlanUsage: []*apiv1.PlanUsageReading{reading}}) > apitransport.MaxMessageSize {
		return nil
	}
	return reading
}
