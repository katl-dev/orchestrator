package runner

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const probeRuntime = 2 * time.Minute

// startProbe reserves the pool with mu held. The probe itself uses no attempt
// slot and does not hold the lock while it runs.
func (r *Runner) startProbe(ctx context.Context, pool string) {
	if r.units == nil || r.cfg.Agent == nil || !pathComponent(pool) || r.probing[pool] {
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
		reading := r.probeUsage(ctx, pool, probe)
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.probing, pool)
		if reading != nil {
			r.readings = append(r.readings, reading)
		}
	})
}

func (r *Runner) probeUsage(ctx context.Context, pool string, probe agent.UsageProbe) *apiv1.PlanUsageReading {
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
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			slog.Warn("remove plan usage probe directory", "pool", pool, "path", dir, "error", err)
		}
	}()
	files := reportPaths(dir)

	ctx, cancel := context.WithTimeout(ctx, probeRuntime)
	defer cancel()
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
		Name: name, Slice: attemptSlice, Dir: dir, Argv: launch.Argv, Env: launch.Env, Needs: launch.Needs,
		Stdin: files.stdin, Stdout: files.stream, Stderr: files.log,
		Limits: r.cfg.Limits, Runtime: probeRuntime,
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
