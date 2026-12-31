package runner

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/machine"
)

func (r *Runner) refreshMachine(ctx context.Context) error {
	if r.runnerName == "" {
		call, cancel := r.apiContext(ctx)
		response, err := r.cfg.Client.Ping(call, &apiv1.PingRequest{})
		cancel()
		if err != nil {
			return err
		}
		r.runnerName = response.GetRunnerName()
		if r.runnerName == "" {
			return status.Error(codes.PermissionDenied, "Ping did not identify a runner")
		}
	}

	observe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	record := r.observeMachine(observe)
	record.Runner, record.Version = r.runnerName, r.cfg.Build
	record.HostPath = r.cfg.HostPath
	encoded := record.Encode()
	digest := machine.Digest(encoded)

	r.mu.Lock()
	defer r.mu.Unlock()
	if digest != r.machineDigest {
		r.machineDigest = digest
		// Keep older snapshots pending too. A command may have started
		// under one while a sync was failing.
		r.pendingMachines[digest] = encoded
	}
	return nil
}

// Deliberate duplication: kindling/internal/control/evidence.go observes the
// same host facts. Share the observation when kindling can use the machine
// package for its evidence.
func (r *Runner) readMachine(ctx context.Context) machine.Record {
	r.mu.Lock()
	system := r.nixSystem
	r.mu.Unlock()
	nix, _ := r.nix(ctx, []string{"--version"}, io.Discard)
	kernel, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	cpu, _ := os.ReadFile("/proc/cpuinfo")
	record := machine.Record{
		NixVersion:      observation(string(nix)),
		NixSystem:       observation(system),
		Kernel:          observation(string(kernel)),
		CPU:             observation(cpuModel(string(cpu))),
		KVM:             observeKVM(),
		CacheFilesystem: "unavailable",
	}
	var cpus unix.CPUSet
	if err := unix.SchedGetaffinity(0, &cpus); err == nil {
		record.Cores = cpus.Count()
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(cmp.Or(r.layout.cacheRoot, r.layout.root), &fs); err == nil {
		record.CacheFilesystem = fmt.Sprintf("%#x", fs.Type)
	}
	return record
}

func observation(value string) string {
	return cmp.Or(strings.TrimSpace(value), "unavailable")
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
