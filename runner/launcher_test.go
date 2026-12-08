package runner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/measures"
)

// Launch is available only to tests until runner mounts enforce attempt access.
func (r *Runner) executeTestAttempt(ctx context.Context, lease *apiv1.Lease) *apiv1.AttemptResult {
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
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, launch.Argv[0], launch.Argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Dir = dir
	cmd.Env = append([]string{}, launch.Env...)
	cmd.Stdin = bytes.NewReader(launch.Stdin)
	cmd.WaitDelay = time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return result
	}
	cmd.Cancel = func() error {
		// Deliberate duplication: kindling/internal/proc also kills the
		// child group on cancel. Share it if a production runner needs
		// process-group supervision outside systemd.
		// Setpgid isolates the attempt from the runner. Close the local read
		// end too so decoding can finish even if an inherited writer remains.
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = stdout.Close()
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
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
		cancel()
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
		switch end {
		case agent.EndDone, agent.EndFailed, agent.EndLimit, agent.EndTimeout:
			result.UsageFinal = len(usage.Tokens) != 0
		}
	}
	return result
}

func pathComponent(name string) bool {
	return filepath.IsLocal(name) && filepath.Base(name) == name && name != "."
}

type stalledHarness struct {
	agent.Harness
	argv    []string
	started chan struct{}
}

func (h *stalledHarness) Prepare(agent.Spec) (agent.Launch, error) {
	return agent.Launch{Argv: h.argv}, nil
}

func (h *stalledHarness) Decode(resume *agent.Session, stream io.Reader, emit func(agent.Event) error) error {
	return h.Harness.Decode(resume, stream, func(event agent.Event) error {
		if err := emit(event); err != nil {
			return err
		}
		if event.Kind == agent.EventUsage {
			close(h.started)
		}
		return nil
	})
}

func stallWithInheritedStdout(t *testing.T) *stalledHarness {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(t.TempDir(), "release")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	// The test holds a writer so the fixture can block in read, and can
	// release it in cleanup if a regression leaves the descendant running.
	release, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = release.WriteString("\n")
		_ = release.Close()
	})
	return &stalledHarness{
		Harness: fake.New("", nil),
		argv: []string{bash, "-c", `
			(
				exec 3<"$1"
				printf '%s\n' '{"Kind":"usage","UsageDelta":{"ModelID":"model-a","Input":7}}'
				IFS= read -r line <&3
			) &
			wait
		`, "attempt-fixture", fifo},
		started: make(chan struct{}),
	}
}
