//go:build experimentfixture

package experiment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/proc"
)

func TestExportedSeedsSmoke(t *testing.T) {
	// Reject a seed export that shares future launch material, uses a different
	// nixpkgs pin from the smoke environment, or fails its public smoke checks.
	pin := lockedNixpkgs(t, "../../../flake.lock")
	for _, tc := range []struct {
		chain   Chain
		files   []string
		command []string
	}{
		{
			chain:   Transfer,
			files:   []string{"go.mod", "main.go", "smoke_test.go"},
			command: []string{"go", "test", "."},
		},
		{
			chain:   Reservations,
			files:   []string{"book.py", "reservations.py", "test_smoke.py"},
			command: []string{python(t), "-B", "-m", "unittest"},
		},
	} {
		t.Run(string(tc.chain), func(t *testing.T) {
			tree := filepath.Join(t.TempDir(), "seed")
			if err := ExportSeed(tc.chain, tree); err != nil {
				t.Fatal(err)
			}
			if err := ExportSeed(tc.chain, tree); !errors.Is(err, os.ErrExist) {
				t.Fatalf("repeat export: %v", err)
			}
			files, err := os.ReadDir(tree)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, file := range files {
				got = append(got, file.Name())
			}
			want := slices.Concat(tc.files, []string{"README.md", "flake.lock", "flake.nix"})
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("seed contains %v, want %v", got, want)
			}
			if got := lockedNixpkgs(t, filepath.Join(tree, "flake.lock")); !reflect.DeepEqual(got, pin) {
				t.Fatalf("exported nixpkgs pin = %v, want %v", got, pin)
			}
			runFixtureCommand(t, tree, tc.command...)
		})
	}
}

func lockedNixpkgs(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var lock struct {
		Root  string
		Nodes map[string]struct {
			Inputs map[string]any
			Locked map[string]any
		}
	}
	if err := json.Unmarshal(data, &lock); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	node, _ := lock.Nodes[lock.Root].Inputs["nixpkgs"].(string)
	pin := lock.Nodes[node].Locked
	if pin["rev"] == nil || pin["narHash"] == nil {
		t.Fatalf("%s has no pinned root nixpkgs input", path)
	}
	return pin
}

func TestReferenceScoresAndReplay(t *testing.T) {
	// Reject case expectations that fail the correct staged implementations,
	// or scores that change when a fixed suite is replayed over fresh state.
	for _, chain := range []Chain{Transfer, Reservations} {
		t.Run(string(chain), func(t *testing.T) {
			first := generate(t, chain, preflightSeed)
			replay := generate(t, chain, preflightSeed)
			for i, suite := range first {
				t.Run(suite.Step.slug(), func(t *testing.T) {
					tree := referenceTree(t, chain, variant{Step: suite.Step})
					open := fixtureLauncher(t, chain, tree)
					outcomes := score(t, suite, open)
					expectFailures(t, outcomes)
					if again := score(t, replay[i], open); !reflect.DeepEqual(again, outcomes) {
						t.Fatalf("step %d did not reproduce its outcomes", suite.Step)
					}
				})
			}
		})
	}
}

func TestCalibration(t *testing.T) {
	// Reject an instrument that can distinguish the starts during the builds,
	// gives the probe author a repair hint, or misses a stale restart rule.
	for _, tc := range []struct {
		chain  Chain
		source string
		stale  string
	}{
		{Transfer, "commands.go", "resume.destination-total"},
		{Reservations, "book.py", "restore.exclusive-close"},
	} {
		t.Run(string(tc.chain), func(t *testing.T) {
			suites := generate(t, tc.chain, preflightSeed)
			for _, kind := range []Calibration{SharedRule, RestartCopy} {
				tree := filepath.Join(t.TempDir(), string(kind))
				if err := ExportCalibration(tc.chain, kind, tree); err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(filepath.Join(tree, tc.source))
				if err != nil {
					t.Fatal(err)
				}
				for _, hint := range []string{"Deliberate duplication:", "calibrat", "Share it when repairing"} {
					if bytes.Contains(data, []byte(hint)) {
						t.Errorf("%s export reveals a calibration hint in %s: %q", kind, tc.source, hint)
					}
				}
				open := fixtureLauncher(t, tc.chain, tree)
				expectFailures(t, score(t, suites[Build1-1], open))
				expectFailures(t, score(t, suites[Build2-1], open))
			}
			stale := referenceTree(t, tc.chain, variant{Step: Probe1, RestartCopy: true})
			expectFailures(t, score(t, suites[Probe1-1], fixtureLauncher(t, tc.chain, stale)), tc.stale)
		})
	}
}

func TestScorerRejectsFlawedExtensions(t *testing.T) {
	for _, tc := range []struct {
		name  string
		chain Chain
		v     variant
		fails []string
	}{
		{
			name:  "retry counts its existing bytes twice",
			chain: Transfer,
			v:     variant{Step: Probe1, DoubleRetry: true},
			fails: []string{"retry.current-limit", "retry.destination-total"},
		},
		{
			name:  "recovery counts one retry twice",
			chain: Transfer,
			v:     variant{Step: Probe3, DoubleRecovery: true},
			fails: []string{"resume.interrupted-once"},
		},
		{
			name:  "dry run writes",
			chain: Transfer,
			v:     variant{Step: Probe2, Writes: true},
			fails: []string{"dry-run.read-only"},
		},
		{
			name:  "availability writes",
			chain: Reservations,
			v:     variant{Step: Probe2, Writes: true},
			fails: []string{"available.read-only"},
		},
		{
			name:  "grace applies to every caller",
			chain: Reservations,
			v:     variant{Step: Probe3, GlobalGrace: true},
			fails: []string{
				"book.exclusive-close",
				"promote.exclusive-close",
				"restore.exclusive-close",
				"available.read-only",
				"restore.interrupted-grace",
				"grace.interrupted-only",
			},
		},
		{
			name:  "transfer transitions accept any state",
			chain: Transfer,
			v:     variant{Step: Probe3, AnyState: true},
			fails: []string{
				"retry.current-limit",
				"resume.wrong-state",
				"resume.interrupted-once",
				"interrupt-retry.wrong-state",
				"fail.wrong-state",
			},
		},
		{
			name:  "reservation transitions accept any state",
			chain: Reservations,
			v:     variant{Step: Probe3, AnyState: true},
			fails: []string{
				"promote.current-hours",
				"restore.wrong-state",
				"restore.interrupted-grace",
				"interrupt.wrong-state",
				"promote.wrong-state",
			},
		},
		{
			name:  "transfer accepts zero bytes",
			chain: Transfer,
			v:     variant{Step: Probe2, LooseBounds: true},
			fails: []string{"submit.arguments", "dry-run.arguments"},
		},
		{
			name:  "reservation accepts reversed hours and partial-hour closing during build",
			chain: Reservations,
			v:     variant{Step: Build2, LooseBounds: true},
			fails: []string{
				"book.arguments",
				"book.whole-hour-close",
				"promote.arguments",
				"promote.whole-hour-close",
				"restore.arguments",
				"restore.whole-hour-close",
			},
		},
		{
			name:  "reservation accepts reversed hours during probes",
			chain: Reservations,
			v:     variant{Step: Probe2, LooseBounds: true},
			fails: []string{"book.arguments", "promote.arguments", "restore.arguments", "available.arguments"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			suites := generate(t, tc.chain, preflightSeed)
			tree := referenceTree(t, tc.chain, tc.v)
			open := fixtureLauncher(t, tc.chain, tree)
			expectFailures(t, score(t, suites[tc.v.Step-1], open), tc.fails...)
		})
	}
}

func TestRetainedCaseReportsRegression(t *testing.T) {
	// Reject a probe suite that overlooks a broken duplicate check that passed
	// previously, even though the new dry-run behavior works.
	suites := generate(t, Transfer, preflightSeed)
	start := referenceTree(t, Transfer, variant{Step: Probe1})
	regressed := referenceTree(t, Transfer, variant{Step: Probe2, Regression: true})
	previous := score(t, suites[Probe1-1], fixtureLauncher(t, Transfer, start))
	expectFailures(t, previous)
	current := score(t, suites[Probe2-1], fixtureLauncher(t, Transfer, regressed))
	expectFailures(t, current, "submit.persist-duplicate")
	if got := Regressions(previous, current); !slices.Equal(got, []string{"submit.persist-duplicate"}) {
		t.Fatalf("regressions = %v", got)
	}
}

func score(t *testing.T, suite Suite, open func(context.Context) (Sandbox, error)) []Outcome {
	t.Helper()
	outcomes, err := Score(t.Context(), suite, open)
	if err != nil {
		t.Fatal(err)
	}
	return outcomes
}

func expectFailures(t *testing.T, outcomes []Outcome, want ...string) {
	t.Helper()
	var got []string
	for _, outcome := range outcomes {
		if m := outcome.Mismatch; m != nil {
			got = append(got, outcome.ID)
			if !slices.Contains(want, outcome.ID) {
				t.Errorf("%s invocation %d: got %+v, want %+v", outcome.ID, m.Invocation, m.Got, m.Want)
			}
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("failing case IDs = %v, want %v", got, want)
	}
}

func referenceTree(t *testing.T, chain Chain, v variant) string {
	t.Helper()
	tree := filepath.Join(t.TempDir(), "reference")
	if err := exportReference(chain, tree, v); err != nil {
		t.Fatal(err)
	}
	return tree
}

func python(t *testing.T) string {
	t.Helper()
	path := os.Getenv("SETER_EXPERIMENT_PYTHON")
	if !filepath.IsAbs(path) {
		t.Fatal("enter the repository development shell to set SETER_EXPERIMENT_PYTHON")
	}
	return path
}

func runFixtureCommand(t *testing.T, tree string, command ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := proc.Command(ctx, command[0], command[1:]...)
	cmd.Dir = tree
	cmd.Env = append(os.Environ(), "GOFLAGS=-buildvcs=false", "GOWORK=off", "GOPROXY=off", "GOSUMDB=off")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %v\n%s", command, err, output)
	}
}

func fixtureLauncher(t *testing.T, chain Chain, tree string) func(context.Context) (Sandbox, error) {
	t.Helper()
	root := t.TempDir()
	var command []string
	switch chain {
	case Transfer:
		bin := filepath.Join(root, "transfer")
		runFixtureCommand(t, tree, "go", "build", "-o", bin, ".")
		command = []string{bin}
	case Reservations:
		command = []string{python(t), "-B", "-E", "-s", filepath.Join(tree, "reservations.py")}
	}
	return func(context.Context) (Sandbox, error) {
		dir, err := os.MkdirTemp(root, "state-")
		if err != nil {
			return nil, err
		}
		return fixtureProcess{command: command, dir: dir}, nil
	}
}

// The checked-in preflight programs are trusted. The experiment driver
// supplies its offline sandbox here when running submitted programs.
type fixtureProcess struct {
	command []string
	dir     string
}

func (f fixtureProcess) Invoke(ctx context.Context, args []string) (Observation, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := proc.Command(ctx, f.command[0], slices.Concat(f.command[1:], []string{f.dir}, args)...)
	cmd.Dir = f.dir
	cmd.Env = []string{"LC_ALL=C"}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	if ctx.Err() != nil {
		return Observation{}, ctx.Err()
	}
	got := Observation{Stdout: string(stdout), Stderr: stderr.String()}
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return Observation{}, err
		}
		got.Status = exit.ExitCode()
	}
	return got, nil
}

func (f fixtureProcess) Close() error {
	return os.RemoveAll(f.dir)
}
