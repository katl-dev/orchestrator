package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/runner/sandbox"
)

func TestMain(m *testing.M) {
	code := m.Run()
	if harnessExecutablePath != "" {
		_ = os.RemoveAll(filepath.Dir(harnessExecutablePath))
	}
	for _, repo := range repoTemplates {
		_ = os.RemoveAll(filepath.Dir(repo.source))
	}
	os.Exit(code)
}

var (
	leaseTemplateMu sync.Mutex
	leaseTemplate   []byte
)

func leaseStoreTemplate(t *testing.T) []byte {
	t.Helper()
	leaseTemplateMu.Lock()
	defer leaseTemplateMu.Unlock()
	if leaseTemplate != nil {
		return leaseTemplate
	}
	path := filepath.Join(t.TempDir(), "template.db")
	// Init closes the database. Copying only the main file requires that
	// there be no outstanding WAL content.
	if _, err := controlplane.Init(t.Context(), path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	wal, err := os.Stat(path + "-wal")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err == nil && wal.Size() != 0 {
		t.Fatal("lease store template has a non-empty WAL after Init")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	leaseTemplate = data
	return leaseTemplate
}

// repoFixture is a target repository on disk: a bare remote the runner mirrors
// and a working copy the test commits from.
type repoFixture struct {
	remote, source string
	main           string
}

const fixtureFlake = "{ outputs = _: { }; }\n"

var (
	repoTemplatesMu sync.Mutex
	repoTemplates   = map[bool]repoFixture{}
)

// newRepo makes a repository whose main holds a flake, its lock and a
// .gitignore. A broken main holds a file that the fake Nix cannot realise.
func newRepo(t *testing.T, brokenMain bool) repoFixture {
	t.Helper()
	parent := t.TempDir()
	prepareFixtureCleanup(t)
	template := repoTemplate(t, brokenMain)
	// Fixture pushes pass the remote explicitly, so neither repository
	// stores a path that would point back to the template after copying.
	if err := os.CopyFS(parent, os.DirFS(filepath.Dir(template.source))); err != nil {
		t.Fatal(err)
	}
	return repoFixture{
		remote: filepath.Join(parent, filepath.Base(template.remote)),
		source: filepath.Join(parent, filepath.Base(template.source)),
		main:   template.main,
	}
}

func repoTemplate(t *testing.T, brokenMain bool) repoFixture {
	t.Helper()
	repoTemplatesMu.Lock()
	defer repoTemplatesMu.Unlock()
	if f, ok := repoTemplates[brokenMain]; ok {
		return f
	}
	parent, err := os.MkdirTemp("", "seter-test-repo-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, ok := repoTemplates[brokenMain]; !ok {
			_ = os.RemoveAll(parent)
		}
	}()
	f := buildRepoTemplate(t, parent, brokenMain)
	repoTemplates[brokenMain] = f
	return f
}

func buildRepoTemplate(t *testing.T, parent string, brokenMain bool) repoFixture {
	t.Helper()
	f := repoFixture{remote: filepath.Join(parent, "remote.git"), source: filepath.Join(parent, "source")}
	fixtureGit(t, parent, "init", "--bare", "--initial-branch=main", "--object-format=sha256", f.remote)
	fixtureGit(t, parent, "init", "--initial-branch=main", "--object-format=sha256", f.source)
	files := map[string]string{
		"flake.nix":      fixtureFlake,
		"flake.lock":     "{}\n",
		".gitignore":     "ignored/\n",
		".gitattributes": "flake.nix export-ignore\n",
	}
	if brokenMain {
		files[brokenFile] = "broken\n"
	}
	f.main = f.commit(t, "main", files)
	return f
}

const brokenFile = "BROKEN"

// commit writes files over the working copy and commits them to branch, which
// it creates from main when absent, and pushes it. It returns the commit.
func (f repoFixture) commit(t *testing.T, branch string, files map[string]string) string {
	t.Helper()
	if branch != "main" {
		fixtureGit(t, f.source, "checkout", "-B", branch, "main")
	}
	head := f.commitCurrent(t, branch, files)
	if branch != "main" {
		fixtureGit(t, f.source, "checkout", "main")
	}
	return head
}

func (f repoFixture) commitCurrent(t *testing.T, branch string, files map[string]string) string {
	t.Helper()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(f.source, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fixtureGit(t, f.source, "add", "-A")
	fixtureGit(t, f.source, "commit", "-m", "fixture")
	fixtureGit(t, f.source, "push", "--force", f.remote, "HEAD:refs/heads/"+branch)
	return strings.TrimSpace(fixtureGit(t, f.source, "rev-parse", "HEAD"))
}

var (
	reposMu sync.Mutex
	repos   = map[*testing.T]repoFixture{}
)

// testRepo is the one repository of a test, shared by its runners and leases.
func testRepo(t *testing.T) repoFixture {
	t.Helper()
	reposMu.Lock()
	defer reposMu.Unlock()
	if f, ok := repos[t]; ok {
		return f
	}
	f := newRepo(t, false)
	repos[t] = f
	t.Cleanup(func() {
		reposMu.Lock()
		defer reposMu.Unlock()
		delete(repos, t)
	})
	return f
}

// Writing through a copy must affect neither an existing fixture nor the
// template used to create a later fixture.
func TestFixtureCopiesAreIsolated(t *testing.T) {
	first := newRepo(t, false)
	second := newRepo(t, false)
	original := first.main
	first.commit(t, "main", map[string]string{"flake.nix": fixtureFlake + "# edited\n"})
	third := newRepo(t, false)
	for _, repo := range []repoFixture{second, third} {
		for _, dir := range []string{repo.remote, repo.source} {
			if head := strings.TrimSpace(fixtureGit(t, dir, "rev-parse", "refs/heads/main")); head != original {
				t.Errorf("%s main = %s, want %s", dir, head, original)
			}
		}
		// Git updates refs by replacing files. An in-place write to a
		// tracked file also exposes copies made with hardlinks.
		path := filepath.Join(repo.source, "flake.nix")
		if data, err := os.ReadFile(path); err != nil || string(data) != fixtureFlake {
			t.Errorf("read %s = %q, %v, want %q", path, data, err, fixtureFlake)
		}
	}

	firstSystem := startLeaseSystem(t)
	secondSystem := startLeaseSystem(t)
	ctx := t.Context()
	key := controlplane.Key{Kind: controlplane.WorkItem, ID: "1"}
	change := controlplane.Change{Phase: "ready", Cause: "fixture"}
	if changed, err := firstSystem.store.Write(ctx, key, change); err != nil || !changed {
		t.Fatalf("write to first store = %t, %v, want a new resource", changed, err)
	}
	// Close the writer so its WAL is checkpointed before checking the copies.
	if err := firstSystem.store.Close(); err != nil {
		t.Fatal(err)
	}
	thirdSystem := startLeaseSystem(t)
	for _, sys := range []*leaseTestSystem{secondSystem, thirdSystem} {
		if got, err := sys.store.Get(ctx, key); err != nil || got.Revision != 0 {
			t.Errorf("resource in %s = %+v, %v, want absent", sys.path, got, err)
		}
	}
}

// fakeNix stands in for the nix command. It records each call, realises a shell
// by linking the profile to a store path of the fixture, and fails on a source
// that holds brokenFile with a long log.
// Deliberate duplication: internal/local/internal/testdata/machine models the
// same healthy commands. Share the responses if both suites use one executable.
type fakeNix struct {
	mu      sync.Mutex
	calls   [][]string
	sources [][]string
	config  string
	hang    bool
	// brokenShell names a shell that fails to realise at any tree. repaired
	// makes brokenFile harmless.
	brokenShell string
	repaired    bool
	// entered and gate stop an evaluation until the test closes gate.
	entered  chan struct{}
	gate     chan struct{}
	deadline time.Time

	id      string
	vars    map[string]string
	closure []string
}

const nixConfigOK = `{"sandbox":{"value":true},"accept-flake-config":{"value":false},"system":{"value":"x86_64-linux"}}`

// shellFixture builds a shell from store paths that the test can see: the
// store root of the host's env and bash.
// Deliberate duplication: localShell in internal/local/local_e2e_linux_test.go
// does the same. Share it if both suites share a Nix fixture.
func shellFixture(t *testing.T) (id, path string, closure []string) {
	t.Helper()
	var dirs []string
	for _, name := range []string{"env", "bash"} {
		tool, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		target, err := filepath.EvalSymlinks(tool)
		if err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, filepath.Dir(tool))
		for _, p := range []string{tool, target} {
			root := sandbox.StoreRoot(p)
			if root == "" {
				t.Fatalf("%s is outside the Nix store; run from the development shell", p)
			}
			if !slices.Contains(closure, root) {
				closure = append(closure, root)
			}
		}
	}
	slices.Sort(closure)
	return closure[0], strings.Join(dirs, ":"), closure
}

func newFakeNix(t *testing.T) *fakeNix {
	t.Helper()
	id, path, closure := shellFixture(t)
	return &fakeNix{
		config:  nixConfigOK,
		id:      id,
		closure: closure,
		vars:    map[string]string{"PATH": path, "SHELL_VAR": "from the shell"},
	}
}

func (f *fakeNix) count(subcommand string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, call := range f.calls {
		if call[0] == subcommand {
			n++
		}
	}
	return n
}

func (f *fakeNix) devEnvCalls() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var calls [][]string
	for _, call := range f.calls {
		if call[0] == "print-dev-env" {
			calls = append(calls, call)
		}
	}
	return calls
}

func (f *fakeNix) lastSource() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sources[len(f.sources)-1]
}

func (f *fakeNix) run(ctx context.Context, args []string, log io.Writer) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, slices.Clone(args))
	f.mu.Unlock()
	switch args[0] {
	case "--version":
		return []byte("nix (Nix) test\n"), nil
	case "config":
		return []byte(f.config), nil
	case "path-info":
		roots := args[2:]
		if slices.Contains(roots, f.id) {
			return []byte(strings.Join(f.closure, "\n") + "\n"), nil
		}
		return []byte(strings.Join(roots, "\n") + "\n"), nil
	case "print-dev-env":
		return f.devEnv(ctx, args, log)
	}
	return nil, fmt.Errorf("unexpected nix %v", args)
}

func (f *fakeNix) devEnv(ctx context.Context, args []string, log io.Writer) ([]byte, error) {
	if f.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	f.mu.Lock()
	f.deadline, _ = ctx.Deadline()
	gate, entered := f.gate, f.entered
	f.mu.Unlock()
	if gate != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	profile := args[slices.Index(args, "--profile")+1]
	installable, err := url.Parse(args[len(args)-1])
	if err != nil {
		return nil, err
	}
	var files []string
	_ = filepath.WalkDir(installable.Path, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(installable.Path, path)
			files = append(files, rel)
		}
		return nil
	})
	slices.Sort(files)
	f.mu.Lock()
	f.sources = append(f.sources, files)
	f.mu.Unlock()
	f.mu.Lock()
	broken := !f.repaired
	shellBroken := f.brokenShell != "" && strings.HasSuffix(installable.Fragment, "."+f.brokenShell)
	f.mu.Unlock()
	_, statErr := os.Stat(filepath.Join(installable.Path, brokenFile))
	if (statErr == nil && broken) || shellBroken {
		for i := 1; i <= 100; i++ {
			_, _ = fmt.Fprintf(log, "nix log line %d\n", i)
		}
		return nil, errors.New("exit status 1")
	}
	_ = os.Remove(profile)
	if err := os.Symlink(f.id, profile); err != nil {
		return nil, err
	}
	variables := map[string]any{}
	for name, value := range f.vars {
		variables[name] = map[string]any{"type": "exported", "value": value}
	}
	// Use the design's list as input, so omitting a name from the runner's
	// filter leaves that variable visible in the resulting unit.
	for _, name := range []string{
		"HOME",
		"TMPDIR",
		"TEMP",
		"TMP",
		"TEMPDIR",
		"NIX_BUILD_TOP",
		"PWD",
		"OLDPWD",
		"SHLVL",
		"TERM",
		"SHELL",
		"out",
		"outputs",
		"NIX_LOG_FD",
		"builder",
	} {
		variables[name] = map[string]any{"type": "exported", "value": "/build"}
	}
	variables["NOT_EXPORTED"] = map[string]any{"type": "var", "value": "x"}
	variables["AN_ARRAY"] = map[string]any{"type": "array", "value": []string{"x"}}
	return json.Marshal(map[string]any{"variables": variables})
}

// testLease is a lease for the work item whose worktree starts at commit.
func testLease(id, commit string) *apiv1.Lease {
	return &apiv1.Lease{
		Kind:                 apitransport.KindRole,
		AttemptId:            id,
		Generation:           1,
		WorkItem:             "1",
		Role:                 "reviewer",
		Profile:              testProfile,
		Slots:                map[string]int32{"agent": 1},
		StartHead:            commit,
		CommandTimeoutMillis: 60_000,
		ConfigCommit:         commit,
		Environment:          &apiv1.Environment{Shell: "default", CacheVariable: "TEST_CACHE"},
	}
}
