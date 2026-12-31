package sandbox

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

func shellFixture(t *testing.T) Env {
	t.Helper()
	var dirs, closure []string
	for _, name := range []string{"env", "bash"} {
		path := toolPath(t, name)
		target, err := filepath.EvalSymlinks(path)
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Dir(path)
		dirs = append(dirs, dir)
		for _, path := range []string{path, target} {
			root := storeRoot(path)
			if root == "" {
				t.Fatalf("%s is outside the Nix store; run from the development shell", path)
			}
			if !slices.Contains(closure, root) {
				closure = append(closure, root)
			}
		}
	}
	return Env{Vars: map[string]string{"PATH": strings.Join(dirs, ":"), "HOME": "/wrong", "SHELL_VALUE": "from shell", "CACHE_TEST": "wrong"}, Closure: closure}
}

func toolPath(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func fixtureBox(t *testing.T, profile Profile) Box {
	t.Helper()
	ca := filepath.Join(t.TempDir(), "ca")
	if err := os.WriteFile(ca, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return Box{
		Profile:       profile,
		Env:           shellFixture(t),
		Tools:         Tools{Bwrap: "/tools/bwrap", Pasta: "/tools/pasta", CABundle: ca},
		Work:          t.TempDir(),
		WorkWrite:     true,
		Cache:         t.TempDir(),
		Scratch:       t.TempDir(),
		Etc:           t.TempDir(),
		CacheVariable: "CACHE_TEST",
	}
}

func TestArgvProfiles(t *testing.T) {
	for _, profile := range []Profile{Agent, Fetch, Check} {
		t.Run(string(profile), func(t *testing.T) {
			box := fixtureBox(t, profile)
			args, err := box.Argv([]string{"/bin/sh", "-c", "true"})
			if err != nil {
				t.Fatal(err)
			}
			want := []string{box.Tools.Bwrap, "--unshare-all", "--cap-drop", "ALL"}
			if profile != Check {
				want = append([]string{
					box.Tools.Pasta,
					"--config-net",
					"-t",
					"none",
					"-u",
					"none",
					"-T",
					"none",
					"-U",
					"none",
					"--no-map-gw",
					"--map-guest-addr",
					"none",
					"--dns-forward",
					"169.254.0.53",
					"-q",
					"--",
				}, append(want, "--share-net")...)
			}
			if !slices.Equal(args[:min(len(args), len(want))], want) {
				t.Fatalf("launcher args = %q, want prefix %q", args, want)
			}
			if (profile == Check) == slices.Contains(args, "--share-net") || slices.Contains(args, "--disable-userns") {
				t.Fatalf("wrong namespace options in %q", args)
			}
			if !slices.Equal(args[len(args)-4:], []string{"--", "/bin/sh", "-c", "true"}) {
				t.Fatalf("wrong command in %q", args)
			}
		})
	}
}

func expectedEnv(box Box) map[string]string {
	return map[string]string{
		"PATH":              box.Env.Vars["PATH"],
		"SHELL_VALUE":       "from shell",
		"CACHE_TEST":        "/cache",
		"HOME":              "/home/agent",
		"USER":              "agent",
		"LOGNAME":           "agent",
		"LANG":              "C.UTF-8",
		"TZ":                "UTC",
		"TMPDIR":            "/tmp",
		"TERM":              "dumb",
		"NIX_BUILD_TOP":     "/tmp",
		"SSL_CERT_FILE":     "/etc/ssl/certs/ca-certificates.crt",
		"NIX_SSL_CERT_FILE": "/etc/ssl/certs/ca-certificates.crt",
	}
}

func TestArgvEnvironmentAndStore(t *testing.T) {
	t.Setenv("HOST_CANARY", "host")
	box := fixtureBox(t, Agent)
	box.ExtraEnv = []string{"SHELL_VALUE=from adapter", "ADAPTER=value=with=equals"}
	args, err := box.Argv([]string{"true"})
	if err != nil {
		t.Fatal(err)
	}
	clear := slices.Index(args, "--clearenv")
	if clear < 0 {
		t.Fatal("host environment is inherited")
	}
	got := map[string]string{}
	for i := clear + 1; i < len(args)-2; i += 3 {
		if args[i] != "--setenv" || i+2 >= len(args)-2 {
			t.Fatalf("unexpected environment arguments %q", args[i:])
		}
		got[args[i+1]] = args[i+2]
	}
	want := expectedEnv(box)
	want["SHELL_VALUE"] = "from adapter"
	want["ADAPTER"] = "value=with=equals"
	if !maps.Equal(got, want) {
		t.Errorf("environment = %v, want %v", got, want)
	}

	var storeBinds []string
	for i, flag := range args {
		if flag != "--ro-bind" && flag != "--bind" {
			continue
		}
		src, dest := args[i+1], args[i+2]
		if src == "/" || src == "/usr" || src == "/nix" || src == "/nix/store" {
			t.Fatalf("mounted host tree %q", src)
		}
		if strings.HasPrefix(dest, "/nix/store/") {
			if flag != "--ro-bind" || src != dest {
				t.Fatalf("invalid store bind %q %q %q", flag, src, dest)
			}
			storeBinds = append(storeBinds, src)
		}
	}
	if !slices.Equal(storeBinds, slices.Sorted(slices.Values(box.Env.Closure))) {
		t.Errorf("store binds %q, want %q", storeBinds, box.Env.Closure)
	}
}

func TestArgvRefusesExcessMounts(t *testing.T) {
	p := t.TempDir()
	file := filepath.Join(p, "regular")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name    string
		profile Profile
		change  func(*Box)
	}{
		{"check sign-in", Check, func(b *Box) { b.SignIns = []Bind{{p, sandboxlayout.HomeDir + "/.sign-in"}} }},
		{"check output", Check, func(b *Box) { b.Out = p }},
		{"check services", Check, func(b *Box) { b.Services = p }},
		{"fetch services", Fetch, func(b *Box) { b.Services = p }},
		{"relative services path", Agent, func(b *Box) { b.Services = "services" }},
		{"check launch", Check, func(b *Box) { b.Launch = p }},
		{"check harness", Check, func(b *Box) { b.Harness = b.Env.Closure }},
		{"check adapter environment", Check, func(b *Box) { b.ExtraEnv = []string{"SECRET=value"} }},
		{"agent device", Agent, func(b *Box) { b.Devices = []string{"/dev/null"} }},
		{"regular file device", Check, func(b *Box) { b.Devices = []string{file} }},
		{"regular file sign-in", Agent, func(b *Box) { b.SignIns = []Bind{{file, sandboxlayout.HomeDir + "/.sign-in"}} }},
		{"sign-in replaces work", Agent, func(b *Box) { b.SignIns = []Bind{{p, sandboxlayout.WorkDir}} }},
		{"mirror replaces store", Check, func(b *Box) { b.Mirror = storeDir }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			box := fixtureBox(t, tt.profile)
			tt.change(&box)
			if args, err := box.Argv([]string{"true"}); err == nil {
				t.Fatalf("accepted forbidden input: %q", args)
			}
		})
	}
}

func TestAgentArgvBindsServicesDirectory(t *testing.T) {
	box := fixtureBox(t, Agent)
	box.Services = t.TempDir()
	args, err := box.Argv([]string{"true"})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.Index(args, sandboxlayout.ServicesDir)
	if i < 2 || args[i-2] != "--bind" || args[i-1] != box.Services {
		t.Fatalf("argv does not bind the services directory: %q", args)
	}
}

func TestCredentialBinds(t *testing.T) {
	root := t.TempDir()
	needs := agent.SandboxNeeds{CredentialPaths: []string{sandboxlayout.HomeDir + "/.config/auth.json", sandboxlayout.HomeDir + "/.config/other.json"}}
	binds, err := CredentialBinds(needs, root)
	want := []Bind{{filepath.Join(root, ".config"), sandboxlayout.HomeDir + "/.config"}}
	if err != nil || !slices.Equal(binds, want) {
		t.Fatalf("credential binds = %v, %v, want %v", binds, err, want)
	}
	for _, path := range []string{"/run/token", sandboxlayout.HomeDir + "/../token", sandboxlayout.HomeDir + "-other/token"} {
		needs.CredentialPaths = []string{path}
		if _, err := CredentialBinds(needs, root); err == nil {
			t.Errorf("accepted credential path %s", path)
		}
	}
}

func TestWriteEtc(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "etc")
	if err := WriteEtc(dir); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"passwd":      "agent:x:1000:1000::/home/agent:/bin/sh\n",
		"group":       "agent:x:1000:\n",
		"hostname":    "seter\n",
		"resolv.conf": "nameserver 169.254.0.53\n",
	} {
		path := filepath.Join(dir, name)
		old, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil || string(data) != want {
			t.Fatalf("%s = %q, %v, want %q", path, data, err, want)
		}
		if err := WriteEtc(dir); err != nil {
			t.Fatal(err)
		}
		next, err := os.Stat(path)
		if err != nil || !os.SameFile(old, next) || !old.ModTime().Equal(next.ModTime()) {
			t.Fatalf("rewrote unchanged %s", path)
		}
	}
}

func TestArgvOmitsAbsentDevices(t *testing.T) {
	box := fixtureBox(t, Check)
	box.Devices = []string{"/dev/seter-absent", "/dev/null"}
	args, err := box.Argv([]string{"true"})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(args, box.Devices[0]) || !slices.Contains(args, box.Devices[1]) {
		t.Errorf("device binds in %q", args)
	}
}

func TestRequestMountsFollowTheProfile(t *testing.T) {
	// Reject writable reports in Agent and any attempt mount in Check.
	agentBox := fixtureBox(t, Agent)
	agentBox.Requests, agentBox.RequestClient = t.TempDir(), "/tools/seter-runner"
	args, err := agentBox.Argv([]string{"request", "list"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range [][]string{
		{"--ro-bind", agentBox.Requests, sandboxlayout.RequestsDir},
		{"--ro-bind", agentBox.RequestClient, sandboxlayout.RequestClient},
		{"--setenv", "PATH", sandboxlayout.RunnerBinDir + ":" + agentBox.Env.Vars["PATH"]},
	} {
		i := slices.Index(args, want[1])
		if i < 1 || !slices.Equal(args[i-1:i+2], want) {
			t.Errorf("missing argv segment %q", want)
		}
	}
	agentBox.Output = t.TempDir()
	if _, err := agentBox.Argv([]string{"true"}); err == nil {
		t.Fatal("Agent accepted a writable command output folder")
	}
	check := fixtureBox(t, Check)
	check.Output = t.TempDir()
	args, err = check.Argv([]string{"true"})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.Index(args, check.Output)
	if i < 1 || !slices.Equal(args[i-1:i+2], []string{"--bind", check.Output, check.Output}) {
		t.Fatalf("missing writable output: %q", args)
	}
	check.Requests = t.TempDir()
	if _, err := check.Argv([]string{"true"}); err == nil {
		t.Fatal("Check accepted the agent's requests mount")
	}
}
