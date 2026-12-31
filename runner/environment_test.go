package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/sandboxlayout"
	"github.com/katl-dev/orchestrator/target"
)

// adapterEnvHarness adds a variable of its own to the launch, as an adapter does.
type adapterEnvHarness struct{ agent.Harness }

func (h adapterEnvHarness) Prepare(spec agent.Spec) (agent.Launch, error) {
	launch, err := h.Harness.Prepare(spec)
	launch.Env = append(launch.Env, "ADAPTER_VAR=adapter")
	return launch, err
}

func setenvPairs(t *testing.T, argv []string) map[string]string {
	t.Helper()
	i := slices.Index(argv, "--clearenv")
	if i < 0 {
		t.Fatalf("sandbox argv has no --clearenv: %q", argv)
	}
	vars := map[string]string{}
	for i++; argv[i] == "--setenv"; i += 3 {
		vars[argv[i+1]] = argv[i+2]
	}
	return vars
}

func TestAttemptRunsWithExactlyTheRecordedEnvironment(t *testing.T) {
	t.Setenv("HOST_CANARY", "from the runner")
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", adapterEnvHarness{buildHarness(t)}))
	fake := newFakeNix(t)
	r.nix = fake.run
	lease := testLease("attempt", testRepo(t).main)
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
	waitForAttempts(t, r)

	spec := r.units.(*processUnits).spec(unitPrefix + "attempt")
	if len(spec.Env) != 0 || spec.Slice != attemptSlice {
		t.Fatalf("unit passes environment %q in slice %q; the sandbox carries the variables", spec.Env, spec.Slice)
	}
	want := map[string]string{
		"PATH":              sandboxlayout.RunnerBinDir + ":" + fake.vars["PATH"],
		"SHELL_VAR":         "from the shell",
		"ADAPTER_VAR":       "adapter",
		"TEST_CACHE":        "/cache",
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
	if got := setenvPairs(t, spec.Argv); !maps.Equal(got, want) {
		t.Fatalf("sandbox variables = %v, want %v", got, want)
	}
	if slices.Contains(spec.Argv, "HOST_CANARY") || slices.Contains(spec.Argv, "from the runner") {
		t.Fatalf("the runner's environment reached the sandbox: %q", spec.Argv)
	}
	if i := slices.Index(spec.Argv, "--cap-drop"); i < 0 || spec.Argv[i+1] != "ALL" {
		t.Fatal("the agent unit did not drop all capabilities")
	}
	closure := fake.closure
	for _, path := range closure {
		if !slices.Contains(spec.Argv, path) {
			t.Errorf("closure member %s is not mounted", path)
		}
	}
	uploadOnce(t, r)
	if report := onlyReport(t, r).GetResult(); report.GetOutcome() != string(measures.OutcomeDone) {
		t.Fatalf("attempt result = %v, want done", report)
	}
	if r.held["build"] != 0 {
		t.Fatalf("build slots held after preparing: %d", r.held["build"])
	}
	// The call carries what the design names, and Nix sees the committed tree.
	calls := fake.devEnvCalls()
	if len(calls) != 1 {
		t.Fatalf("print-dev-env calls = %d, want 1", len(calls))
	}
	call := calls[0]
	profile := r.layout.envProfile(strings.TrimSpace(fixtureGit(t, testRepo(t).source, "rev-parse", "main^{tree}")))
	wantPrefix := []string{"print-dev-env", "--json", "--profile", profile, "--no-update-lock-file", "--option", "accept-flake-config", "false"}
	if !slices.Equal(call[:len(wantPrefix)], wantPrefix) || !strings.HasSuffix(call[len(call)-1], "#devShells.x86_64-linux.default") {
		t.Fatalf("print-dev-env call = %q", call)
	}
	if got, want := fake.lastSource(), []string{".gitattributes", ".gitignore", "flake.lock", "flake.nix"}; !slices.Equal(got, want) {
		t.Fatalf("Nix was given the files %v, want the commit's %v", got, want)
	}
}

func TestParseEnvironmentDropsOnlyBuildVariables(t *testing.T) {
	_, path, closure := shellFixture(t)
	var doc strings.Builder
	doc.WriteString(`{"variables":{"KEEP":{"type":"exported","value":"kept"},"PATH":{"type":"exported","value":` + fmt.Sprintf("%q", path) + `}`)
	for _, name := range buildOnlyVars {
		fmt.Fprintf(&doc, `,%q:{"type":"exported","value":"build"}`, name)
	}
	doc.WriteString(`,"UNEXPORTED":{"type":"var","value":"x"}}}`)
	env, err := parseEnvironment([]byte(doc.String()), closure[0], closure)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"KEEP": "kept", "PATH": path}; !maps.Equal(env.Vars, want) {
		t.Fatalf("variables = %v, want %v", env.Vars, want)
	}

	for name, data := range map[string]string{
		"no PATH":        `{"variables":{"KEEP":{"type":"exported","value":"x"}}}`,
		"no bash or env": `{"variables":{"PATH":{"type":"exported","value":"/nix/store/none/bin"}}}`,
		"not JSON":       `shell`,
	} {
		if _, err := parseEnvironment([]byte(data), closure[0], closure); err == nil {
			t.Errorf("%s: environment accepted", name)
		}
	}
}

func prepareFixture(t *testing.T) (*Runner, *fakeNix, repoFixture) {
	t.Helper()
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", buildHarness(t)))
	fake := newFakeNix(t)
	r.nix = fake.run
	r.checkNix(t.Context())
	repo := testRepo(t)
	if err := r.layout.ensureMirror(t.Context(), repo.remote); err != nil {
		t.Fatal(err)
	}
	return r, fake, repo
}

func TestReloadCallsNixOnlyWhenTheTreeChanges(t *testing.T) {
	r, fake, repo := prepareFixture(t)
	ctx := t.Context()
	lease := testLease("attempt", repo.main)
	worktree, err := r.layout.ensureWorktree(ctx, "1", repo.main)
	if err != nil {
		t.Fatal(err)
	}
	gitArgs, err := r.worktreeGitArgs(ctx, worktree)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := r.commitTree(ctx, repo.main)
	if err != nil {
		t.Fatal(err)
	}
	first, err := r.realise(ctx, "", tree, "default", time.Minute)
	if err != nil || fake.count("print-dev-env") != 1 {
		t.Fatalf("first realisation = %v, %d Nix calls (error %v)", first.ID, fake.count("print-dev-env"), err)
	}

	reload := func(description string, wantCalls int) sandbox.Env {
		t.Helper()
		env, err := r.reload(ctx, lease, gitArgs)
		if err != nil {
			t.Fatalf("%s: %v", description, err)
		}
		if got := fake.count("print-dev-env"); got != wantCalls {
			t.Fatalf("%s: %d Nix calls, want %d", description, got, wantCalls)
		}
		return env
	}
	// The worktree of an unchanged commit has the tree Prepare evaluated.
	again := reload("unchanged worktree", 1)
	if again.ID != first.ID || !maps.Equal(again.Vars, first.Vars) || !slices.Equal(again.Closure, first.Closure) {
		t.Fatalf("cached environment = %+v, want %+v", again, first)
	}
	write := func(name string) {
		t.Helper()
		path := filepath.Join(worktree, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("ignored/output")
	reload("an ignored file changed", 1)
	write("notes.txt")
	reload("an untracked file appeared", 2)
	// Archive attributes must not hide a file from the evaluated tree.
	if got, want := fake.lastSource(), []string{".gitattributes", ".gitignore", "flake.lock", "flake.nix", "notes.txt"}; !slices.Equal(got, want) {
		t.Fatalf("Nix was given %v, want %v", got, want)
	}
	reload("the same tree again", 2)

	// A profile that no longer roots the output makes the cached identity
	// unsafe to mount.
	if err := os.Remove(r.layout.envProfile(tree)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(worktree, "notes.txt")); err != nil {
		t.Fatal(err)
	}
	reload("the profile was removed", 3)
	var rows int
	if err := r.db.QueryRow("SELECT COUNT(*) FROM environments").Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("environments rows = %d, want 2 (error %v)", rows, err)
	}
	if err := os.Remove(filepath.Join(worktree, "flake.lock")); err != nil {
		t.Fatal(err)
	}
	// A shell built without a lock would bypass the commit's input declaration.
	var envErr *envError
	if _, err := r.reload(ctx, lease, gitArgs); !errors.As(err, &envErr) || !strings.Contains(envErr.log, "flake.lock") {
		t.Fatalf("reload without flake.lock = %v, want an environment error about the lock", err)
	}
	if got := fake.count("print-dev-env"); got != 3 {
		t.Fatalf("reload without flake.lock called Nix, total %d, want 3", got)
	}
}

// A shell failure must keep its own cause even when it prevents a launch.
func requireEnvironmentCause(t *testing.T, r *Runner, id string) {
	t.Helper()
	events, err := r.storedRunnerEvents(id, 0)
	if err != nil || len(events) != 1 || events[0].GetKind() != apitransport.EventTerminal {
		t.Fatalf("terminal events = %v, error = %v", events, err)
	}
	var report apitransport.TerminalReport
	if err := json.Unmarshal(events[0].GetData(), &report); err != nil || report.Cause != apitransport.CauseEnvironment {
		t.Fatalf("terminal report = %+v, error = %v, want environment cause", report, err)
	}
}

func TestShellFailingAtDefaultBranchCommitStartsNoAttempt(t *testing.T) {
	repo := newRepo(t, true)
	cfg := runnerConfig(t, &uploadClient{}, "a-token", buildHarness(t))
	cfg.Remote = repo.remote
	r := testRunner(t, cfg)
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{testLease("attempt", repo.main)}})
	waitForAttempts(t, r)
	requireEnvironmentCause(t, r, "attempt")
	uploadOnce(t, r)

	result := onlyReport(t, r).GetResult()
	if result.GetOutcome() != string(measures.OutcomeStopped) || result.GetUsageSequence() != 1 ||
		len(result.GetUsage()) != 0 || result.GetUsageFinal() {
		t.Fatalf("result = %v, want stopped with no usage", result)
	}
	var want []string
	for i := 61; i <= 100; i++ {
		want = append(want, fmt.Sprintf("nix log line %d", i))
	}
	if result.GetEnvironmentError() != strings.Join(want, "\n") {
		t.Fatalf("environment error = %q, want the last 40 lines", result.GetEnvironmentError())
	}
	if starts := r.units.(*processUnits).startCount(unitPrefix + "attempt"); starts != 0 {
		t.Fatalf("the attempt started %d times", starts)
	}
	if slots := requestOnce(t, r).GetFreeSlots(); slots["agent"] != 1 || slots["build"] != 1 {
		t.Fatalf("slots after the failure = %v, want everything free", slots)
	}
}

func TestShellFailingOnTheWorkItemsBranchIsTheRoundsFailure(t *testing.T) {
	repo := newRepo(t, false)
	branch := repo.commit(t, "attempt/1", map[string]string{brokenFile: "broken\n"})
	cfg := runnerConfig(t, &uploadClient{}, "a-token", buildHarness(t))
	cfg.Remote = repo.remote
	r := testRunner(t, cfg)
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{testLease("attempt", branch)}})
	waitForAttempts(t, r)
	requireEnvironmentCause(t, r, "attempt")
	uploadOnce(t, r)

	result := onlyReport(t, r).GetResult()
	if result.GetOutcome() != string(measures.OutcomeFailed) || result.GetEnvironmentError() != "" {
		t.Fatalf("result = %v, want a plain failure of the attempt", result)
	}
	log, err := os.ReadFile(r.layout.reports("1", "attempt").log)
	if err != nil {
		t.Fatal(err)
	}
	var want strings.Builder
	for i := 61; i <= 100; i++ {
		fmt.Fprintf(&want, "nix log line %d\n", i)
	}
	if string(log) != want.String() {
		t.Fatalf("log = %q, want lines 61 to 100 of Nix's log", log)
	}
	if starts := r.units.(*processUnits).startCount(unitPrefix + "attempt"); starts != 0 {
		t.Fatalf("the attempt started %d times", starts)
	}
	if slots := requestOnce(t, r).GetFreeSlots(); slots["agent"] != 1 || slots["build"] != 1 {
		t.Fatalf("slots after the failure = %v, want everything free", slots)
	}
}

// stalledNixTimeout ends a stalled Nix call. The same deadline covers the git
// commands before the call, so it leaves them ample room on a loaded machine.
const stalledNixTimeout = 3 * time.Second

// requireStalledNix fails a test whose deadline passed before Nix was called,
// which says nothing about how the runner treats a stalled call.
func requireStalledNix(t *testing.T, fake *fakeNix) {
	t.Helper()
	if got := fake.count("print-dev-env"); got != 1 {
		t.Fatalf("print-dev-env called %d times, want the one stalled call", got)
	}
}

func TestRealisationIsBoundedByTheCommandTimeout(t *testing.T) {
	r, fake, repo := prepareFixture(t)
	fake.hang = true
	tree, err := r.commitTree(t.Context(), repo.main)
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.realise(t.Context(), "", tree, "default", stalledNixTimeout)
	requireStalledNix(t, fake)
	var envErr *envError
	if !errors.As(err, &envErr) || !strings.Contains(envErr.log, "commands.timeout") {
		t.Fatalf("realisation under a stalled Nix = %v, want an environment error naming commands.timeout", err)
	}
}

func TestDefaultBranchTimeoutReportsEnvironmentError(t *testing.T) {
	r, fake, repo := prepareFixture(t)
	fake.hang = true
	lease := testLease("attempt", repo.main)
	lease.CommandTimeoutMillis = stalledNixTimeout.Milliseconds()
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
	waitForAttempts(t, r)
	requireStalledNix(t, fake)
	uploadOnce(t, r)
	result := onlyReport(t, r).GetResult()
	if result.GetOutcome() != string(measures.OutcomeStopped) || !strings.Contains(result.GetEnvironmentError(), "commands.timeout") {
		t.Fatalf("result = %v, want a stopped attempt reporting the default branch's Nix timeout", result)
	}
}

// Reject advertising any capacity before Nix is ready, or discounting
// occupied slots from the configured capacity used for journey retries.
func TestNixConfigurationGatesCapacity(t *testing.T) {
	for name, config := range map[string]string{
		"sandbox off":       `{"sandbox":{"value":false},"accept-flake-config":{"value":false},"system":{"value":"x86_64-linux"}}`,
		"sandbox relaxed":   `{"sandbox":{"value":"relaxed"},"accept-flake-config":{"value":false},"system":{"value":"x86_64-linux"}}`,
		"flake config":      `{"sandbox":{"value":true},"accept-flake-config":{"value":true},"system":{"value":"x86_64-linux"}}`,
		"no system":         `{"sandbox":{"value":true},"accept-flake-config":{"value":false}}`,
		"nix configuration": `not json`,
	} {
		t.Run(name, func(t *testing.T) {
			r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", buildHarness(t)))
			fake := newFakeNix(t)
			fake.config = config
			r.nix = fake.run
			r.checkNix(t.Context())
			req := requestOnce(t, r)
			if slots := req.GetFreeSlots(); slots["agent"] != 0 || slots["build"] != 0 || len(req.GetTotalSlots()) != 0 {
				t.Fatalf("free slots = %v, total slots = %v, want no capacity while Nix is misconfigured", slots, req.GetTotalSlots())
			}
			fake.config = nixConfigOK
			r.checkNix(t.Context())
			if slots := requestOnce(t, r).GetFreeSlots(); slots["agent"] != 1 || slots["build"] != 1 {
				t.Fatalf("slots = %v, want one of each once the configuration passes", slots)
			}
			r.held["agent"] = 1
			req = requestOnce(t, r)
			if req.GetFreeSlots()["agent"] != 0 || req.GetTotalSlots()["agent"] != 1 || req.GetTotalSlots()["build"] != 1 ||
				!req.GetSupportsScreenedWorldCalls() {
				t.Fatalf("free slots = %v, total slots = %v, screening = %t", req.GetFreeSlots(), req.GetTotalSlots(), req.GetSupportsScreenedWorldCalls())
			}
		})
	}
}

func TestExtractTarStaysInsideItsDirectory(t *testing.T) {
	archive := func(entries ...tar.Header) *bytes.Buffer {
		var buf bytes.Buffer
		w := tar.NewWriter(&buf)
		for _, h := range entries {
			h.Size = int64(len("x"))
			if h.Typeflag != tar.TypeReg {
				h.Size = 0
			}
			if err := w.WriteHeader(&h); err != nil {
				t.Fatal(err)
			}
			if h.Typeflag == tar.TypeReg {
				_, _ = w.Write([]byte("x"))
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return &buf
	}
	parent := t.TempDir()
	dst := filepath.Join(parent, "dst")
	if err := os.Mkdir(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	good := archive(
		tar.Header{Name: "dir/", Typeflag: tar.TypeDir, Mode: 0o755},
		tar.Header{Name: "dir/file", Typeflag: tar.TypeReg, Mode: 0o755},
		tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "dir/file"},
	)
	if err := extractTar(good, dst); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(dst, "dir", "file")); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("extracted file = %v (error %v)", info, err)
	}
	if target, err := os.Readlink(filepath.Join(dst, "link")); err != nil || target != "dir/file" {
		t.Fatalf("extracted link = %q (error %v)", target, err)
	}
	for _, name := range []string{"../escape", "dir/../../escape", "/absolute"} {
		bad := archive(tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644})
		if err := extractTar(bad, t.TempDir()); err == nil {
			t.Errorf("entry %q was extracted", name)
		}
	}
	// A symlink that leaves the tree is never followed to write through it.
	if err := os.Symlink(parent, filepath.Join(dst, "out")); err != nil {
		t.Fatal(err)
	}
	through := archive(tar.Header{Name: "out/escape", Typeflag: tar.TypeReg, Mode: 0o644})
	if err := extractTar(through, dst); err == nil {
		t.Error("an entry was written through a symlink")
	}
	if _, err := os.Stat(filepath.Join(parent, "escape")); err == nil {
		t.Error("an entry escaped the directory")
	}
}

func TestCommandUnitsUseTheirProfiles(t *testing.T) {
	r, fake, repo := prepareFixture(t)
	lease := testLease("attempt", repo.main)
	env := sandbox.Env{ID: fake.id, Vars: fake.vars, Closure: fake.closure}
	for profile, want := range map[sandbox.Profile]struct {
		prefix, slice string
		network       bool
	}{
		sandbox.Fetch: {"seter-fetch-attempt", "seter-fetch.slice", true},
		sandbox.Check: {"seter-check-attempt", "seter-check.slice", false},
	} {
		unit, err := r.commandUnit(lease, profile, "test", []string{"/bin/sh", "-c", "true"}, nil, env, r.layout.worktree(lease.GetWorkItem()), commandOptions{timeout: time.Minute})
		if err != nil {
			t.Fatalf("%s: %v", profile, err)
		}
		if unit.Name != want.prefix || unit.Slice != want.slice || len(unit.Env) != 0 ||
			unit.Runtime != time.Minute || slices.Contains(unit.Argv, "--share-net") != want.network {
			t.Errorf("%s unit = %+v", profile, unit)
		}
		bind := []string{"--bind", r.layout.worktree("1"), "/work"}
		if indexOfRun(unit.Argv, bind) < 0 {
			t.Errorf("%s unit does not bind the worktree writable: %q", profile, unit.Argv)
		}
	}
	if _, err := r.commandUnit(lease, sandbox.Agent, "test", []string{"true"}, nil, env, r.layout.worktree(lease.GetWorkItem()), commandOptions{timeout: time.Minute}); err == nil {
		t.Error("the agent profile started a command unit")
	}
}

func TestHostUnitUsesExactlyTheHostEnvironment(t *testing.T) {
	// Reject sandbox paths, inherited variables and specs that drop the
	// operation's input or fall back to the lease's generic command timeout.
	t.Setenv("HOST_CANARY", "from the runner")
	const username = "runner-user"
	root := t.TempDir()
	runtimeRoot := filepath.Join(root, "runtime", "seter-runner")
	r := &Runner{
		cfg: Config{
			HostPath: []string{"/host/bin", "/other/bin"},
			Sandbox:  sandbox.Tools{Env: "/runner/bin/env", CABundle: "/runner/ca.crt"},
			Limits:   UnitLimits{CPUQuota: "200%", MemoryMax: "4G", TasksMax: 1024},
		},
		layout:      diskLayout{root: root, cacheRoot: filepath.Join(root, "shared"), runtimeRoot: runtimeRoot},
		currentUser: func() (*user.User, error) { return &user.User{Username: username}, nil },
	}
	lease := testLease("attempt", "unused")
	gate := &apiv1.Gate{Command: &apiv1.Command{Args: []string{"gate"}, Host: true}, TimeoutMillis: (3 * time.Minute).Milliseconds()}
	lease.Gates = []*apiv1.Gate{gate}
	lease.JourneyBuild = &apiv1.Command{Args: []string{"build"}, Host: true}
	lease.JourneyTimeoutMillis = (4 * time.Minute).Milliseconds()
	env := sandbox.Env{
		ID: "/nix/store/test-env",
		Vars: map[string]string{
			"PATH":            "/shell/bin",
			"SHELL_VAR":       "from the shell",
			"HOME":            "/build",
			"USER":            "builder",
			"XDG_RUNTIME_DIR": "/build/run",
			"TEST_CACHE":      "/build/cache",
		},
	}
	for _, tc := range []struct {
		name, dir, home, cache string
		trusted                bool
		cmd                    *apiv1.Command
		timeoutMillis          int64
		wantRuntime            time.Duration
	}{
		{"work item", "work/wi-1/src", "work/wi-1/home", "work/wi-1/cache", false, gate.GetCommand(), gate.GetTimeoutMillis(), 3 * time.Minute},
		{"trusted main", "trusted/main", "trusted/home", "shared/test-env", true, lease.GetJourneyBuild(), lease.GetJourneyTimeoutMillis(), 4 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := tc.cmd.GetArgs()
			input := filepath.Join(root, "input.json")
			spec, err := r.hostUnit(lease, cmd, env, tc.trusted, input, time.Duration(tc.timeoutMillis)*time.Millisecond)
			if err != nil {
				t.Fatal(err)
			}
			const name = "seter-host-attempt"
			reports := filepath.Join(root, "work/wi-1/reports/attempt")
			if spec.Name != name || spec.Slice != "seter-host.slice" ||
				spec.Dir != filepath.Join(root, tc.dir) || len(spec.Env) != 0 || spec.Stdin != input ||
				spec.Stdout != filepath.Join(reports, "host.out") || spec.Stderr != filepath.Join(reports, "host.err") ||
				spec.Limits != r.cfg.Limits || spec.Runtime != tc.wantRuntime {
				t.Errorf("unexpected host unit %+v", spec)
			}
			home := filepath.Join(root, tc.home)
			runtimeDir := filepath.Join(runtimeRoot, "host", name)
			want := wantHostEnvironment("/shell/bin:/host/bin:/other/bin", home, username,
				"/runner/ca.crt", filepath.Join(root, tc.cache), runtimeDir)
			argv := append([]string{"/runner/bin/env", "-i"}, want...)
			argv = append(argv, cmd...)
			if !slices.Equal(spec.Argv, argv) {
				t.Errorf("host argv = %q, want %q", spec.Argv, argv)
			}
			for _, path := range []string{home, runtimeRoot, runtimeDir} {
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if !info.IsDir() || info.Mode().Perm() != 0o700 {
					t.Errorf("%s mode = %v, want a 0700 directory", path, info.Mode())
				}
			}
		})
	}
	lease.Environment.CacheVariable = "HOME"
	if _, err := r.hostUnit(lease, []string{"build"}, env, true, os.DevNull, time.Minute); err == nil || !strings.Contains(err.Error(), "cache_variable") {
		t.Fatalf("trusted host unit with HOME as its cache variable returned %v", err)
	}
	lease.Environment.CacheVariable = "TEST_CACHE"
	r.layout.runtimeRoot = ""
	if _, err := r.hostUnit(lease, []string{"build"}, env, false, os.DevNull, time.Minute); err == nil {
		t.Error("host unit succeeded without a runtime root")
	}
}

func wantHostEnvironment(path, home, username, ca, cache, runtimeDir string) []string {
	return []string{
		"HOME=" + home,
		"LANG=C.UTF-8",
		"LOGNAME=" + username,
		"NIX_BUILD_TOP=/tmp",
		"NIX_SSL_CERT_FILE=" + ca,
		"PATH=" + path,
		"SHELL_VAR=from the shell",
		"SSL_CERT_FILE=" + ca,
		"TERM=dumb",
		"TEST_CACHE=" + cache,
		"TMPDIR=/tmp",
		"TZ=UTC",
		"USER=" + username,
		"XDG_RUNTIME_DIR=" + runtimeDir,
	}
}

func indexOfRun(haystack, run []string) int {
	for i := range haystack {
		if len(haystack)-i >= len(run) && slices.Equal(haystack[i:i+len(run)], run) {
			return i
		}
	}
	return -1
}

// specHarness records the Spec of each Prepare.
type specHarness struct {
	agent.Harness
	specs *[]agent.Spec
}

func (h specHarness) Prepare(spec agent.Spec) (agent.Launch, error) {
	*h.specs = append(*h.specs, spec)
	return h.Harness.Prepare(spec)
}

func TestPrepareGivesTheAdapterTheHostFolderAndTheSandboxPath(t *testing.T) {
	// Adapters write under LaunchDir, where the runner sees the folder, and
	// name files by LaunchPath, where the sandbox mounts it.
	var specs []agent.Spec
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", specHarness{buildHarness(t), &specs}))
	lease := testLease("attempt", testRepo(t).main)
	lease.Role = "implementer"
	p, err := r.prepareRole(lease)
	if err != nil {
		t.Fatal(err)
	}
	if cause, err := r.prepareLaunch(p, lease.GetBrief(), nil); err != nil || cause != "" {
		t.Fatalf("prepare launch cause = %q, error = %v", cause, err)
	}
	if len(specs) != 1 || specs[0].LaunchPath != "/launch" || specs[0].LaunchDir != r.layout.roleDir("test", "implementer") {
		t.Fatalf("adapter specs = %+v, want the role folder and /launch", specs)
	}
}

func TestPrepareLaunchUsesTheRoleTemplate(t *testing.T) {
	harness := buildHarness(t)
	for _, role := range []string{"washup", "implementer"} {
		t.Run(role, func(t *testing.T) {
			var specs []agent.Spec
			r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", specHarness{harness, &specs}))
			lease := testLease("attempt", testRepo(t).main)
			lease.Role = role
			p, err := r.prepareRole(lease)
			if err != nil {
				t.Fatal(err)
			}
			if cause, err := r.prepareLaunch(p, lease.GetBrief(), nil); err != nil || cause != "" {
				t.Fatalf("prepare launch cause = %q, error = %v", cause, err)
			}
			template, err := roles.Load(role)
			if err != nil {
				t.Fatal(err)
			}
			if len(specs) != 1 || specs[0].Access != template.Access || specs[0].Web != template.Web ||
				specs[0].Instructions != template.SandboxInstructions() || !bytes.Equal(specs[0].ResultSchema, template.Schema()) {
				t.Fatal("launch did not use the role's access, web setting, instructions and schema")
			}
		})
	}
}

func TestPrepareAlignsReadOnlyWorktreeToTheStartHead(t *testing.T) {
	// Check both HEAD and files: moving only HEAD leaves stale source, while
	// a forced checkout or clean can erase local work and ignored files.
	for _, tc := range []struct {
		name                        string
		older, dirty, local, repeat bool
	}{
		{name: "older clean checkout", older: true},
		{name: "writer's dirty work on another head", older: true, dirty: true},
		{name: "unpushed local commit", older: true, local: true},
		{name: "repeat on aligned checkout", repeat: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			r, fake, repo := prepareFixture(t)
			const deliveredLock = "{\"delivered\":true}\n"
			deliveryFiles := map[string]string{"flake.lock": deliveredLock}
			if tc.dirty {
				// Keep the writer's edits compatible with a non-forced checkout.
				deliveryFiles = map[string]string{"delivery.txt": "delivered\n"}
			}
			head := repo.commit(t, "delivery", deliveryFiles)
			lease := testLease("attempt", head)
			lease.Role = "planner"
			if err := r.layout.ensureMirror(ctx, repo.remote); err != nil {
				t.Fatal(err)
			}
			held := head
			if tc.older {
				held = repo.main
			}
			worktree, err := r.layout.ensureWorktree(ctx, lease.GetWorkItem(), held)
			if err != nil {
				t.Fatal(err)
			}
			lock := filepath.Join(worktree, "flake.lock")
			untracked := filepath.Join(worktree, "untracked")
			wantHead, wantLock := head, deliveredLock
			writeFile := func(path, contents string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			const untrackedContents = "writer's untracked file\n"
			switch {
			case tc.dirty:
				wantHead, wantLock = held, "writer's tracked edit\n"
				writeFile(lock, wantLock)
				writeFile(untracked, untrackedContents)
			case tc.local:
				wantLock = "unpushed local edit\n"
				writeFile(lock, wantLock)
				fixtureGit(t, worktree, "commit", "-am", "local edit")
				wantHead = strings.TrimSpace(fixtureGit(t, worktree, "rev-parse", "HEAD"))
			}
			ignored := filepath.Join(worktree, "ignored", "cache")
			if err := os.MkdirAll(filepath.Dir(ignored), 0o700); err != nil {
				t.Fatal(err)
			}
			writeFile(ignored, "cached")
			checkFile := func(path, want string) {
				t.Helper()
				if got, err := os.ReadFile(path); err != nil || string(got) != want {
					t.Errorf("%s = %q, %v, want %q", path, got, err, want)
				}
			}
			prepare := func() {
				t.Helper()
				outcome := r.prepareAttempt(ctx, lease, prepareInput{})
				if outcome.err != nil {
					t.Fatal(outcome.err)
				}
				if got := outcome.step.(*prepared).worktree; got != worktree {
					t.Fatalf("prepared worktree = %s, want %s", got, worktree)
				}
				if got := strings.TrimSpace(fixtureGit(t, worktree, "rev-parse", "HEAD")); got != wantHead {
					t.Errorf("worktree head = %s, want %s", got, wantHead)
				}
				checkFile(lock, wantLock)
				checkFile(ignored, "cached")
				if tc.dirty {
					checkFile(untracked, untrackedContents)
				}
			}
			prepare()
			if tc.repeat {
				headFile := strings.TrimSpace(fixtureGit(t, worktree, "rev-parse", "--path-format=absolute", "--git-path", "HEAD"))
				unchanged := time.Unix(1_000_000, 0)
				for _, path := range []string{headFile, ignored} {
					if err := os.Chtimes(path, unchanged, unchanged); err != nil {
						t.Fatal(err)
					}
				}
				prepare()
				for _, path := range []string{headFile, ignored} {
					if info, err := os.Stat(path); err != nil {
						t.Error(err)
					} else if !info.ModTime().Equal(unchanged) {
						t.Errorf("repeat changed the modification time of %s", path)
					}
				}
			}
			tree := strings.TrimSpace(fixtureGit(t, repo.source, "rev-parse", head+"^{tree}"))
			calls := fake.devEnvCalls()
			if len(calls) != 1 || !slices.Contains(calls[0], r.layout.envProfile(tree)) {
				t.Fatalf("environment calls = %v, want the requested tree %s", calls, tree)
			}
		})
	}
}

// Moving the shared checkout would either leave reviewers on the wrong
// commit or discard the writer's edits and local commit.
func TestPrepareReviewCheckoutAtLeaseHead(t *testing.T) {
	r, _, repo := prepareFixture(t)
	head := repo.commit(t, "delivery", map[string]string{"flake.lock": "{\"delivered\":true}\n"})
	for _, role := range []string{"reviewer", "risky-change-reviewer", "spike-reviewer", "checker", "rechecker"} {
		for _, state := range []string{"dirty", "diverged", "older"} {
			t.Run(role+"/"+state, func(t *testing.T) {
				lease := testLease("attempt", head)
				lease.Role = role
				lease.WorkItem = role + "-" + state
				writer, err := r.layout.ensureWorktree(t.Context(), lease.GetWorkItem(), repo.main)
				if err != nil {
					t.Fatal(err)
				}
				file := filepath.Join(writer, "flake.lock")
				untracked := filepath.Join(writer, "untracked")
				if state != "older" {
					writeTestFile(t, file, "writer's edit\n")
				}
				if state == "dirty" {
					writeTestFile(t, untracked, "writer's untracked file\n")
				}
				if state == "diverged" {
					fixtureGit(t, writer, "commit", "-am", "local commit")
				}
				status := []string{"status", "--porcelain", "--untracked-files=all"}
				writerHead := fixtureGit(t, writer, "rev-parse", "HEAD")
				writerStatus := fixtureGit(t, writer, status...)
				writerFile := readTestFile(t, file)

				outcome := r.prepareAttempt(t.Context(), lease, prepareInput{})
				if outcome.err != nil {
					t.Fatal(outcome.err)
				}
				checkout := outcome.step.(*prepared).worktree
				if want := filepath.Join(r.layout.reviewRoot(), lease.GetWorkItem()+"-"+head); checkout != want {
					t.Fatalf("prepared checkout = %s, want %s", checkout, want)
				}
				if got := strings.TrimSpace(fixtureGit(t, checkout, "rev-parse", "HEAD")); got != head {
					t.Errorf("review HEAD = %s, want %s", got, head)
				}
				if got := readTestFile(t, filepath.Join(checkout, "flake.lock")); got != "{\"delivered\":true}\n" {
					t.Errorf("review file = %q, want the lease head's content", got)
				}
				if got := fixtureGit(t, checkout, status...); got != "" {
					t.Errorf("review checkout is dirty: %s", got)
				}
				if fixtureGit(t, writer, "rev-parse", "HEAD") != writerHead ||
					fixtureGit(t, writer, status...) != writerStatus || readTestFile(t, file) != writerFile {
					t.Error("preparation changed the writer's head, status or tracked file")
				}
				if state == "dirty" && readTestFile(t, untracked) != "writer's untracked file\n" {
					t.Error("preparation changed the writer's untracked file")
				}
			})
		}
	}
}

// breakRemote moves the fixture's remote away and returns a function that
// moves it back.
func breakRemote(t *testing.T, repo repoFixture) (restore func()) {
	t.Helper()
	away := repo.remote + ".away"
	if err := os.Rename(repo.remote, away); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Rename(away, repo.remote); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPrepareRetriesATransientFetchFailure(t *testing.T) {
	r, _, repo := prepareFixture(t)
	restore := breakRemote(t, repo)
	waits := 0
	r.layout.retryWait = func(context.Context, time.Duration) error {
		if waits++; waits == 1 {
			restore()
		}
		return nil
	}
	if outcome := r.prepareAttempt(t.Context(), testLease("attempt", repo.main), prepareInput{}); outcome.err != nil {
		t.Fatalf("prepare after a transient fetch failure = %v", outcome.err)
	}
	if waits != 1 {
		t.Fatalf("waited %d times, want once", waits)
	}
}

func TestPersistentFetchFailureEndsTheAttemptWithItsCause(t *testing.T) {
	client := &uploadClient{}
	r := testRunner(t, runnerConfig(t, client, "a-token", buildHarness(t)))
	fake := newFakeNix(t)
	r.nix = fake.run
	r.checkNix(t.Context())
	repo := testRepo(t)
	if err := r.layout.ensureMirror(t.Context(), repo.remote); err != nil {
		t.Fatal(err)
	}
	breakRemote(t, repo)
	waits := 0
	r.layout.retryWait = func(context.Context, time.Duration) error { waits++; return nil }
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{testLease("attempt", repo.main)}})
	waitForAttempts(t, r)
	uploadOnce(t, r)
	if result := onlyReport(t, r).GetResult(); result.GetOutcome() != string(measures.OutcomeFailed) {
		t.Fatalf("result = %v, want a failed attempt", result)
	}
	if waits != fetchTries-1 {
		t.Fatalf("waited %d times, want %d", waits, fetchTries-1)
	}
	// Git's own diagnostic must reach the control plane, not only the command's name.
	if log := string(client.logs); !strings.Contains(log, "git fetch") || !strings.Contains(log, "does not appear to be a git repository") {
		t.Fatalf("uploaded log = %q, want git's missing-remote diagnostic", log)
	}
}

func TestInterruptedPrepareLeavesNoLogForTheRepeat(t *testing.T) {
	client := &uploadClient{}
	r, _, repo := prepareFixture(t)
	r.cfg.Client = client
	breakRemote(t, repo)
	r.layout.retryWait = func(context.Context, time.Duration) error { return nil }
	lease := testLease("attempt", repo.main)
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
	waitForAttempts(t, r)

	// A crash after the log was written and before the failure was saved reloads
	// the attempt as waiting with a log on disk that the repeat will not match.
	a := r.attempts["attempt"]
	if err := os.WriteFile(r.layout.reports("1", "attempt").log, []byte(strings.Repeat("interrupted run\n", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	a.phase, a.result, a.logTotal, a.logAcked = waiting, nil, 0, 0
	r.mu.Unlock()
	uploadOnce(t, r)
	if len(client.logs) != 0 || a.logAcked != 0 {
		t.Fatalf("a preparing attempt uploaded %q (acked %d)", client.logs, a.logAcked)
	}

	// Prepare runs again and fails with a shorter log; the result must settle.
	outcome := r.prepareAttempt(t.Context(), lease, prepareInput{})
	r.mu.Lock()
	err := r.finishPrepare(a, outcome)
	r.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	uploadOnce(t, r)
	if result := onlyReport(t, r).GetResult(); result.GetOutcome() != string(measures.OutcomeFailed) {
		t.Fatalf("result = %v, want the failure to be reportable", result)
	}
	if strings.Contains(string(client.logs), "interrupted run") {
		t.Fatalf("uploaded log = %q, want only the repeat's cause", client.logs)
	}
}

func TestInterruptedPrepareReportsStoppedAfterLeaseExpiry(t *testing.T) {
	client := &uploadClient{}
	cfg := Config{Client: client, Root: t.TempDir(), Slots: map[string]int{"build": 1}}
	before := testRunner(t, cfg)
	before.nixReady = false
	lease := &apiv1.Lease{Kind: apitransport.KindRole, AttemptId: "attempt", WorkItem: "1", Generation: 1}
	receiveOnce(t, before, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})

	// The log made it to disk before the interrupted Prepare saved its result.
	log := before.layout.reports(lease.GetWorkItem(), lease.GetAttemptId()).log
	if err := os.MkdirAll(filepath.Dir(log), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log, []byte("prepare failed: interrupted run\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := before.db.Close(); err != nil {
		t.Fatal(err)
	}

	after := testRunner(t, cfg)
	receiveOnce(t, after, &apiv1.SyncResponse{Stop: []string{lease.GetAttemptId()}})
	uploadOnce(t, after)
	result := onlyReport(t, after).GetResult()
	if result.GetOutcome() != string(measures.OutcomeStopped) || len(client.logs) != 0 {
		t.Fatalf("result = %v, uploaded log = %q, want a stopped result and no log", result, client.logs)
	}
}

func TestInvalidLeaseIdentityStillReportsAFailure(t *testing.T) {
	r, _, repo := prepareFixture(t)
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{testLease("bad/id", repo.main)}})
	waitForAttempts(t, r)
	uploadOnce(t, r)
	if result := onlyReport(t, r).GetResult(); result.GetOutcome() != string(measures.OutcomeFailed) {
		t.Fatalf("result = %v, want a failed attempt for an invalid identity", result)
	}
}

func TestInvalidPrepareConfigurationEndsTheAttemptWithItsCause(t *testing.T) {
	r, _, repo := prepareFixture(t)
	lease := testLease("attempt", repo.main)
	lease.CommandTimeoutMillis = 0
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
	waitForAttempts(t, r)
	uploadOnce(t, r)
	if result := onlyReport(t, r).GetResult(); result.GetOutcome() != string(measures.OutcomeFailed) {
		t.Fatalf("result = %v, want a failed attempt", result)
	}
	log, err := os.ReadFile(r.layout.reports("1", "attempt").log)
	if err != nil || !strings.Contains(string(log), "command timeout") {
		t.Fatalf("log = %q (error %v), want the configuration error", log, err)
	}
}

// holdFixture is a runner whose default branch holds a shell the fake Nix
// cannot realise, with one attempt already stopped by that failure. Rechecks
// run at every opportunity.
func holdFixture(t *testing.T) (*Runner, *fakeNix, repoFixture) {
	t.Helper()
	repo := newRepo(t, true)
	cfg := runnerConfig(t, &uploadClient{}, "a-token", buildHarness(t))
	cfg.Remote = repo.remote
	r := testRunner(t, cfg)
	fake := newFakeNix(t)
	r.nix = fake.run
	r.checkNix(t.Context())
	r.recheckEvery = 0
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{testLease("attempt", repo.main)}})
	waitForAttempts(t, r)
	return r, fake, repo
}

// fixBranch commits the removal of the broken file on branch and returns the commit.
func fixBranch(t *testing.T, repo repoFixture, branch string) string {
	t.Helper()
	if branch != "main" {
		fixtureGit(t, repo.source, "checkout", "-B", branch, "main")
	}
	fixtureGit(t, repo.source, "rm", brokenFile)
	fixtureGit(t, repo.source, "commit", "-m", "repair the shell")
	fixtureGit(t, repo.source, "push", "--force", repo.remote, "HEAD:refs/heads/"+branch)
	head := strings.TrimSpace(fixtureGit(t, repo.source, "rev-parse", "HEAD"))
	if branch != "main" {
		fixtureGit(t, repo.source, "checkout", "main")
	}
	return head
}

func TestDefaultBranchFailureIsReportedWithTheSystemLabel(t *testing.T) {
	r, _, _ := holdFixture(t)
	req := requestOnce(t, r)
	if !strings.Contains(req.GetEnvironmentError(), "nix log line 100") {
		t.Fatalf("environment error = %q, want Nix's log", req.GetEnvironmentError())
	}
	if !slices.Contains(req.GetLabels(), "system/x86_64-linux") || !slices.IsSorted(req.GetLabels()) {
		t.Fatalf("labels = %v, want the sorted labels with system/x86_64-linux", req.GetLabels())
	}
}

func TestEnvironmentErrorKeepsTheLogTailAsUTF8(t *testing.T) {
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", buildHarness(t)))
	// One byte over the limit cuts the first byte of "é" and leaves its second.
	r.hold = &envHold{log: "é" + strings.Repeat("x", environmentErrorKeep-4) + "end"}
	got := requestOnce(t, r).GetEnvironmentError()
	if want := strings.Repeat("x", environmentErrorKeep-4) + "end"; got != want {
		t.Fatalf("environment error has %d bytes (valid UTF-8 %v), want the log without the split rune", len(got), utf8.ValidString(got))
	}
}

func TestRecheckAtAnUnchangedHeadCallsNoNix(t *testing.T) {
	r, fake, _ := holdFixture(t)
	before := fake.count("print-dev-env")
	r.startRecheck(t.Context())
	waitForAttempts(t, r)
	if got := fake.count("print-dev-env"); got != before {
		t.Fatalf("the recheck called print-dev-env %d times at the tree that failed", got-before)
	}
	if requestOnce(t, r).GetEnvironmentError() == "" {
		t.Fatal("the hold cleared without a realisation")
	}
	if r.held["build"] != 0 || r.rechecking {
		t.Fatalf("the recheck left build held %d, rechecking %v", r.held["build"], r.rechecking)
	}
}

func TestRecheckClearsTheHoldWhenTheDefaultBranchRealises(t *testing.T) {
	r, fake, repo := holdFixture(t)
	fixBranch(t, repo, "main")
	r.startRecheck(t.Context())
	waitForAttempts(t, r)
	if fake.count("print-dev-env") != 2 {
		t.Fatalf("print-dev-env calls = %d, want the failure and the repaired head", fake.count("print-dev-env"))
	}
	if got := requestOnce(t, r).GetEnvironmentError(); got != "" {
		t.Fatalf("environment error = %q after the default branch realised", got)
	}
}

func TestRecheckReplacesTheHoldWhenAnotherCommitFails(t *testing.T) {
	r, _, repo := holdFixture(t)
	repo.commit(t, "main", map[string]string{"another": "x\n"})
	r.startRecheck(t.Context())
	waitForAttempts(t, r)
	if requestOnce(t, r).GetEnvironmentError() == "" {
		t.Fatal("the hold cleared though the new head's shell does not realise")
	}
	r.mu.Lock()
	tree := r.hold.tree
	r.mu.Unlock()
	want := strings.TrimSpace(fixtureGit(t, repo.source, "rev-parse", "main^{tree}"))
	if tree != want {
		t.Fatalf("hold tree = %s, want the new head's %s", tree, want)
	}
}

func TestRecheckWaitsForItsInterval(t *testing.T) {
	r, fake, repo := holdFixture(t)
	fixBranch(t, repo, "main")
	r.recheckEvery = time.Hour
	r.nextRecheck = time.Now().Add(time.Hour)
	r.startRecheck(t.Context())
	waitForAttempts(t, r)
	if fake.count("print-dev-env") != 1 || requestOnce(t, r).GetEnvironmentError() == "" {
		t.Fatal("a recheck ran before its interval")
	}
}

func TestWorkItemCommitRealisingDoesNotClearTheHold(t *testing.T) {
	r, _, repo := holdFixture(t)
	branch := fixBranch(t, repo, "attempt/2")
	lease := testLease("second", branch)
	lease.WorkItem = "2"
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
	waitForAttempts(t, r)
	if starts := r.units.(*processUnits).startCount(unitPrefix + "second"); starts != 1 {
		t.Fatalf("the work item's attempt started %d times, want 1", starts)
	}
	if requestOnce(t, r).GetEnvironmentError() == "" {
		t.Fatal("a work item's shell realising cleared the default branch's hold")
	}
}

func TestRecheckUsesTheControlPlanesShell(t *testing.T) {
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", buildHarness(t)))
	fake := newFakeNix(t)
	fake.brokenShell = "default"
	r.nix = fake.run
	r.checkNix(t.Context())
	r.recheckEvery = 0
	repo := testRepo(t)
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{testLease("attempt", repo.main)}})
	waitForAttempts(t, r)
	if requestOnce(t, r).GetEnvironmentError() == "" {
		t.Fatal("the shell failing at the default branch set no hold")
	}

	// The repair changes only the shell's name, so the tree is the one that failed.
	receiveOnce(t, r, &apiv1.SyncResponse{
		Environment:          &apiv1.Environment{Shell: "working"},
		CommandTimeoutMillis: 60_000,
		ConfigCommit:         repo.main,
	})
	r.startRecheck(t.Context())
	waitForAttempts(t, r)
	if got := requestOnce(t, r).GetEnvironmentError(); got != "" {
		t.Fatalf("environment error = %q after the repaired shell realised", got)
	}
	calls := fake.devEnvCalls()
	if last := calls[len(calls)-1]; !strings.HasSuffix(last[len(last)-1], ".working") {
		t.Fatalf("the recheck evaluated %q, want the shell the control plane named", last[len(last)-1])
	}
}

func TestRecheckSucceedsFromAnEarlierRealisationOfTheTree(t *testing.T) {
	r, fake, _ := holdFixture(t)
	r.mu.Lock()
	tree := r.hold.tree
	r.mu.Unlock()
	// Another Prepare of the same tree and shell realised it after the failure.
	fake.mu.Lock()
	fake.repaired = true
	fake.mu.Unlock()
	if _, err := r.realise(t.Context(), "", tree, "default", time.Minute); err != nil {
		t.Fatal(err)
	}
	before := fake.count("print-dev-env")
	r.startRecheck(t.Context())
	waitForAttempts(t, r)
	if got := fake.count("print-dev-env"); got != before {
		t.Fatalf("the recheck called print-dev-env %d times for a realised tree", got-before)
	}
	if got := requestOnce(t, r).GetEnvironmentError(); got != "" {
		t.Fatalf("environment error = %q though the tree realised", got)
	}
}

// A recheck's answer is about the hold it started with. A newer hold, set by a
// Prepare that finished while the recheck evaluated, stands.
func TestRecheckResultDoesNotApplyToANewerHold(t *testing.T) {
	for name, repair := range map[string]bool{"success": true, "failure": false} {
		t.Run(name, func(t *testing.T) {
			r, fake, repo := holdFixture(t)
			if repair {
				fixBranch(t, repo, "main")
			} else {
				repo.commit(t, "main", map[string]string{"another": "x\n"})
			}
			gate := make(chan struct{})
			fake.mu.Lock()
			fake.gate, fake.entered = gate, make(chan struct{}, 1)
			fake.mu.Unlock()
			r.startRecheck(t.Context())
			waitFor(t, fake.entered)
			newer := &envHold{envSettings: envSettings{shell: "default", timeout: time.Minute}, tree: "newer", log: "newer failure"}
			r.mu.Lock()
			r.hold = newer
			r.mu.Unlock()
			close(gate)
			waitForAttempts(t, r)
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.hold != newer {
				t.Fatalf("hold = %+v, want the newer one untouched", r.hold)
			}
		})
	}
}

// A successful probe of an older shell cannot clear the hold after sync
// supplies a newer configuration. Repeated replies leave the probe valid.
func TestRecheckResultRequiresCurrentSettings(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("changed=%v", changed), func(t *testing.T) {
			r, fake, repo := holdFixture(t)
			head := fixBranch(t, repo, "main")
			settings := &apiv1.SyncResponse{
				Environment:          &apiv1.Environment{Shell: "default"},
				CommandTimeoutMillis: 60_000,
				ConfigCommit:         head,
			}
			receiveOnce(t, r, settings)
			gate := make(chan struct{})
			entered := make(chan struct{}, 1)
			fake.mu.Lock()
			fake.gate, fake.entered = gate, entered
			fake.mu.Unlock()
			r.startRecheck(t.Context())
			waitFor(t, entered)
			if changed {
				if err := os.MkdirAll(filepath.Join(repo.source, filepath.Dir(target.ConfigPath)), 0o755); err != nil {
					t.Fatal(err)
				}
				head = repo.commit(t, "main", map[string]string{target.ConfigPath: "[environment]\nshell = \"new\"\n"})
				settings = &apiv1.SyncResponse{
					Environment:          &apiv1.Environment{Shell: "new"},
					CommandTimeoutMillis: 60_000,
					ConfigCommit:         head,
				}
			}
			receiveOnce(t, r, settings)
			close(gate)
			waitForAttempts(t, r)
			if got := requestOnce(t, r).GetEnvironmentError(); (got != "") != changed {
				t.Fatalf("environment error = %q after the original shell realised, want hold = %v", got, changed)
			}
			if changed {
				r.startRecheck(t.Context())
				waitForAttempts(t, r)
				calls := fake.devEnvCalls()
				if last := calls[len(calls)-1]; !strings.HasSuffix(last[len(last)-1], ".new") {
					t.Fatalf("the recheck evaluated %q, want the new shell", last[len(last)-1])
				}
				if got := requestOnce(t, r).GetEnvironmentError(); got != "" {
					t.Fatalf("environment error = %q after the new shell realised", got)
				}
			}
		})
	}
}

func TestRecheckSharesOneDeadlineBetweenSyncAndEvaluation(t *testing.T) {
	r, fake, repo := holdFixture(t)
	fixBranch(t, repo, "main")
	r.mu.Lock()
	hold := r.hold
	r.mu.Unlock()
	deadline := time.Now().Add(time.Minute)
	if outcome, err := r.recheckDefaultBranch(t.Context(), hold, envSettings{shell: "default", timeout: time.Minute, commit: hold.commit}, deadline); err != nil || !outcome.realised {
		t.Fatalf("recheck = %+v, %v, want the repaired shell realised", outcome, err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	// The evaluation derives its timeout from the time the probe has left, which
	// differs from the probe's deadline by microseconds. A fresh timeout after
	// the sync would exceed it by the sync's whole duration.
	if over := fake.deadline.Sub(deadline); over > 5*time.Millisecond {
		t.Fatalf("the evaluation's deadline is %s after the probe's", over)
	}
}

func TestRecheckBacksOffWhileProbesFail(t *testing.T) {
	r, _, repo := holdFixture(t)
	r.recheckEvery = time.Second
	r.layout.retryWait = func(context.Context, time.Duration) error { return nil }
	gone := repo.remote + ".gone"
	if err := os.Rename(repo.remote, gone); err != nil {
		t.Fatal(err)
	}
	for failures := 1; failures <= 2; failures++ {
		r.nextRecheck = time.Time{}
		start := time.Now()
		r.startRecheck(t.Context())
		waitForAttempts(t, r)
		r.mu.Lock()
		got, wait := r.recheckFailures, r.nextRecheck.Sub(start)
		r.mu.Unlock()
		// The delay doubles per failure, and jitter keeps at least half of it.
		if low := (time.Second << failures) / 2; got != failures || wait < low || wait > time.Second<<failures+time.Second {
			t.Fatalf("after %d failed probes: failures %d, next probe in %s, want about %s", failures, got, wait, time.Second<<failures)
		}
	}
	if err := os.Rename(gone, repo.remote); err != nil {
		t.Fatal(err)
	}
	r.nextRecheck = time.Time{}
	r.startRecheck(t.Context())
	waitForAttempts(t, r)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.recheckFailures != 0 || r.recheckDelay() != time.Second {
		t.Fatalf("after a probe that answered: failures %d, delay %s, want the normal interval", r.recheckFailures, r.recheckDelay())
	}
}

func TestRecheckDelayIsCapped(t *testing.T) {
	r := &Runner{recheckEvery: time.Minute, recheckFailures: 500}
	for range 20 {
		if delay := r.recheckDelay(); delay > recheckMaxBackoff || delay < recheckMaxBackoff/2 {
			t.Fatalf("delay = %s, want within [%s, %s]", delay, recheckMaxBackoff/2, recheckMaxBackoff)
		}
	}
}

// A merge can make the shell the failed lease named usable and select another.
// Settings read from an older configuration say nothing about the new head, so
// recovery waits for the settings of the head's own configuration.
func TestRecheckWaitsForSettingsOfTheHeadsConfiguration(t *testing.T) {
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", buildHarness(t)))
	fake := newFakeNix(t)
	fake.brokenShell = "old"
	r.nix = fake.run
	r.checkNix(t.Context())
	r.recheckEvery = 0
	repo := testRepo(t)
	lease := testLease("attempt", repo.main)
	lease.Environment.Shell = "old"
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
	waitForAttempts(t, r)
	if requestOnce(t, r).GetEnvironmentError() == "" {
		t.Fatal("the shell failing at the default branch set no hold")
	}
	if err := os.MkdirAll(filepath.Join(repo.source, filepath.Dir(target.ConfigPath)), 0o755); err != nil {
		t.Fatal(err)
	}
	head := repo.commit(t, "main", map[string]string{target.ConfigPath: "[environment]\nshell = \"new\"\n"})
	calls := fake.count("print-dev-env")
	probe := func() {
		t.Helper()
		r.nextRecheck = time.Time{}
		r.startRecheck(t.Context())
		waitForAttempts(t, r)
	}

	probe() // the lease's configuration is not the head's
	receiveOnce(t, r, &apiv1.SyncResponse{
		Environment:          &apiv1.Environment{Shell: "working"},
		CommandTimeoutMillis: 60_000,
		ConfigCommit:         repo.main,
	})
	probe() // nor is the control plane's, yet
	if fake.count("print-dev-env") != calls || requestOnce(t, r).GetEnvironmentError() == "" {
		t.Fatalf("a probe applied settings of a configuration other than the head's: %d Nix calls", fake.count("print-dev-env")-calls)
	}

	receiveOnce(t, r, &apiv1.SyncResponse{
		Environment:          &apiv1.Environment{Shell: "new"},
		CommandTimeoutMillis: 60_000,
		ConfigCommit:         head,
	})
	probe()
	if got := requestOnce(t, r).GetEnvironmentError(); got != "" {
		t.Fatalf("environment error = %q after the head's shell realised", got)
	}
	devEnv := fake.devEnvCalls()
	if last := devEnv[len(devEnv)-1]; !strings.HasSuffix(last[len(last)-1], ".new") {
		t.Fatalf("the recheck evaluated %q, want the head's shell", last[len(last)-1])
	}
}

// A repaired head with a rejected configuration uses the last valid settings
// once the control plane has confirmed that particular rejection.
func TestRecheckUsesLastValidSettingsAtRejectedHead(t *testing.T) {
	r, fake, repo := holdFixture(t)
	if err := os.MkdirAll(filepath.Join(repo.source, filepath.Dir(target.ConfigPath)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo.source, brokenFile)); err != nil {
		t.Fatal(err)
	}
	head := repo.commit(t, "main", map[string]string{target.ConfigPath: "unknown = true\n"})
	settings := &apiv1.SyncResponse{
		Environment:          &apiv1.Environment{Shell: "default"},
		CommandTimeoutMillis: 60_000,
		ConfigCommit:         repo.main,
	}
	receiveOnce(t, r, settings)
	r.startRecheck(t.Context())
	waitForAttempts(t, r)
	if fake.count("print-dev-env") != 1 || requestOnce(t, r).GetEnvironmentError() == "" {
		t.Fatal("a probe used the last valid settings before the control plane had rejected the head's configuration")
	}

	settings.RejectedConfigCommit = head
	receiveOnce(t, r, settings)
	r.startRecheck(t.Context())
	waitForAttempts(t, r)
	if got := fake.count("print-dev-env"); got != 2 {
		t.Fatalf("print-dev-env called %d times, want the initial failure and the repaired head", got)
	}
	if got := requestOnce(t, r).GetEnvironmentError(); got != "" {
		t.Fatalf("environment error = %q after the repaired shell realised under the last valid configuration", got)
	}
}

// A probe can fetch a commit that raises commands.timeout before the control
// plane has recorded it and time out under the old limit. The longer limit is
// grounds to evaluate the same tree again.
func TestRecheckRetriesAnUnchangedTreeUnderALongerTimeout(t *testing.T) {
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", buildHarness(t)))
	fake := newFakeNix(t)
	fake.hang = true
	r.nix = fake.run
	r.checkNix(t.Context())
	r.recheckEvery = 0
	repo := testRepo(t)
	lease := testLease("attempt", repo.main)
	lease.CommandTimeoutMillis = stalledNixTimeout.Milliseconds()
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
	waitForAttempts(t, r)
	requireStalledNix(t, fake)
	if got := requestOnce(t, r).GetEnvironmentError(); !strings.Contains(got, "commands.timeout") {
		t.Fatalf("environment error = %q, want the timeout", got)
	}
	fake.hang = false
	calls := fake.count("print-dev-env")

	r.startRecheck(t.Context())
	waitForAttempts(t, r)
	if fake.count("print-dev-env") != calls || requestOnce(t, r).GetEnvironmentError() == "" {
		t.Fatal("a probe under the timeout that failed evaluated the tree again")
	}

	receiveOnce(t, r, &apiv1.SyncResponse{
		Environment:          &apiv1.Environment{Shell: "default"},
		CommandTimeoutMillis: 60_000,
		ConfigCommit:         repo.main,
	})
	r.nextRecheck = time.Time{}
	r.startRecheck(t.Context())
	waitForAttempts(t, r)
	if got := requestOnce(t, r).GetEnvironmentError(); got != "" {
		t.Fatalf("environment error = %q after the longer timeout let the shell realise", got)
	}
}
