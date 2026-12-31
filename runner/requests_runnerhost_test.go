//go:build runnerhost && linux

package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/roles/rolestest"
	"github.com/katl-dev/orchestrator/runner/sandbox"
)

type sandboxRequestHarness struct{ agent.Harness }

func (sandboxRequestHarness) Prepare(agent.Spec) (agent.Launch, error) {
	result := rolestest.Implementer(map[string]any{
		"summary": "Run the install gate.",
		"commit":  map[string]string{"subject": "Update install", "body": "Exercise targeted install testing."},
	})
	return agent.Launch{Argv: []string{
		"/bin/sh",
		"-ec",
		`
printf 'install change\n' > install-edit
answer=$(request gate vm-targeted TestInstall)
printf '%s\n' "$answer" >&2
test "${answer%%$'\n'*}" = 1
test "${answer##*$'\n'}" = /requests/1
read -r evidence < /requests/1/evidence/test-summary.txt
test "$evidence" = 'TestInstall PASS (standard,lts)'
if (printf corrupted > /requests/1/evidence/test-summary.txt) 2>/dev/null; then
	exit 7
fi
printf '%s\n' 'REQUEST EVIDENCE READ ONLY' >&2
printf '%s\n' '{"Kind":"result","Result":` + result + `}' '{"Kind":"end","End":"done"}'
`,
	}}, nil
}

const vmtestRunScript = `set -eu
test "$*" = '--flavour standard,lts -run ^TestInstall$ -count=1'
test "$(<install-edit)" = 'install change'
printf '%s\n' 'TestInstall PASS (standard,lts)'
`

func TestRequestClientInSandbox(t *testing.T) {
	t.Run("vmtest script asserts", func(t *testing.T) {
		bash, err := exec.LookPath("bash")
		if err != nil {
			t.Fatal(err)
		}
		script := filepath.Join(t.TempDir(), "vmtest-run")
		if err := os.WriteFile(script, []byte(vmtestRunScript), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name    string
			edit    bool
			flavour string
			pass    bool
		}{
			{name: "valid", edit: true, flavour: "standard,lts", pass: true},
			{name: "missing edit", flavour: "standard,lts"},
			{name: "wrong arguments", edit: true, flavour: "standard"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				if tc.edit {
					if err := os.WriteFile(filepath.Join(dir, "install-edit"), []byte("install change\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, bash, script, "--flavour", tc.flavour, "-run", "^TestInstall$", "-count=1")
				cmd.Dir = dir
				stdout, err := cmd.Output()
				if tc.pass {
					if err != nil || string(stdout) != "TestInstall PASS (standard,lts)\n" {
						t.Fatalf("vmtest should pass, got stdout %q and error %v", stdout, err)
					}
					return
				}
				if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() <= 0 || strings.Contains(string(stdout), "PASS") {
					t.Fatalf("vmtest should exit nonzero without PASS, got stdout %q and error %v", stdout, err)
				}
			})
		}
	})

	// The static binary must actually execute by its sandbox PATH name, reach
	// the Unix listener, and read an evidence file it cannot overwrite.
	if _, err := os.Stat("/dev/net/tun"); err != nil {
		t.Skipf("the Agent profile needs /dev/net/tun: %v", err)
	}
	binary := buildSandboxRunner(t)
	t.Run("Check gate", func(t *testing.T) { runRequestInSandbox(t, binary, false) })
	t.Run("katl-shaped host gate", func(t *testing.T) {
		kvm, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
		if err != nil {
			t.Skipf("run the host gate fixture on a VM-capable runner: %v", err)
		}
		_ = kvm.Close()
		runRequestInSandbox(t, binary, true)
	})
}

func runRequestInSandbox(t *testing.T, binary string, host bool) {
	t.Helper()
	repo := testRepo(t)
	if err := os.Mkdir(filepath.Join(repo.source, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	head := repo.commit(t, "main", map[string]string{"scripts/vmtest-run": vmtestRunScript})

	cfg := runnerConfig(t, &uploadClient{}, "a-token", sandboxRequestHarness{fake.New("", nil)})
	r := sandboxFixtureRunner(t, binary, cfg)

	script := `
IFS= read -r input || :
case "$input" in *'"select":["TestInstall"]'*) ;; *) exit 6 ;; esac
evidence=${input#*'"evidence":"'}
evidence=${evidence%%'"'*}
bash scripts/vmtest-run --flavour standard,lts -run '^TestInstall$' -count=1 > "$evidence/test-summary.txt"
printf '%s\n' '{"status":"pass","summary":"targeted install passed","failures":[]}'
`
	lease := testLease("sandbox-request", head)
	lease.Role, lease.RoundLimit = "implementer", 1
	lease.Check = requestShell(`printf '%s\n' '{"status":"pass","summary":"green","failures":[]}'`)
	gate := requestGate("vm-targeted", script)
	if host {
		gate.Command.Args = []string{"bash", "-ec", "exec 3<>/dev/kvm\n" + script}
		gate.Command.Host, gate.Requires = true, []string{"kvm"}
	}
	lease.Gates = []*apiv1.Gate{gate}
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
	waitForAttempts(t, r)

	report := readTestFile(t, r.layout.reports(lease.GetWorkItem(), lease.GetAttemptId()).log)
	if !strings.Contains(report, "REQUEST EVIDENCE READ ONLY") {
		t.Fatalf("attempt did not read protected gate evidence:\n%s", report)
	}
	unit := checkPrefix
	if host {
		unit = hostPrefix
	}
	if got := r.units.(*processUnits).startCount(unit + lease.GetAttemptId()); got == 0 {
		t.Fatalf("gate did not run in %s", unit)
	}
}

func buildSandboxRunner(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	binary := filepath.Join(t.TempDir(), "seter-runner")
	build := exec.CommandContext(ctx, "go", "build", "-o", binary, "../cmd/seter-runner")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build static seter-runner: %v\n%s", err, output)
	}
	return binary
}

func sandboxFixtureRunner(t *testing.T, binary string, cfg Config) *Runner {
	t.Helper()
	path, closureFile := os.Getenv("SETER_SANDBOX_TEST_PATH"), os.Getenv("SETER_SANDBOX_TEST_CLOSURE")
	ca := os.Getenv("SETER_IMAGE_CA_BUNDLE")
	if path == "" || closureFile == "" || ca == "" {
		t.Fatal("run the sandbox client fixture in the development shell")
	}
	data, err := os.ReadFile(closureFile)
	if err != nil {
		t.Fatal(err)
	}
	closure := strings.Fields(string(data))
	if len(closure) == 0 {
		t.Fatal("the sandbox client fixture needs a nonempty Nix closure")
	}
	tool := func(name string) string {
		t.Helper()
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	cfg.Root = servicesRoot(t)
	cfg.RuntimeRoot = t.TempDir()
	cfg.Sandbox = sandbox.Tools{Bwrap: tool("bwrap"), Pasta: tool("pasta"), CABundle: ca, Env: tool("env")}
	r := testRunner(t, cfg)
	r.executable = binary
	r.units.(*processUnits).realSandbox = true
	// The synthetic profile must name a member of the declared fixture
	// closure. The runner's own PATH may resolve bash from a different package.
	nix := &fakeNix{
		config:  nixConfigOK,
		id:      closure[0],
		vars:    map[string]string{"PATH": path},
		closure: closure,
	}
	r.nix = nix.run
	return r
}
