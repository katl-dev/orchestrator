package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/measures"
)

// recheckHeads makes two rebases of an approved change. Main gains lines above
// the edited line and an unrelated file, and the second rebase edits the change.
func recheckHeads(t *testing.T, repo repoFixture) (reviewed, clean, changed string) {
	t.Helper()
	const original = "one\ntwo\nbase\nfour\nfive\nsix\nseven\neight\nnine\nten\n"
	const prefix = "new first\nnew second\n"
	old := strings.Replace(original, "base\n", "old\n", 1)
	repo.commit(t, "main", map[string]string{"f.txt": original})
	reviewed = repo.commit(t, "reviewed", map[string]string{"f.txt": old})
	repo.commit(t, "main", map[string]string{"f.txt": prefix + original, "unrelated.txt": "main change\n"})
	fixtureGit(t, repo.source, "checkout", "-b", "clean", "reviewed")
	fixtureGit(t, repo.source, "rebase", "main")
	fixtureGit(t, repo.source, "push", repo.remote, "HEAD:refs/heads/clean")
	clean = strings.TrimSpace(fixtureGit(t, repo.source, "rev-parse", "HEAD"))
	fixtureGit(t, repo.source, "checkout", "main")
	changed = repo.commit(t, "changed", map[string]string{"f.txt": prefix + strings.Replace(old, "old\n", "new\n", 1)})
	return reviewed, clean, changed
}

// Comparing raw patches, retaining context or hunk numbers, or returning the
// outer diff's headers would report unrelated changes on a clean rebase.
func TestRecheckInputs(t *testing.T) {
	repo := testRepo(t)
	reviewed, clean, changed := recheckHeads(t, repo)
	r := &Runner{layout: diskLayout{root: t.TempDir()}}
	if err := r.layout.ensureMirror(t.Context(), repo.remote); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, head, line, interdiff string }{
		{"clean", clean, "old", ""},
		{"changed", changed, "new", "@@\n-+old\n++new\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inputs, err := r.recheckInputs(t.Context(), reviewed, tc.head)
			if err != nil {
				t.Fatal(err)
			}
			assertRecheckPatches(t, inputs, tc.line, tc.interdiff)
		})
	}
}

func assertRecheckPatches(t *testing.T, inputs map[string][]byte, currentLine, interdiff string) {
	t.Helper()
	if len(inputs) != 3 {
		t.Errorf("comparison has %d files, want three", len(inputs))
	}
	for name, line := range map[string]string{"reviewed.patch": "old", "current.patch": currentLine} {
		patch := string(inputs[name])
		if !strings.Contains(patch, "-base\n+"+line+"\n") || strings.Contains(patch, "+new first") || strings.Contains(patch, "+new second") || strings.Contains(patch, "unrelated.txt") {
			t.Errorf("%s = %q, want the change against its own merge base", name, patch)
		}
	}
	if got, exists := inputs["interdiff.patch"]; !exists || string(got) != interdiff {
		t.Errorf("interdiff = %q (present %t), want %q", got, exists, interdiff)
	}
}

// Reject writing the comparison after the unit starts or accepting an invalid
// model verdict. A branch-writing role must fail at the reviewed-head refusal
// itself, before any later preparation failure.
func TestRecheckerLease(t *testing.T) {
	bin := buildHarnessExecutable(t)
	for _, tc := range []struct {
		name, role, body string
		changed          bool
		files            map[string][]byte
		outcome          measures.Outcome
		starts           int
		rounds           int
		log              string
	}{
		{name: "holds", role: "rechecker", body: `{"verdict":"holds","reason":"The change is identical."}`, outcome: measures.OutcomeDone, starts: 1},
		{name: "stale", role: "rechecker", body: `{"verdict":"stale","reason":"The line changed."}`, changed: true, outcome: measures.OutcomeDone, starts: 1},
		{name: "invalid verdict", role: "rechecker", body: `{"verdict":"yes","reason":"The change is identical."}`, outcome: measures.OutcomeFailed, starts: 1},
		{name: "write role", role: "implementer", body: `{"verdict":"holds","reason":"The change is identical."}`, outcome: measures.OutcomeFailed, rounds: 1, log: "prepare failed: reviewed head requires a commit hash and a read-only role\n"},
		{name: "collision", role: "rechecker", body: `{"verdict":"holds","reason":"The change is identical."}`, files: map[string][]byte{"interdiff.patch": nil}, outcome: measures.OutcomeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			harness := &readFileHarness{Harness: fake.New(bin, resultScript(t, tc.body))}
			r := testRunner(t, runnerConfig(t, sys.client, "a-token", harness))
			harness.runner = r
			reviewed, current, changed := recheckHeads(t, testRepo(t))
			line, interdiff := "old", ""
			if tc.changed {
				current, line, interdiff = changed, "new", "@@\n-+old\n++new\n"
			}
			const item = "1"
			if err := sys.leases.Want(controlplane.Job{
				Grant:  controlplane.Grant{WorkItem: item, Role: tc.role, Profile: testProfile, StartHead: current, ReviewedHead: reviewed},
				Slots:  map[string]int{"agent": 1},
				Files:  tc.files,
				Rounds: tc.rounds,
			}); err != nil {
				t.Fatal(err)
			}
			starts := 0
			r.units = &attemptStartObserver{
				units: r.units,
				beforeStart: func(id string) {
					starts++
					out := r.layout.outDir(item, id)
					inputs := make(map[string][]byte)
					entries, err := os.ReadDir(out)
					if err != nil {
						t.Errorf("read output at launch: %v", err)
						return
					}
					for _, entry := range entries {
						data, err := os.ReadFile(filepath.Join(out, entry.Name()))
						if err != nil {
							t.Errorf("read %s at launch: %v", entry.Name(), err)
							continue
						}
						inputs[entry.Name()] = data
					}
					assertRecheckPatches(t, inputs, line, interdiff)
				},
			}
			syncOnce(t, r)
			waitForAttempts(t, r)
			if starts != tc.starts {
				t.Fatalf("attempt starts = %d, want %d", starts, tc.starts)
			}
			if starts != 0 && len(harness.specs) > 0 && (harness.specs[0].Access != agent.ReadOnly || harness.specs[0].Web) {
				t.Errorf("rechecker launch access = %s, web = %t", harness.specs[0].Access, harness.specs[0].Web)
			}
			id := onlyReport(t, r).GetAttemptId()
			if tc.log != "" {
				log, err := os.ReadFile(r.layout.reports(item, id).log)
				if err != nil || string(log) != tc.log {
					t.Fatalf("attempt log = %q (%v), want %q", log, err, tc.log)
				}
			}
			uploadOnce(t, r)
			syncOnce(t, r)
			result := sys.check(t, id, measures.StateEnded)
			if result.Outcome != tc.outcome || tc.starts == 1 && string(result.Result) != tc.body {
				t.Fatalf("result = %s with body %s, want %s with body %s", result.Outcome, result.Result, tc.outcome, tc.body)
			}
		})
	}
}

// Git's ordinary binary diff only says that the files differ. Removing blob
// hashes would make two different binary edits look identical.
func TestRecheckInputsBinaryChange(t *testing.T) {
	repo := testRepo(t)
	repo.commit(t, "main", map[string]string{"f.bin": "\x00base"})
	reviewed := repo.commit(t, "reviewed", map[string]string{"f.bin": "\x00old"})
	repo.commit(t, "main", map[string]string{"unrelated.txt": "main change\n"})
	clean := repo.commit(t, "clean", map[string]string{"f.bin": "\x00old"})
	changed := repo.commit(t, "changed", map[string]string{"f.bin": "\x00new"})
	r := &Runner{layout: diskLayout{root: t.TempDir()}}
	if err := r.layout.ensureMirror(t.Context(), repo.remote); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		head  string
		empty bool
	}{
		{clean, true},
		{changed, false},
	} {
		inputs, err := r.recheckInputs(t.Context(), reviewed, tc.head)
		if err != nil {
			t.Fatal(err)
		}
		if got := inputs["interdiff.patch"]; (len(got) == 0) != tc.empty {
			t.Errorf("interdiff = %q, want empty = %t", got, tc.empty)
		}
	}
}
