package attempt_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/proc"
	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
)

const fixtureCABundle = "/etc/ssl/certs/ca-certificates.crt"

func TestKindlingEnvironmentHasNoneOfTheFiveDifferences(t *testing.T) {
	t.Run("store", func(t *testing.T) {
		f := newEnvironmentFixture(t)
		work := f.checkout()
		env := f.load(work, false)

		f.check("store", env, work)
		f.assertStoreBinds(f.bashRoot, f.envRoot)

		f.turn(env, work)
		f.assertStoreBinds(f.bashRoot, f.envRoot, f.harnessRoot)
	})

	t.Run("identity and machine", func(t *testing.T) {
		f := newEnvironmentFixture(t)
		work := f.checkout()
		head := f.repo.Run(work, "rev-parse", "HEAD")
		initialTree := f.repo.Run(work, "rev-parse", "HEAD^{tree}")

		first := f.load(work, false)
		f.turn(first, work)
		write(t, work, "second-shell")
		second := f.load(work, true)
		f.check("reloaded", second, work)

		if !maps.Equal(first.Vars, second.Vars) {
			t.Fatalf("the two shell fixtures exported different variables: %v and %v", first.Vars, second.Vars)
		}
		f.repo.Run(work, "add", "second-shell")
		reloadedTree := f.repo.Run(work, "write-tree")
		wantEvidence := map[string]string{initialTree: f.bashRoot, reloadedTree: f.envRoot}
		for _, env := range []sandbox.Env{first, second} {
			profile := filepath.Join(f.cfg.StateDir, "shells", env.Tree, "profile")
			target, err := filepath.EvalSymlinks(profile)
			if err != nil || env.ID != target {
				t.Errorf("shell ID %q, profile resolves to %q (%v)", env.ID, target, err)
			}
		}
		if first.ID == second.ID {
			t.Errorf("distinct shell outputs share an ID: %q", first.ID)
		}

		paths, err := filepath.Glob(filepath.Join(f.repo.WS.IssueDir(7), "reports", "*.environment.json"))
		if err != nil || len(paths) != 2 {
			t.Fatalf("execution evidence files = %v, %v, want two", paths, err)
		}
		for _, path := range paths {
			var got ledger.ExecutionEvidence
			if err := json.Unmarshal([]byte(f.read(path)), &got); err != nil {
				t.Fatal(err)
			}
			if want, ok := wantEvidence[got.Tree]; !ok || got.Shell != want || got.Commit != head {
				t.Errorf("unexpected execution evidence %+v, want HEAD %s and tree/shell from %v", got, head, wantEvidence)
			}
			delete(wantEvidence, got.Tree)
			if got.Machine == "" {
				t.Fatal("execution evidence has no machine digest")
			}
			path := filepath.Join(f.cfg.StateDir, "machines", got.Machine+".json")
			if data := f.read(path); !json.Valid([]byte(data)) {
				t.Errorf("machine digest %s does not resolve to a JSON record", got.Machine)
			}
		}
	})

	t.Run("CA and variables", func(t *testing.T) {
		f := newEnvironmentFixture(t)
		hostCA := filepath.Join(t.TempDir(), "host-ca")
		f.write(hostCA, "host trust roots\n", 0o644)
		t.Setenv("SSL_CERT_FILE", hostCA)
		t.Setenv("GOTOOLCHAIN", "auto")
		t.Setenv("GOTELEMETRY", "on")
		t.Setenv("KINDLING_HOST_CANARY", "host only")
		f.cfg.Environment.CacheVariable = "FIXTURE_CACHE"
		work := f.checkout()

		want := map[string]string{
			"PATH":              f.shellPath,
			"FIXTURE_EXPORT":    "from the shell",
			"HOME":              "/home/agent",
			"USER":              "agent",
			"LOGNAME":           "agent",
			"LANG":              "C.UTF-8",
			"TZ":                "UTC",
			"TMPDIR":            "/tmp",
			"TERM":              "dumb",
			"SSL_CERT_FILE":     fixtureCABundle,
			"NIX_SSL_CERT_FILE": fixtureCABundle,
			"NIX_BUILD_TOP":     "/tmp",
			"FIXTURE_CACHE":     "/cache",
		}
		for _, goValue := range []string{"", "local"} {
			prospective := goValue != ""
			if prospective {
				write(t, work, "go-shell")
				want["GOTOOLCHAIN"] = goValue
			}
			f.check("variables", f.load(work, prospective), work)
			args := f.options()
			if !hasEnvironmentArgs(args, "--ro-bind", f.ca, fixtureCABundle) {
				t.Errorf("box did not bind the configured CA %q to %s", f.ca, fixtureCABundle)
			}
			got := map[string]string{}
			for i := 0; i+2 < len(args); i++ {
				if args[i] == "--setenv" {
					if _, exists := got[args[i+1]]; exists {
						t.Errorf("duplicate sandbox variable %q", args[i+1])
					}
					got[args[i+1]] = args[i+2]
					i += 2
				}
			}
			if !maps.Equal(got, want) {
				t.Errorf("sandbox variables = %v, want %v", got, want)
			}
		}
	})

	t.Run("source", func(t *testing.T) {
		f := newEnvironmentFixture(t)
		f.repo.Commit("main", map[string]string{
			".gitignore": "out/\n",
			"keep":       "keep\n",
			"gone":       "remove me\n",
		}, "fixture source")
		work := f.checkout()
		first := f.load(work, false)

		if err := os.Remove(filepath.Join(work, "gone")); err != nil {
			t.Fatal(err)
		}
		write(t, work, "new")
		if err := os.Mkdir(filepath.Join(work, "out"), 0o755); err != nil {
			t.Fatal(err)
		}
		output := filepath.Join(work, "out", "build")
		f.write(output, "first build\n", 0o644)
		second := f.load(work, true)
		if second.Tree == first.Tree {
			t.Errorf("prospective shell reused the committed tree %s", first.Tree)
		}

		f.write(output, "second build\n", 0o644)
		third := f.load(work, true)
		if third.Tree != second.Tree || third.ID != second.ID {
			t.Errorf("ignored output changed tree/shell from %s/%s to %s/%s", second.Tree, second.ID, third.Tree, third.ID)
		}

		if err := os.Remove(filepath.Join(work, "flake.lock")); err != nil {
			t.Fatal(err)
		}
		_, report, err := f.runner.LoadEnv(t.Context(), &attempt.Job{Issue: 7}, work, true)
		if err != nil || !strings.Contains(report, "needs a regular flake.lock") {
			t.Errorf("loading a tree with no lock: report %q, error %v", report, err)
		}
		// The committed fallback has already been realized. Only the two
		// distinct, locked trees should have reached print-dev-env.
		logs, err := filepath.Glob(filepath.Join(f.nixLog, "call.*"))
		if err != nil || len(logs) != 2 {
			t.Fatalf("print-dev-env calls = %v, %v, want two", logs, err)
		}
		wantSources := map[string]bool{
			".gitignore\na.txt\nb.txt\nflake.lock\ngone\nkeep\n": true,
			".gitignore\na.txt\nb.txt\nflake.lock\nkeep\nnew\n":  true,
		}
		for _, dir := range logs {
			listing := strings.Split(strings.TrimSuffix(f.read(filepath.Join(dir, "source")), "\n"), "\n")
			slices.Sort(listing)
			source := strings.Join(listing, "\n") + "\n"
			if !wantSources[source] {
				t.Errorf("unexpected source snapshot: %q", listing)
			}
			delete(wantSources, source)
			args := f.nulArgs(filepath.Join(dir, "args"))
			for _, want := range [][]string{
				{"--no-update-lock-file"},
				{"--no-use-registries"},
				{"--option", "pure-eval", "true"},
				{"--option", "accept-flake-config", "false"},
			} {
				if !hasEnvironmentArgs(args, want...) {
					t.Errorf("print-dev-env missing %q in %q", want, args)
				}
			}
		}
	})

	t.Run("harness", func(t *testing.T) {
		f := newEnvironmentFixture(t)
		decoy := filepath.Join(f.bin, "codex")
		f.write(decoy, "#!"+f.bash+"\nexit 1\n", 0o755)
		if path, err := exec.LookPath("codex"); err != nil || path != decoy {
			t.Fatalf("host harness = %q, %v, want decoy %q", path, err, decoy)
		}
		auth := t.TempDir()
		f.write(filepath.Join(auth, "auth.json"), "{}\n", 0o600)
		state := t.TempDir()
		pkg := agent.Package{Root: f.harnessRoot, Executable: f.git}
		probes := 0
		probe := func(_ context.Context, argv, closure []string) (string, error) {
			probes++
			if len(argv) == 0 || argv[0] != f.git || !slices.Contains(closure, f.harnessRoot) {
				t.Errorf("probe argv = %q, closure = %q, want %q through %q", argv, closure, f.git, f.harnessRoot)
			}
			return "codex-cli 0.172.0", nil
		}
		h, err := agent.New(t.Context(), "codex", pkg, "0.172.0", auth, state, probe)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := agent.New(t.Context(), "codex", pkg, "0.171.0", auth, state, probe); err == nil || !strings.Contains(err.Error(), "want version \"0.171.0\"") {
			t.Errorf("mismatched pin error = %v", err)
		}
		if probes != 2 {
			t.Errorf("version probe ran %d times, want two", probes)
		}
		launch, err := h.Prepare(agent.Spec{LaunchHostDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		if launch.Executable != f.git || launch.Version != "0.172.0" || len(launch.Argv) == 0 || launch.Argv[0] != f.git {
			t.Errorf("launch executable = %q, version = %q, argv = %q", launch.Executable, launch.Version, launch.Argv)
		}
	})
}

type environmentHarness struct {
	*harness
	root string
}

func (h environmentHarness) Prepare(spec agent.Spec) (agent.Launch, error) {
	launch, err := h.harness.Prepare(spec)
	launch.Needs.Closure = []string{h.root}
	return launch, err
}

type environmentFixture struct {
	t                              *testing.T
	repo                           *gitwstest.Repo
	cfg                            *config.Config
	runner                         *attempt.Runner
	ca                             string
	bash, git                      string
	bashRoot, envRoot, harnessRoot string
	shellPath                      string
	bin, nixLog, bwrapLog          string
}

func newEnvironmentFixture(t *testing.T) *environmentFixture {
	t.Helper()
	paths := map[string]string{}
	roots := map[string]string{}
	for _, name := range []string{"bash", "env", "git", "jq"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		root := proc.StoreRoot(path)
		if root == "" || slices.Contains(slices.Collect(maps.Values(roots)), root) {
			t.Fatalf("%s at %q must have a distinct Nix store root (already found %v)", name, path, roots)
		}
		paths[name], roots[name] = path, root
	}
	repo := gitwstest.NewRepo(t)
	repo.Commit("main", map[string]string{"flake.lock": "{\"version\":7}\n"}, "fixture lock")
	st := controltest.OpenStore(t, repo.State)
	f := &environmentFixture{
		t:           t,
		repo:        repo,
		ca:          fixtureCABundle,
		bash:        paths["bash"],
		git:         paths["git"],
		bashRoot:    roots["bash"],
		envRoot:     roots["env"],
		harnessRoot: roots["git"],
		shellPath:   strings.Join([]string{filepath.Dir(paths["bash"]), filepath.Dir(paths["env"])}, string(os.PathListSeparator)),
		bin:         t.TempDir(),
		nixLog:      t.TempDir(),
		bwrapLog:    filepath.Join(t.TempDir(), "args"),
	}
	h := &harness{}
	f.cfg = &config.Config{
		StateDir: repo.State,
		Models:   map[string]config.Model{"two/c": {ID: "c"}},
		Limits:   config.Limits{AttemptTimeout: config.Duration{Duration: time.Minute}},
		Commands: config.Commands{Check: []string{"bash", "-ec", ":"}},
	}
	f.runner = &attempt.Runner{
		Config:    func() *config.Config { return f.cfg },
		Workspace: repo.WS,
		Harnesses: map[string]agent.Harness{"two": environmentHarness{harness: h, root: f.harnessRoot}},
		Slots:     sched.New(sched.Options{Slots: 1, Order: byNumber{}}),
		Launches:  func(int) attempt.Ledger { return launches{} },
		Machines:  st,
		ResultSchema: func(*config.Config, string, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{}`), nil
		},
		Tracker:    func() *agent.MCPServer { return nil },
		CA:         func() string { return f.ca },
		DefaultRef: func() string { return "origin/main" },
		Log:        slog.New(slog.DiscardHandler),
	}
	f.installStubs(roots["jq"])
	return f
}

func (f *environmentFixture) installStubs(canaryRoot string) {
	f.t.Helper()
	// The roots stand in for Nix outputs. Both shell outputs have the same
	// closure so a different profile target can be the only change.
	nix := fmt.Sprintf(`#!%s
set -eu
case "$1" in
  config) printf 'fixture-linux\n' ;;
  --version) printf 'nix fixture\n' ;;
  hash) printf 'sha256-fixture\n' ;;
  path-info)
    case "$3" in
      %[2]q|%[3]q) printf '%%s\n' %[2]q %[3]q ;;
      %[4]q|%[5]q) printf '%%s\n' "$3" ;;
      *) exit 1 ;;
    esac ;;
  print-dev-env)
    log=$(mktemp -d %[6]q/call.XXXXXX)
    printf '%%s\0' "$@" > "$log/args"
    while (( $# )); do
      case "$1" in
        --profile) profile=$2; shift ;;
        --expr) source=${2#*path:}; source=${source%%\?*}; shift ;;
      esac
      shift
    done
    cd "$source"
    shopt -s dotglob globstar nullglob
    printf '%%s\n' ** > "$log/source"
    output=%[2]q
    if [[ -f second-shell ]]; then output=%[3]q; fi
    ln -s "$output" "$profile-1-link"
    ln -s profile-1-link "$profile"
    go_export=
    if [[ -f go-shell ]]; then go_export=',"GOTOOLCHAIN":{"type":"exported","value":"local"}'; fi
    printf '{"variables":{"PATH":{"type":"exported","value":%%s},"FIXTURE_EXPORT":{"type":"exported","value":"from the shell"}%%s}}\n' '%[7]s' "$go_export"
    ;;
  *) exit 1 ;;
esac
`, f.bash, f.bashRoot, f.envRoot, f.harnessRoot, canaryRoot, f.nixLog, fmt.Sprintf("%q", f.shellPath))
	// Bubblewrap's own environment is empty. Capture fd 3 using absolute
	// paths before applying its worktree and environment options to the child.
	bwrap := fmt.Sprintf(`#!%s
set -eu
[[ "$1:$2:$3" == '--args:3:--' && ! -v KINDLING_HOST_CANARY ]]
shift 3
%s/bin/cat <&3 > %q
exec 3<&-
mapfile -d '' -t options < %q
for ((i = 0; i < ${#options[@]}; i++)); do
  case "${options[i]}" in
    --bind|--ro-bind)
      if [[ "${options[i+2]}" == /work ]]; then work=${options[i+1]}; fi
      i=$((i+2)) ;;
    --setenv) export "${options[i+1]}=${options[i+2]}"; i=$((i+2)) ;;
  esac
done
cd "$work"
exec "$@"
`, f.bash, f.envRoot, f.bwrapLog, f.bwrapLog)
	f.write(filepath.Join(f.bin, "nix"), nix, 0o755)
	f.write(filepath.Join(f.bin, "bwrap"), bwrap, 0o755)
	f.t.Setenv("PATH", f.bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func (f *environmentFixture) checkout() string {
	f.t.Helper()
	f.repo.Fetch()
	work, err := f.repo.WS.Checkout(f.t.Context(), 7, "origin/main")
	if err != nil {
		f.t.Fatal(err)
	}
	return work
}

func (f *environmentFixture) load(work string, prospective bool) sandbox.Env {
	f.t.Helper()
	env, report, err := f.runner.LoadEnv(f.t.Context(), &attempt.Job{Issue: 7}, work, prospective)
	if err != nil || report != "" {
		f.t.Fatalf("load shell (prospective=%v): %s %v", prospective, report, err)
	}
	return env
}

func (f *environmentFixture) check(name string, env sandbox.Env, work string) {
	f.t.Helper()
	ok, report, err := f.runner.RunCommand(f.t.Context(), &attempt.Job{Issue: 7}, name, f.cfg.Commands.Check, env, work, false)
	if !ok || err != nil {
		f.t.Fatalf("run %s: %s %v", name, report, err)
	}
}

func (f *environmentFixture) turn(env sandbox.Env, work string) {
	f.t.Helper()
	rec := new(decidetest.AttemptRow(config.RoleImplementer, decidetest.WithProfile("two/c/low")))
	run, err := f.runner.RunAgent(f.t.Context(), &attempt.Job{Issue: 7}, rec, env, work, jobs.Turn{})
	if err != nil || run.Outcome != "" || len(run.Result) == 0 {
		f.t.Fatalf("run agent: outcome %q, detail %q, error %v", run.Outcome, run.Detail, err)
	}
}

func (f *environmentFixture) assertStoreBinds(want ...string) {
	f.t.Helper()
	args := f.options()
	if !hasEnvironmentArgs(args, "--tmpfs", "/nix/store") {
		f.t.Error("box has no tmpfs over /nix/store")
	}
	var got []string
	for i := 0; i+2 < len(args); i++ {
		switch args[i] {
		case "--bind", "--ro-bind", "--bind-try", "--ro-bind-try", "--dev-bind", "--dev-bind-try":
			mode, src, dst := args[i], args[i+1], args[i+2]
			i += 2
			for _, path := range []string{src, dst} {
				if path == "/" || path == "/nix" || path == "/nix/store" || path == "/usr" ||
					(strings.HasPrefix(path, "/etc/") || path == "/etc") && path != fixtureCABundle {
					f.t.Errorf("unexpected host bind %s %s %s", mode, src, dst)
				}
			}
			if strings.HasPrefix(src, "/nix/store/") || strings.HasPrefix(dst, "/nix/store/") {
				if mode != "--ro-bind" || src != dst {
					f.t.Errorf("unexpected store bind %s %s %s", mode, src, dst)
				}
				got = append(got, dst)
			}
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		f.t.Errorf("sandbox store binds = %q, want %q", got, want)
	}
}

func hasEnvironmentArgs(args []string, want ...string) bool {
	for i := 0; i+len(want) <= len(args); i++ {
		if slices.Equal(args[i:i+len(want)], want) {
			return true
		}
	}
	return false
}

func (f *environmentFixture) options() []string {
	f.t.Helper()
	return f.nulArgs(f.bwrapLog)
}

func (f *environmentFixture) nulArgs(path string) []string {
	f.t.Helper()
	return strings.Split(strings.TrimSuffix(f.read(path), "\x00"), "\x00")
}

func (f *environmentFixture) read(path string) string {
	f.t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data)
}

func (f *environmentFixture) write(path, contents string, mode os.FileMode) {
	f.t.Helper()
	if err := os.WriteFile(path, []byte(contents), mode); err != nil {
		f.t.Fatal(err)
	}
}
