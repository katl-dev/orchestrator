package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/runner/sandbox"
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
		"PATH": fake.vars["PATH"], "SHELL_VAR": "from the shell", "ADAPTER_VAR": "adapter", "TEST_CACHE": "/cache",
		"HOME": "/home/agent", "USER": "agent", "LOGNAME": "agent", "LANG": "C.UTF-8", "TZ": "UTC",
		"TMPDIR": "/tmp", "TERM": "dumb", "NIX_BUILD_TOP": "/tmp",
		"SSL_CERT_FILE": "/etc/ssl/certs/ca-certificates.crt", "NIX_SSL_CERT_FILE": "/etc/ssl/certs/ca-certificates.crt",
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
	tree, err := r.commitTree(ctx, repo.main)
	if err != nil {
		t.Fatal(err)
	}
	first, err := r.realise(ctx, tree, "default", time.Minute)
	if err != nil || fake.count("print-dev-env") != 1 {
		t.Fatalf("first realisation = %v, %d Nix calls (error %v)", first.ID, fake.count("print-dev-env"), err)
	}

	reload := func(description string, wantCalls int) sandbox.Env {
		t.Helper()
		env, err := r.reload(ctx, lease, worktree)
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
	if _, err := r.reload(ctx, lease, worktree); !errors.As(err, &envErr) || !strings.Contains(envErr.log, "flake.lock") {
		t.Fatalf("reload without flake.lock = %v, want an environment error about the lock", err)
	}
	if got := fake.count("print-dev-env"); got != 3 {
		t.Fatalf("reload without flake.lock called Nix, total %d, want 3", got)
	}
}

func TestShellFailingAtDefaultBranchCommitStartsNoAttempt(t *testing.T) {
	repo := newRepo(t, true)
	cfg := runnerConfig(t, &uploadClient{}, "a-token", buildHarness(t))
	cfg.Remote = repo.remote
	r := testRunner(t, cfg)
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{testLease("attempt", repo.main)}})
	waitForAttempts(t, r)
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
	if slots := r.request().GetFreeSlots(); slots["agent"] != 1 || slots["build"] != 1 {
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
	if slots := r.request().GetFreeSlots(); slots["agent"] != 1 || slots["build"] != 1 {
		t.Fatalf("slots after the failure = %v, want everything free", slots)
	}
}

func TestRealisationIsBoundedByTheCommandTimeout(t *testing.T) {
	r, fake, repo := prepareFixture(t)
	fake.hang = true
	tree, err := r.commitTree(t.Context(), repo.main)
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.realise(t.Context(), tree, "default", 50*time.Millisecond)
	var envErr *envError
	if !errors.As(err, &envErr) || !strings.Contains(envErr.log, "commands.timeout") {
		t.Fatalf("realisation under a stalled Nix = %v, want an environment error naming commands.timeout", err)
	}
}

func TestDefaultBranchTimeoutReportsEnvironmentError(t *testing.T) {
	r, fake, repo := prepareFixture(t)
	fake.hang = true
	lease := testLease("attempt", repo.main)
	lease.CommandTimeoutMillis = 1000
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
	waitForAttempts(t, r)
	uploadOnce(t, r)
	result := onlyReport(t, r).GetResult()
	if result.GetOutcome() != string(measures.OutcomeStopped) || !strings.Contains(result.GetEnvironmentError(), "commands.timeout") {
		t.Fatalf("result = %v, want a stopped attempt reporting the default branch's Nix timeout", result)
	}
}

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
			if slots := r.request().GetFreeSlots(); slots["agent"] != 0 || slots["build"] != 0 {
				t.Fatalf("slots = %v, want none while Nix is misconfigured", slots)
			}
			fake.config = nixConfigOK
			r.checkNix(t.Context())
			if slots := r.request().GetFreeSlots(); slots["agent"] != 1 || slots["build"] != 1 {
				t.Fatalf("slots = %v, want one of each once the configuration passes", slots)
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
		unit, err := r.commandUnit(lease, profile, []string{"/bin/sh", "-c", "true"}, env)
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
	if _, err := r.commandUnit(lease, sandbox.Agent, []string{"true"}, env); err == nil {
		t.Error("the agent profile started a command unit")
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
	if _, err := r.prepareLaunch(testLease("attempt", testRepo(t).main)); err != nil {
		t.Fatal(err)
	}
	if len(specs) != 1 || specs[0].LaunchPath != "/launch" || specs[0].LaunchDir != r.layout.roleDir("test", "implementer") {
		t.Fatalf("adapter specs = %+v, want the role folder and /launch", specs)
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
	if outcome := r.prepareAttempt(t.Context(), testLease("attempt", repo.main)); outcome.err != nil {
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
	outcome := r.prepareAttempt(t.Context(), lease)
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
	lease := &apiv1.Lease{AttemptId: "attempt", WorkItem: "1", Generation: 1}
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
