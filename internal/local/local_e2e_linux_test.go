package local

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	"github.com/katl-dev/orchestrator/agent/fake/replaytest"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/runner"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/target"
)

const localTestTarget = `[commands]
check = ["true"]
timeout = "1m"
[environment]
shell = "default"
[priority]
field = "Priority"
options = ["p0"]
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
area_prefix = "area/"
[scope]
milestone = "next"
`

const checkerResult = `{"checks":[{"finding":"1","holds":"yes","reason":"The checkout confirms the finding.","origin":"change","trigger":"ordinary","consequence":"wrong_result","confirmed":[],"duplicate":null,"group":null}]}`

type localServices struct {
	store  *controlplane.Store
	leases *controlplane.Leases
}

// A broken socket or startup configuration must prevent the fixture from
// recording a successful result through the same assembly used by the CLI.
func TestLocalCompletesAttempt(t *testing.T) {
	fixture := newLocalFixture(t, false)
	services, _ := fixture.start(t)
	attempt := fixture.grant(t, services)
	fixture.checkResult(t, services.store, attempt)
}

// Reject shutdown that stops the unit, a restart with a different runner
// identity, and a launch of a new unit in place of adoption.
func TestLocalAdoptsAttemptAfterRestart(t *testing.T) {
	fixture := newLocalFixture(t, true)
	services, stop := fixture.start(t)
	attempt := fixture.grant(t, services)
	if attempt.State != measures.StateOpen {
		t.Fatalf("paused attempt = %+v, want open", attempt)
	}
	unit := "seter-attempt-" + attempt.ID + ".service"
	localWait(t, "paused harness to write its first event", func() bool {
		record, err := services.store.Attempt(t.Context(), attempt.ID)
		if err != nil || record.State != measures.StateOpen {
			log, _ := services.store.AttemptLog(t.Context(), attempt.ID)
			t.Fatalf("paused attempt = %+v, want open: %v\n%s", record, err, log)
		}
		events, err := services.store.AttemptEvents(t.Context(), attempt.ID)
		if err != nil {
			t.Fatal(err)
		}
		return len(events) == 1
	})

	stop()
	state := unitState(t, unit)
	if !strings.Contains(state, "ActiveState=active\n") {
		t.Fatalf("unit after local shutdown = %q, want active", state)
	}
	replaytest.Write(t, fixture.release, nil, 0o600)
	localWait(t, "unit to finish while local mode is stopped", func() bool {
		return strings.Contains(unitState(t, unit), "Result=success\n")
	})

	restarted, _ := fixture.start(t)
	fixture.checkResult(t, restarted.store, attempt)
}

type localFixture struct {
	env            environment
	deps           dependencies
	head           string
	runnerName     string
	units, release string
}

func newLocalFixture(t *testing.T, pause bool) localFixture {
	t.Helper()
	work := t.TempDir()
	// Leave enough room for Unix socket names even in long checkout paths.
	runtimeDir, err := os.MkdirTemp("/tmp", "seter-local-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtimeDir) })
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// The runner makes the trusted checkout read-only.
		if err := runner.RemoveTree(ctx, work); err != nil {
			t.Errorf("remove local fixture: %v", err)
		}
	})

	bin := filepath.Join(work, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	replaytest.Write(t, filepath.Join(bin, "machine"), replaytest.Build(t, "./internal/testdata/machine"), 0o700)
	harnessBin := filepath.Join(bin, "fake-harness")
	replaytest.Write(t, harnessBin, replaytest.Build(t, "../../agent/fake/cmd/fake-harness"), 0o700)
	for _, tool := range []string{"nix", "systemd-run", "systemctl"} {
		if err := os.Symlink("machine", filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	toolsEnv, shellPath, closure := localShell(t)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("LOCAL_TEST_NIX_CLOSURE", strings.Join(closure, "\n"))
	t.Setenv("LOCAL_TEST_SHELL_PATH", shellPath)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	units := filepath.Join(work, "units")
	if err := os.Mkdir(units, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOCAL_TEST_UNITS", units)
	t.Cleanup(func() {
		names, err := filepath.Glob(filepath.Join(units, "*.service"))
		if err != nil {
			t.Error(err)
		}
		for _, name := range names {
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			out, err := exec.CommandContext(ctx, "systemctl", "--user", "stop", filepath.Base(name)).CombinedOutput()
			cancel()
			if err != nil {
				t.Errorf("clean up unit %s: %v\n%s", name, err, out)
			}
		}
	})

	remote, head := localRepository(t)
	server := localGitHub(t, head)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(work, "agents.toml")
	replaytest.Write(t, config, []byte("[models]\n\"fake/local\" = \"local-model\"\n"), 0o600)
	ca := filepath.Join(work, "ca.crt")
	replaytest.Write(t, ca, nil, 0o600)
	runnerName, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	env := environment{
		"XDG_RUNTIME_DIR":              runtimeDir,
		"XDG_DATA_HOME":                filepath.Join(work, "data"),
		"XDG_CACHE_HOME":               filepath.Join(work, "cache"),
		"SETER_REPOSITORY":             "o/r",
		"SETER_METRICS_ADDR":           "127.0.0.1:0",
		"SETER_GITHUB_APP_ID":          "42",
		"SETER_GITHUB_APP_PRIVATE_KEY": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
		"SETER_RUNNER_REMOTE":          remote,
		"SETER_RUNNER_SLOTS":           "agent=1,build=1",
		"SETER_RUNNER_AGENT_CONFIG":    config,
		"SETER_RUNNER_BWRAP":           filepath.Join(bin, "bwrap"),
		"SETER_RUNNER_PASTA":           filepath.Join(bin, "pasta"),
		"SETER_RUNNER_CA_BUNDLE":       ca,
		"SETER_RUNNER_ENV":             toolsEnv,
	}
	script := "{\"Kind\":\"session\",\"Session\":\"local-test\"}\n" +
		`{"Kind":"result","Result":` + checkerResult + "}\n" +
		"{\"Kind\":\"end\",\"End\":\"done\"}\n"
	harness := fake.New(harnessBin, []byte(script))
	release := filepath.Join(work, "release")
	if pause {
		harness = harness.WithPause(1, release)
	}
	deps := dependencies{
		githubBaseURL: server.URL,
		harnesses: func(func(string) string) (map[string]agent.Harness, error) {
			return map[string]agent.Harness{"fake": harness}, nil
		},
	}
	if err := execute(t.Context(), []string{"store", "init"}, maps.Clone(env), slog.Default(), deps); err != nil {
		t.Fatal(err)
	}
	return localFixture{env: env, deps: deps, head: head, runnerName: runnerName, units: units, release: release}
}

func (f localFixture) start(t *testing.T) (localServices, func()) {
	t.Helper()
	ready, done := make(chan localServices, 1), make(chan struct{})
	deps := f.deps
	deps.onReady = func(store *controlplane.Store, leases *controlplane.Leases) {
		ready <- localServices{store, leases}
	}
	ctx, cancel := context.WithCancel(t.Context())
	var runErr error
	go func() {
		defer close(done)
		runErr = execute(ctx, nil, maps.Clone(f.env), slog.Default(), deps)
	}()
	stop := func() {
		t.Helper()
		cancel()
		select {
		case <-done:
			if runErr != nil {
				t.Fatalf("local command: %v", runErr)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("local command did not stop")
		}
	}
	t.Cleanup(stop)
	select {
	case services := <-ready:
		return services, stop
	case <-done:
		t.Fatalf("local command exited before store readiness: %v", runErr)
	case <-time.After(15 * time.Second):
		t.Fatal("local command did not reach store readiness")
	}
	return localServices{}, stop
}

func (f localFixture) grant(t *testing.T, services localServices) controlplane.AttemptRecord {
	t.Helper()
	job := controlplane.Job{
		Grant:         controlplane.Grant{WorkItem: "1", Role: "checker", Profile: "fake/local/default", StartHead: f.head},
		Slots:         map[string]int{"agent": 1},
		Brief:         "Check the one finding.",
		ResultContext: &controlplane.ResultContext{Elsewhere: [][]field.Location{nil}},
	}
	var attempt controlplane.AttemptRecord
	localWait(t, "local runner to lease the checker job over the socket", func() bool {
		attempts, err := services.store.Attempts(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(attempts) != 0 {
			attempt = attempts[0]
			return true
		}
		// There is no admitted WorkItem, so its controller may withdraw
		// demand before the runner syncs. Post again until a grant exists.
		if err := services.leases.Want(job); err != nil {
			t.Fatal(err)
		}
		return false
	})
	if attempt.Runner != f.runnerName || attempt.Role != "checker" {
		t.Fatalf("grant = %+v, want checker on %s", attempt, f.runnerName)
	}
	return attempt
}

func (f localFixture) checkResult(t *testing.T, store *controlplane.Store, previous controlplane.AttemptRecord) {
	t.Helper()
	localWait(t, "the same attempt to end", func() bool {
		attempts, err := store.Attempts(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(attempts) != 1 || attempts[0].ID != previous.ID ||
			attempts[0].Generation != previous.Generation || attempts[0].Runner != previous.Runner {
			t.Fatalf("attempts = %+v, want only the original grant %+v", attempts, previous.Grant)
		}
		attempt := attempts[0]
		if attempt.State == measures.StateOpen {
			return false
		}
		if attempt.State != measures.StateEnded || attempt.Outcome != measures.OutcomeDone ||
			string(attempt.Result) != checkerResult {
			log, _ := store.AttemptLog(t.Context(), attempt.ID)
			t.Fatalf("attempt = %+v, result = %s, want ended with the checker result\n%s", attempt, attempt.Result, log)
		}
		return true
	})
	starts, err := filepath.Glob(filepath.Join(f.units, "seter-attempt-*.service.start-*"))
	if err != nil || len(starts) != 1 || !strings.HasPrefix(filepath.Base(starts[0]), "seter-attempt-"+previous.ID+".service.start-") {
		t.Fatalf("attempt unit starts = %v, want one for %s: %v", starts, previous.ID, err)
	}
}

func unitState(t *testing.T, unit string) string {
	t.Helper()
	return localCommand(t, "", "systemctl", "--user", "show", unit)
}

func localWait(t *testing.T, what string, observed func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for !observed() {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", what)
		case <-tick.C:
		}
	}
}

func localCommand(t *testing.T, dir, command string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", command, args, err, out)
	}
	return string(out)
}

// Deliberate duplication: shellFixture in runner/fixtures_test.go derives a
// fake shell closure from pinned tools. Share it if both suites share a Nix fixture.
func localShell(t *testing.T) (env, path string, closure []string) {
	t.Helper()
	var dirs []string
	for _, name := range []string{"env", "bash"} {
		tool, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		resolved, err := filepath.EvalSymlinks(tool)
		if err != nil {
			t.Fatal(err)
		}
		if name == "env" {
			env = resolved
		}
		dirs = append(dirs, filepath.Dir(resolved))
		for _, p := range []string{tool, resolved} {
			root := sandbox.StoreRoot(p)
			if root == "" {
				t.Fatalf("%s is outside the Nix store. Run from the development shell.", p)
			}
			if !slices.Contains(closure, root) {
				closure = append(closure, root)
			}
		}
	}
	slices.Sort(closure)
	return env, strings.Join(dirs, string(os.PathListSeparator)), closure
}

func localRepository(t *testing.T) (string, string) {
	t.Helper()
	repo := t.TempDir()
	localCommand(t, repo, "git", "init", "--initial-branch=main", "--object-format=sha256")
	replaytest.Write(t, filepath.Join(repo, "flake.nix"), []byte("{ outputs = _: {}; }\n"), 0o600)
	replaytest.Write(t, filepath.Join(repo, "flake.lock"), []byte("{}\n"), 0o600)
	path := filepath.Join(repo, target.ConfigPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	replaytest.Write(t, path, []byte(localTestTarget), 0o600)
	localCommand(t, repo, "git", "add", ".")
	localCommand(t, repo, "git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-m", "Fixture")
	return repo, strings.TrimSpace(localCommand(t, repo, "git", "rev-parse", "HEAD"))
}

func localGitHub(t *testing.T, head string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var response any
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/o/r/installation":
			response = map[string]int{"id": 123}
		case r.Method == "GET" && r.URL.Path == "/app":
			response = map[string]any{"id": 42, "slug": "seter"}
		case r.Method == "GET" && r.URL.Path == "/users/seter[bot]":
			response = map[string]int{"id": 99}
		case r.Method == "POST" && r.URL.Path == "/app/installations/123/access_tokens":
			response = map[string]any{"token": "local-test-token", "expires_at": time.Now().Add(time.Hour)}
		case r.Method == "POST" && r.URL.Path == "/repos/o/r/issues":
			// Scope attempts to open its control issue on a new store.
			// The read-only fixture keeps the repository empty.
			var issue struct{ Title string }
			if err := json.NewDecoder(r.Body).Decode(&issue); err != nil || issue.Title != "seter control issue" {
				t.Errorf("unexpected issue create %q: %v", issue.Title, err)
			}
			w.WriteHeader(http.StatusForbidden)
			return
		case r.Method == "POST" && r.URL.Path == "/graphql":
			var request struct {
				Query     string
				Variables struct{ Path string }
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode GraphQL: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			repo := map[string]any{}
			switch {
			case strings.HasPrefix(request.Query, "query Issues("):
				repo["issues"] = map[string]any{"nodes": []any{}}
			case strings.HasPrefix(request.Query, "query PRs("):
				repo["pullRequests"] = map[string]any{"nodes": []any{}}
			case strings.HasPrefix(request.Query, "query TargetConfig(") && request.Variables.Path == target.ConfigPath:
				repo["issueFields"] = map[string]any{"nodes": []any{map[string]any{
					"__typename":     "IssueFieldSingleSelect",
					"id":             "priority",
					"fullDatabaseId": "1",
					"name":           "Priority",
					"options":        []map[string]string{{"name": "p0"}},
				}}}
				repo["defaultBranchRef"] = map[string]any{"target": map[string]any{
					"oid":  head,
					"file": map[string]any{"object": map[string]string{"text": localTestTarget}},
				}}
			default:
				t.Errorf("unexpected GraphQL query %s", request.Query)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			response = map[string]any{"data": map[string]any{"repository": repo}}
		default:
			t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(response); err != nil && r.Context().Err() == nil {
			t.Errorf("write GitHub response: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	return server
}
