package attempt

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/proc"
	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
)

type machineRecord struct {
	Hostname        string `json:"hostname"`
	Kindling        string `json:"kindling"`
	NixVersion      string `json:"nix_version"`
	System          string `json:"system"`
	Kernel          string `json:"kernel"`
	CPU             string `json:"cpu"`
	Cores           *int   `json:"cores"`
	KVM             string `json:"kvm"`
	CacheFilesystem string `json:"cache_filesystem"`
}

func (s *Runner) recordExecution(ctx context.Context, env sandbox.Env, work, cache, path, harness, version string) (ledger.ExecutionEvidence, error) {
	head, err := s.Workspace.Head(ctx, work)
	if err != nil {
		return ledger.ExecutionEvidence{}, err
	}
	// Persist the machine first so a launch record always resolves its digest.
	machine, err := s.Machines.RecordMachine(observeMachine(ctx, cache))
	if err != nil {
		return ledger.ExecutionEvidence{}, err
	}
	evidence := ledger.ExecutionEvidence{
		Commit:         head,
		Tree:           env.Tree,
		Shell:          env.ID,
		Machine:        machine,
		Harness:        harness,
		HarnessVersion: version,
	}
	data, err := json.Marshal(evidence)
	if err != nil {
		return ledger.ExecutionEvidence{}, err
	}
	return evidence, os.WriteFile(path, append(data, '\n'), 0o600)
}

// Deliberate duplication: runner/machine.go observes the same host facts.
// Share the observation when kindling can use the machine package for its evidence.
func observeMachine(ctx context.Context, cache string) machineRecord {
	host, _ := os.Hostname()
	exe, _ := os.Executable()
	exe, _ = filepath.EvalSymlinks(exe)
	nix, _ := proc.NixOutput(ctx, "--version")
	system, _ := proc.NixSystem(ctx)
	kernel, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	cpu, _ := os.ReadFile("/proc/cpuinfo")
	m := machineRecord{
		Hostname:        observation(host),
		Kindling:        observation(proc.StoreRoot(exe)),
		NixVersion:      observation(nix),
		System:          observation(system),
		Kernel:          observation(string(kernel)),
		CPU:             observation(cpuModel(string(cpu))),
		KVM:             observeKVM(),
		CacheFilesystem: "unavailable",
	}
	var cpus unix.CPUSet
	if err := unix.SchedGetaffinity(0, &cpus); err == nil {
		count := cpus.Count()
		m.Cores = &count
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(cache, &fs); err == nil {
		m.CacheFilesystem = fmt.Sprintf("%#x", fs.Type)
	}
	return m
}

func observation(value string) string {
	if value = strings.TrimSpace(value); value != "" {
		return value
	}
	return "unavailable"
}

func cpuModel(info string) string {
	fields := map[string]string{}
	for line := range strings.SplitSeq(info, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if ok {
			key = strings.TrimSpace(key)
			if _, seen := fields[key]; !seen {
				fields[key] = strings.TrimSpace(value)
			}
		}
	}
	for _, key := range []string{"model name", "Processor", "Hardware"} {
		if fields[key] != "" {
			return fields[key]
		}
	}
	if part := fields["CPU part"]; part != "" {
		return strings.TrimSpace(fields["CPU implementer"] + " " + part)
	}
	return ""
}

func observeKVM() string {
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return "unavailable"
	}
	defer func() { _ = f.Close() }()
	// Linux KVM_GET_API_VERSION is an argument-free ioctl with a stable
	// interface version. Opening the device alone does not establish that.
	const kvmGetAPIVersion = 0xae00
	version, err := unix.IoctlRetInt(int(f.Fd()), kvmGetAPIVersion)
	if err != nil || version != 12 {
		return "unusable"
	}
	return "usable"
}
