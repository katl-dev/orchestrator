//go:build runnerhost && linux

package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

func hostBox(t *testing.T, profile Profile) (Box, string) {
	t.Helper()
	box := fixtureBox(t, profile)
	bwrap := toolPath(t, "bwrap")
	box.Tools.Bwrap = bwrap
	if profile != Check {
		box.Tools.Pasta = toolPath(t, "pasta")
	}
	if ca := os.Getenv("SETER_IMAGE_CA_BUNDLE"); ca != "" {
		box.Tools.CABundle = ca
	} else {
		t.Fatal("the development shell must provide SETER_IMAGE_CA_BUNDLE")
	}
	if path := os.Getenv("SETER_SANDBOX_TEST_PATH"); path != "" {
		box.Env.Vars["PATH"] = path
	} else {
		t.Fatal("the development shell must provide SETER_SANDBOX_TEST_PATH")
	}
	closureFile := os.Getenv("SETER_SANDBOX_TEST_CLOSURE")
	if closureFile == "" {
		t.Fatal("the development shell must provide SETER_SANDBOX_TEST_CLOSURE")
	}
	closure, err := os.ReadFile(closureFile)
	if err != nil {
		t.Fatal(err)
	}
	box.Env.Closure = strings.Fields(string(closure))
	if err := WriteEtc(box.Etc); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	probe := filepath.Join(box.Work, "sandboxprobe")
	build := exec.CommandContext(ctx, toolPath(t, "go"), "build", "-tags", "runnerhost,netgo", "-o", probe, "./internal/sandboxprobe")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build probe: %v\n%s", err, output)
	}
	return box, filepath.Join(sandboxlayout.WorkDir, "sandboxprobe")
}

func execute(t *testing.T, path string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func boxOutput(t *testing.T, box Box, command ...string) string {
	t.Helper()
	output, err := runBox(t, box, command...)
	if err != nil {
		t.Fatalf("sandbox %q: %v\n%s", command, err, output)
	}
	return output
}

func runBox(t *testing.T, box Box, command ...string) (string, error) {
	t.Helper()
	argv, err := box.Argv(command)
	if err != nil {
		t.Fatal(err)
	}
	return execute(t, argv[0], argv[1:]...)
}

func expectProbeFailure(t *testing.T, box Box, reason string, command ...string) {
	t.Helper()
	output, err := runBox(t, box, command...)
	if err == nil || !strings.Contains(output, "probe: "+reason) {
		t.Fatalf("sandbox %q: want probe failure %q, got %v and %q", command, reason, err, output)
	}
}

// Deliberate duplication: TestArgvProfiles in runner/sandbox/sandbox_test.go
// also checks that the launcher drops capabilities. The argument check runs
// without a configured runner host, while this probe verifies the kernel's
// behavior. Combine the checks when the probe can run wherever the argument
// test runs.
func TestNetworkedBoxPrivileges(t *testing.T) {
	for _, profile := range []Profile{Agent, Fetch} {
		t.Run(string(profile), func(t *testing.T) {
			box, probe := hostBox(t, profile)
			box.Mirror = mirrorDir(t)
			if profile == Agent {
				box.WorkWrite = false
				box.Launch = t.TempDir()
			}

			// Reject a launcher that lets bwrap, running as uid 0 inside pasta's
			// namespace, pass its capabilities on as ambient, and one that
			// clears only the effective set while leaving permitted or ambient caps.
			const wantCaps = "CapInh:\t0000000000000000\n" +
				"CapPrm:\t0000000000000000\n" +
				"CapEff:\t0000000000000000\n" +
				"CapBnd:\t0000000000000000\n" +
				"CapAmb:\t0000000000000000"
			if got := boxOutput(t, box, probe, "caps"); got != wantCaps {
				t.Fatalf("sandbox capability sets =\n%s\nwant\n%s", got, wantCaps)
			}

			// Reject a launcher that leaves the command able to remount these binds
			// read-write; a failed write alone passes even with CAP_SYS_ADMIN.
			paths := []string{box.Mirror}
			if profile == Agent {
				paths = []string{sandboxlayout.WorkDir, sandboxlayout.LaunchDir, box.Mirror}
			}
			want := "readonly " + strings.Join(paths, "\nreadonly ")
			if got := boxOutput(t, box, append([]string{probe, "readonly"}, paths...)...); got != want {
				t.Fatalf("sandbox read-only binds =\n%s\nwant\n%s", got, want)
			}
		})
	}
}

func TestAgentNetwork(t *testing.T) {
	// Reject sharing the host namespace, forwarding the gateway to host
	// loopback, or breaking outbound connectivity or DNS.
	box, probe := hostBox(t, Agent)
	network := strings.Split(boxOutput(t, box, probe, "network"), "\n")
	gateway := ""
	for _, line := range network {
		if value, ok := strings.CutPrefix(line, "gateway "); ok {
			gateway = value
		}
	}
	if gateway == "" || gateway == "0.0.0.0" {
		t.Fatalf("agent has no IPv4 gateway: %v", network)
	}
	// The upstream address is also assigned inside pasta's namespace. Use
	// the first host address which the guest does not route to itself.
	endpoint := listenTCP(t, endpointIP(t, network))
	loopback := listenTCP(t, netip.MustParseAddr("127.0.0.1"))
	abstractName := "seter-sandbox-" + rand.Text()
	abstract, err := net.ListenUnix("unix", &net.UnixAddr{Name: "@" + abstractName, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = abstract.Close() })

	boxOutput(t, box, probe, "dial", "tcp", endpoint.Addr().String())
	if err := endpoint.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	conn, err := endpoint.Accept()
	if err != nil {
		t.Fatalf("controlled listener received no connection: %v", err)
	}
	_ = conn.Close()
	expectProbeFailure(t, box, "dial:", probe, "dial", "tcp", loopback.Addr().String())
	expectProbeFailure(t, box, "dial:", probe, "dial", "tcp", net.JoinHostPort(gateway, strconv.Itoa(loopback.Addr().(*net.TCPAddr).Port)))
	expectProbeFailure(t, box, "dial:", probe, "dial", "abstract", abstractName)

	resolv := boxOutput(t, box, "/bin/sh", "-ec", "cat /etc/resolv.conf")
	if resolv != "nameserver "+sandboxlayout.DNSForward {
		t.Fatalf("resolver config is %q", resolv)
	}
	name := lookupName()
	var got []netip.Addr
	if err := json.Unmarshal([]byte(boxOutput(t, box, probe, "resolve", name)), &got); err != nil {
		t.Fatal(err)
	}
	want := lookupHost(t, name)
	slices.SortFunc(want, netip.Addr.Compare)
	slices.SortFunc(got, netip.Addr.Compare)
	if !slices.Equal(slices.Compact(got), slices.Compact(want)) {
		t.Fatalf("%s resolves to %v in the agent and %v on the host", name, got, want)
	}
}

func endpointIP(t *testing.T, excluded []string) netip.Addr {
	t.Helper()
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, addr := range addresses {
		prefix, err := netip.ParsePrefix(addr.String())
		if err == nil && prefix.Addr().Is4() && !prefix.Addr().IsLoopback() && !slices.Contains(excluded, prefix.Addr().String()) {
			return prefix.Addr()
		}
	}
	t.Fatal("no non-loopback host IPv4 address available for the controlled listener")
	return netip.Addr{}
}

func listenTCP(t *testing.T, ip netip.Addr) *net.TCPListener {
	t.Helper()
	listener, err := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(netip.AddrPortFrom(ip, 0)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func lookupName() string {
	if name := os.Getenv("SETER_SANDBOX_TEST_NAME"); name != "" {
		return name
	}
	return "github.com"
}

func lookupHost(t *testing.T, name string) []netip.Addr {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resolver := net.Resolver{PreferGo: true}
	addresses, err := resolver.LookupNetIP(ctx, "ip", name)
	if err != nil {
		t.Fatalf("host lookup of %s: %v", name, err)
	}
	return addresses
}

func isolationFixture(t *testing.T) []string {
	t.Helper()
	root := t.TempDir()
	hidden := []string{
		filepath.Join(root, "state", "runner.db"),
		filepath.Join(root, "work", "wi-other", "marker"),
		filepath.Join(root, "github-token"),
		filepath.Join(root, "run", "user", strconv.Itoa(os.Getuid()), "bus"),
	}
	for _, path := range hidden {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("runner canary"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const daemon = "/nix/var/nix/daemon-socket/socket"
	socket := filepath.Join(root, daemon)
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return append(hidden, socket, daemon, "/run/user")
}

func assertPaths(t *testing.T, box Box, probe string, present, absent []string) {
	t.Helper()
	var want []string
	for _, path := range present {
		want = append(want, "present "+path)
	}
	for _, path := range absent {
		want = append(want, "absent "+path)
	}
	got := boxOutput(t, box, append([]string{probe, "stat"}, append(slices.Clone(present), absent...)...)...)
	if got != strings.Join(want, "\n") {
		t.Fatalf("sandbox paths =\n%s\nwant\n%s", got, strings.Join(want, "\n"))
	}
}

func TestAttemptIsolation(t *testing.T) {
	// Reject binding the runner root, the host runtime directory, or the
	// whole sign-in root instead of the declared directory.
	box, probe := hostBox(t, Agent)
	hidden := isolationFixture(t)
	signInRoot := t.TempDir()
	box.Launch, box.Out = t.TempDir(), t.TempDir()
	const signedIn = sandboxlayout.HomeDir + "/.session/auth"
	binds, err := CredentialBinds(agent.SandboxNeeds{CredentialPaths: []string{signedIn}}, signInRoot)
	if err != nil {
		t.Fatal(err)
	}
	box.SignIns = binds
	if err := os.Mkdir(binds[0].Host, 0o700); err != nil {
		t.Fatal(err)
	}
	credential := filepath.Join(binds[0].Host, "auth")
	if err := os.WriteFile(credential, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(signInRoot, "other-auth"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	assertPaths(t, box, probe, []string{signedIn, sandboxlayout.LaunchDir, sandboxlayout.OutDir},
		append(hidden, credential, sandboxlayout.HomeDir+"/other-auth", filepath.Join(signInRoot, "other-auth")))
	boxOutput(t, box, "/bin/sh", "-ec", "echo refreshed > \"$1.new\"; mv \"$1.new\" \"$1\"", "sh", signedIn)
	if got, err := os.ReadFile(credential); err != nil || string(got) != "refreshed\n" {
		t.Fatalf("sign-in replacement did not reach the host: %q, %v", got, err)
	}
}

func TestCheckOffline(t *testing.T) {
	// Reject a check with a network connection or inherited attempt mounts.
	box, probe := hostBox(t, Check)
	endpoint := listenTCP(t, endpointIP(t, nil))
	name := lookupName()
	lookupHost(t, name)
	assertPaths(t, box, probe, []string{sandboxlayout.WorkDir}, append(isolationFixture(t),
		sandboxlayout.HomeDir+"/.session/auth", sandboxlayout.LaunchDir, sandboxlayout.OutDir, "/etc/resolv.conf", "/etc/hosts"))
	expectProbeFailure(t, box, "dial:", probe, "dial", "tcp", endpoint.Addr().String())
	expectProbeFailure(t, box, "resolve:", probe, "resolve", name)
}

func TestSandboxHidesHost(t *testing.T) {
	box, probe := hostBox(t, Check)
	canary := t.TempDir()
	const canaryName = "seter-host-canary"
	if err := os.WriteFile(filepath.Join(canary, canaryName), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOST_CANARY", "host")
	t.Setenv("PATH", canary+":"+os.Getenv("PATH"))

	var pairs []string
	if err := json.Unmarshal([]byte(boxOutput(t, box, probe, "env")), &pairs); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, pair := range pairs {
		key, value, _ := strings.Cut(pair, "=")
		got[key] = value
	}
	want := expectedEnv(box)
	// Bubblewrap sets PWD from --chdir after applying --clearenv and --setenv.
	want["PWD"] = sandboxlayout.WorkDir
	if !maps.Equal(got, want) {
		t.Fatalf("sandbox environment = %v, want %v", got, want)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	target, err := filepath.EvalSymlinks(box.Tools.Bwrap)
	if err != nil {
		t.Fatal(err)
	}
	excluded := storeRoot(target)
	if excluded == "" || slices.Contains(box.Env.Closure, excluded) {
		t.Fatalf("need a host store path outside the closure, got %q", target)
	}
	hidden := []string{canary, excluded}
	if home != sandboxlayout.HomeDir {
		hidden = append(hidden, home)
	}
	assertPaths(t, box, probe, []string{"/usr/bin/env", sandboxlayout.HomeDir}, hidden)
	const script = `
test "$PWD" = /work
test "$HOME" = /home/agent
test "$(id -un)" = agent
test "$(id -u)" = 1000
test "$(id -g)" = 1000
read -r hostname </proc/sys/kernel/hostname
test "$hostname" = seter
test "$(ls -A "$HOME")" = ""
test "$(ls -A /usr)" = bin
test "$(ls -A /usr/bin)" = env
if command -v seter-host-canary; then exit 1; fi
`
	boxOutput(t, box, "/bin/sh", "-ec", script)
	shellEnv := strings.Split(boxOutput(t, box, "/usr/bin/env"), "\n")
	slices.Sort(shellEnv)
	slices.Sort(pairs)
	if !slices.Equal(shellEnv, pairs) {
		t.Fatalf("shell env differs from probe\n%s\n%s", shellEnv, pairs)
	}
}

func TestCheckKVM(t *testing.T) {
	fd, err := unix.Open("/dev/kvm", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Skipf("/dev/kvm is not usable on the runner: %v", err)
	}
	vm, err := unix.IoctlRetInt(fd, 0xae01) // KVM_CREATE_VM
	_ = unix.Close(fd)
	if err != nil {
		t.Skipf("/dev/kvm cannot create a VM on the runner: %v", err)
	}
	_ = unix.Close(vm)

	box, probe := hostBox(t, Check)
	expectProbeFailure(t, box, "open /dev/kvm:", probe, "kvm")
	box.Devices = []string{"/dev/kvm"}
	out := boxOutput(t, box, probe, "kvm")
	want := "KVM_EXIT_HLT"
	if runtime.GOARCH == "arm64" {
		want = "KVM_EXIT_MMIO"
	}
	if out != want {
		t.Fatalf("KVM probe output %q, want %q", out, want)
	}
}

// mirrorDir returns a directory under /tmp. The mirror binds at its host path,
// and t.TempDir follows TMPDIR, which can sit under /run, a path the launcher
// reserves.
func mirrorDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sandbox-mirror-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}
