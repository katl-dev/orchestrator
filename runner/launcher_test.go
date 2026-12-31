package runner

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
)

type stalledHarness struct {
	agent.Harness
	argv    []string
	started chan struct{}
	once    sync.Once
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
			h.once.Do(func() { close(h.started) })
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
		argv: []string{
			bash,
			"-c",
			`
			(
				exec 3<"$1"
				printf '%s\n' '{"Kind":"usage","UsageDelta":{"ModelID":"model-a","Input":7}}'
				IFS= read -r line <&3
			) &
			wait
		`,
			"attempt-fixture",
			fifo,
		},
		started: make(chan struct{}),
	}
}

// Deliberate duplication: kindling/internal/proc also kills an entire child
// process group on cancellation. Share it if a production runner needs
// process-group supervision outside systemd.
func killTestUnit(cmd *exec.Cmd) error {
	// Setsid makes the child's PID its group ID, so descendants die with it.
	return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
