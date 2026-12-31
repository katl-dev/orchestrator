package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
)

const rebaseBranch = "wi-1"

type rebaseFixture struct {
	sys        *leaseTestSystem
	repo       *pushRepo
	branch     *fakeBranch
	head, onto string
	turns      []controlplane.TurnGrant
}

func startRebaseFixture(t *testing.T, prepare, check string, topic, main map[string]string) *rebaseFixture {
	t.Helper()
	sys := startLeaseSystem(t)
	target := testRepo(t)
	head := target.commit(t, rebaseBranch, topic)
	onto := target.commit(t, "main", main)
	p := newPushRepo(t, func(cfg *Config) {
		*cfg = runnerConfig(t, sys.client, "a-token", unexpectedGateHarness{t: t})
		delete(cfg.Slots, "agent")
	})
	f := &rebaseFixture{sys: sys, repo: p, branch: &fakeBranch{head: head, loseReplies: true}, head: head, onto: onto}
	f.configure(t, prepare, check)
	f.forbidRole(t)
	return f
}

func (f *rebaseFixture) configure(t *testing.T, prepare, check string) {
	t.Helper()
	cfg := fmt.Appendf(nil, `
[commands]
prepare = ["/bin/sh", "-ec", %q]
refresh = ["/bin/sh", "-ec", "test -f ignored/prepared"]
check = ["/bin/sh", "-ec", %q]
fix = [["unused-fix"]]
focused = ["unused-focused"]
context = ["unused-context"]
timeout = "10s"
[environment]
shell = "default"
systems = ["x86_64-linux"]
[priority]
field = "Priority"
options = ["p0"]
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
area_prefix = "area/"
[gates.example]
command = ["unused-gate"]
timeout = "1m"
`, prepare, check)
	if err := f.sys.store.RecordTarget(cfg, f.onto); err != nil {
		t.Fatal(err)
	}
}

func (f *rebaseFixture) forbidRole(t *testing.T) {
	t.Helper()
	f.repo.r.loadRole = func(role string) (*roles.Template, error) {
		t.Errorf("rebase loaded role %q", role)
		return nil, fmt.Errorf("rebase has no model role")
	}
}

func (f *rebaseFixture) want(t *testing.T) {
	t.Helper()
	err := f.sys.leases.Want(controlplane.Job{Grant: controlplane.Grant{
		WorkItem:  "1",
		Branch:    rebaseBranch,
		StartHead: f.head,
		Charged:   []int{1},
		Inputs:    controlplane.LeaseInputs{KindInputs: controlplane.RebaseInputs{Onto: f.onto, Turns: f.turns}},
	}})
	if err != nil {
		t.Fatal(err)
	}
}

// grant can occupy capacity after the control plane sees a free slot and before
// the runner receives the lease. Pass 1 must still run.
func (f *rebaseFixture) grant(t *testing.T, ctx context.Context, occupy bool) string {
	t.Helper()
	r := f.repo.r
	call, cancel := r.apiContext(t.Context())
	defer cancel()
	answer, err := f.sys.client.Sync(call, requestOnce(t, r))
	if err != nil {
		t.Fatal(err)
	}
	if len(answer.GetGranted()) != 1 {
		t.Fatalf("grants = %v, want one rebase", answer.GetGranted())
	}
	lease := answer.GetGranted()[0]
	if lease.GetRole() != controlplane.RebaseRole || lease.GetRebaseOnto() != f.onto ||
		lease.GetStartHead() != f.head || lease.GetSlots()["build"] != 1 || len(lease.GetSlots()) != 1 ||
		len(lease.GetCheck().GetArgs()) == 0 || len(lease.GetPrepare().GetArgs()) == 0 || len(lease.GetRefresh().GetArgs()) == 0 ||
		lease.GetProfile() != "" || lease.GetBrief() != "" || len(lease.GetFix()) != 0 ||
		len(lease.GetFocused().GetArgs()) != 0 || len(lease.GetContext().GetArgs()) != 0 ||
		lease.GetRunGate() != nil || len(lease.GetGates()) != 0 || lease.GetJourneyBuild() != nil {
		t.Fatalf("unexpected rebase lease %v", lease)
	}
	if occupy {
		r.held["build"] = 1
	}
	if err := r.receive(ctx, answer); err != nil {
		t.Fatal(err)
	}
	f.repo.lease = lease
	return lease.GetAttemptId()
}

func (f *rebaseFixture) applyPush(t *testing.T) {
	t.Helper()
	syncOnce(t, f.repo.r) // Get the push token.
	f.repo.pushPending(t)
	syncOnce(t, f.repo.r) // Record the push before moving the branch.
	f.moveBranch(t)
	syncOnce(t, f.repo.r) // Acknowledge the push.
}

func (f *rebaseFixture) moveBranch(t *testing.T) {
	t.Helper()
	step := controlplane.NewBranchStep(f.sys.store, f.branch, func(context.Context, string, string) error { return nil })
	if _, err := step(t.Context(), controlplane.Key{Kind: controlplane.WorkItem, ID: "1"}); err != nil {
		t.Fatal(err)
	}
}

func (f *rebaseFixture) complete(t *testing.T, id string, wantPush bool) controlplane.AttemptRecord {
	t.Helper()
	uploadOnce(t, f.repo.r)
	syncOnce(t, f.repo.r)
	record := f.sys.check(t, id, measures.StateEnded)
	if len(record.Usage) != 0 || record.UsageFinal {
		t.Fatalf("rebase reported model usage %+v", record.Usage)
	}
	if !wantPush {
		var count int
		if err := f.repo.r.db.QueryRow("SELECT COUNT(*) FROM pushes").Scan(&count); err != nil || count != 0 {
			t.Fatalf("non-passing rebase queued %d pushes (%v)", count, err)
		}
		if head, updates := f.branch.state(); head != f.head || updates != 0 || f.repo.remoteRefs(t)[f.repo.ref()] != "" {
			t.Fatalf("non-passing rebase changed refs: branch %q after %d moves", head, updates)
		}
	}
	return record
}

const (
	rebasePrepare = "mkdir -p ignored; printf prepared > ignored/prepared"
	rebaseCheck   = `
test -f onto-only
test -f topic-only
test -f ignored/prepared
printf '{"status":"pass","summary":"checked rebased tree"}'
`
)

func TestRebaseCheckScriptRequiresBothSides(t *testing.T) {
	for _, tc := range []struct {
		name    string
		missing string
	}{
		{name: "complete"},
		{name: "missing onto file", missing: "onto-only"},
		{name: "missing topic file", missing: "topic-only"},
		{name: "missing prepared file", missing: "ignored/prepared"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, path := range []string{"onto-only", "topic-only", "ignored/prepared"} {
				if path != tc.missing {
					writeTestFile(t, filepath.Join(dir, path), "present\n")
				}
			}
			cmd := exec.Command("/bin/sh", "-ec", rebaseCheck)
			cmd.Dir = dir
			stdout, err := cmd.Output()
			if tc.missing == "" {
				if err != nil || !strings.Contains(string(stdout), `"status":"pass"`) {
					t.Fatalf("check output = %q, error = %v, want pass", stdout, err)
				}
				return
			}
			if _, exited := err.(*exec.ExitError); !exited || strings.Contains(string(stdout), `"pass"`) {
				t.Fatalf("check output = %q, error = %v, want nonzero exit with no pass", stdout, err)
			}
		})
	}
}

// checkedTreeUnits captures the detached HEAD at the authoritative check's
// entry point. A check of the old head or a post-check rewrite must fail.
type checkedTreeUnits struct {
	units
	checked     chan string
	interrupt   bool
	beforeCheck func() error
}

func (u checkedTreeUnits) start(ctx context.Context, spec unitSpec) error {
	if strings.HasPrefix(spec.Name, checkPrefix) {
		if u.beforeCheck != nil {
			if err := u.beforeCheck(); err != nil {
				return err
			}
		}
		head, err := runGit(ctx, "-C", spec.Dir, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		u.checked <- head
		if u.interrupt {
			spec.Argv, spec.Env = []string{"/bin/sh", "-c", "exec sleep 60"}, nil
		}
	}
	return u.units.start(ctx, spec)
}

const (
	testFixerProfile = "test/n/low"
	fixedResult      = `{"status":"fixed","reason":null}`
	fixerCheck       = `
if test -f repair && test "$(cat repair)" = "fixed"; then
	printf '{"status":"pass","summary":"repaired"}'
else
	printf 'first failure diagnostic\n' >&2
	printf '{"status":"fail","summary":"rebase broke the check"}'
	exit 1
fi
`
)

func useFixer(f *rebaseFixture, h *rebaseHarness) {
	useResolver(f, h)
	f.turns = append(f.turns, controlplane.TurnGrant{Role: fixerRole, Profile: testFixerProfile})
	f.repo.r.cfg.Agent.Models["test/n"] = "model-a"
}

func requireFixerUsage(t *testing.T, record controlplane.AttemptRecord, starts int, resolved bool) {
	t.Helper()
	idx := 0
	if resolved {
		idx = 1
	}
	turns := record.Turns
	if len(turns) != idx+1 || turns[idx].Role != fixerRole || turns[idx].Profile != testFixerProfile ||
		turns[idx].Usage["model-a"].Input != int64(11*starts) || !turns[idx].Final {
		t.Fatalf("turn usage = %+v, want fixer on %s with %d tokens", turns, testFixerProfile, 11*starts)
	}
	if resolved && (turns[0].Role != resolverRole || turns[0].Profile != testProfile || turns[0].Usage["model-a"].Input != 7 || !turns[0].Final) {
		t.Fatalf("resolver usage = %+v, want separate resolver usage", turns[0])
	}
}

// A fixer must amend the last PR commit and push the exact head that passed.
func TestRebaseFixerFoldsAndChecksCleanAndResolvedRebases(t *testing.T) {
	bin := buildHarnessExecutable(t)
	for _, resolved := range []bool{false, true} {
		name := "clean"
		if resolved {
			name = "resolved"
		}
		t.Run(name, func(t *testing.T) {
			var f *rebaseFixture
			if resolved {
				f = conflictFixture(t, rebasePrepare, fixerCheck)
			} else {
				f = startRebaseFixture(t, rebasePrepare, fixerCheck,
					map[string]string{"topic-shell": "1"}, map[string]string{"onto-only": "1"})
			}
			r, p := f.repo.r, f.repo
			fixtureGit(t, p.source, "checkout", rebaseBranch)
			writeTestFile(t, filepath.Join(p.source, "last"), "last change")
			fixtureGit(t, p.source, "add", "last")
			fixtureGit(t, p.source, "commit", "--author=Last Author <last@example.invalid>", "--date=2020-01-01T12:34:56+02:00",
				"-m", "last change", "-m", "Keep this paragraph")
			fixtureGit(t, p.source, "push", p.remote, "HEAD:refs/heads/"+rebaseBranch)
			f.head = strings.TrimSpace(fixtureGit(t, p.source, "rev-parse", "HEAD"))
			f.branch.head = f.head

			fix := fake.New(bin, rebaseScript("repair", "fixed", fixedResult, "done", 11))
			resolve := fake.New(bin, rebaseScript("first", "resolved", resolvedResult, "done", 7))
			h := &rebaseHarness{
				Harness: fix,
				script: func(brief string) agent.Harness {
					if strings.Contains(brief, "Failed checks:") {
						return fix
					}
					return resolve
				},
			}
			useFixer(f, h)
			baseNix, topicNix := newFakeNix(t), newFakeNix(t)
			baseNix.vars["TEST_SHELL"], topicNix.vars["TEST_SHELL"] = "base", "topic"
			r.nix = func(ctx context.Context, args []string, log io.Writer) ([]byte, error) {
				if args[0] == "print-dev-env" {
					source, err := url.Parse(args[len(args)-1])
					if err != nil {
						return nil, err
					}
					if _, err := os.Stat(filepath.Join(source.Path, "topic-shell")); err == nil {
						return topicNix.run(ctx, args, log)
					}
				}
				return baseNix.run(ctx, args, log)
			}
			manager := r.units.(*processUnits)
			checked := make(chan string, 2)
			r.units = checkedTreeUnits{
				units:   manager,
				checked: checked,
				beforeCheck: func() error {
					var count int
					if err := r.db.QueryRow("SELECT COUNT(*) FROM pushes").Scan(&count); err != nil {
						return err
					}
					if count != 0 {
						t.Error("push already recorded at check start")
					}
					return nil
				},
			}
			f.want(t)
			id := f.grant(t, t.Context(), false)
			if resolved {
				f.advanceRebaseTurn(t)
			}
			waitForAttempts(t, r)
			begin := waitFor(t, checked)
			argv := manager.spec(unitPrefix + id).Argv
			if len(argv) == 0 {
				t.Fatal("fixer did not start")
			}
			_, env := unwrapSandbox(argv)
			f.advanceRebaseTurn(t)
			folded := waitFor(t, checked)
			starts := 1
			if resolved {
				starts++
			}
			if len(h.briefs) != starts || manager.startCount(unitPrefix+id) != starts || !slices.Contains(env, "TEST_SHELL=topic") {
				t.Fatalf("model briefs = %v, environment = %v, want one fixer in the rebased shell", h.briefs, env)
			}
			for _, want := range []string{f.onto, begin, "Keep this paragraph", "rebase broke the check"} {
				if !strings.Contains(h.briefs[starts-1], want) {
					t.Errorf("fixer brief lacks %q: %s", want, h.briefs[starts-1])
				}
			}
			f.applyPush(t)
			record := f.complete(t, id, true)
			requireFixerUsage(t, record, 1, resolved)
			if head, moves := f.branch.state(); moves != 1 || head != folded || record.RebaseResult.Commit != folded ||
				!record.RebaseResult.FixerFolded || begin == folded {
				t.Fatalf("checked %s then %s, moved to %s %d times, result %+v", begin, folded, head, moves, record.RebaseResult)
			}
			format := []string{"log", "-2", "--format=%an <%ae> %ai%n%B"}
			if original, replayed := fixtureGit(t, p.source, append(format, f.head)...), fixtureGit(t, p.remote, append(format, folded)...); original != replayed {
				t.Fatalf("replayed author, date and message = %q, want %q", replayed, original)
			}
			parent := fixtureGit(t, p.r.layout.mirror(), "rev-parse", begin+"^")
			if fixtureGit(t, p.remote, "rev-parse", folded+"^") != parent ||
				strings.TrimSpace(fixtureGit(t, p.remote, "rev-list", "--count", f.onto+".."+folded)) != "2" {
				t.Fatal("fold changed the earlier rebased commit or the PR commit count")
			}
			if _, known, err := f.sys.store.CommitEnvironment(t.Context(), folded); err != nil || !known {
				t.Fatalf("passing folded head has no check environment (%v)", err)
			}
			log, err := os.ReadFile(filepath.Join(r.layout.reportsDir("1", id), "rebase-check.err"))
			if err != nil || !strings.Contains(string(log), "first failure diagnostic") {
				t.Fatalf("first check log = %q (%v)", log, err)
			}
		})
	}
}

// Failed fixer edits must never escape the runner, and the original failed
// check must not be mistaken for gate evidence on the branch.
func TestRebaseFixerPushesOriginalOnFailure(t *testing.T) {
	bin := buildHarnessExecutable(t)
	for _, tc := range []struct {
		name, path, contents, body, end string
		starts, checks                  int
	}{
		{"failed turn", "repair", "fixed", fixedResult, "failed", 1, 1},
		{"invalid repair", "repair", "fixed", `{"status":"judgment","reason":null}`, "done", 2, 1},
		{"no edit", "", "", fixedResult, "done", 1, 1},
		{"still red", "repair", "broken", fixedResult, "done", 1, 2},
		{"broken shell", brokenFile, "broken", fixedResult, "done", 1, 1},
		{"sign-in", "repair", signInFixtureValue, fixedResult, "done", 1, 1},
		{"role unavailable", "", "", fixedResult, "done", 0, 1},
		{"service launch failure", "repair", "fixed", fixedResult, "done", 0, 1},
		{"sandbox launch failure", "repair", "fixed", fixedResult, "done", 0, 1},
		{"capture deadline", "repair", "fixed", fixedResult, "done", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startRebaseFixture(t, rebasePrepare, fixerCheck,
				map[string]string{"topic-only": "1"}, map[string]string{"onto-only": "1"})
			r := f.repo.r
			adapter := fake.New(bin, rebaseScript(tc.path, tc.contents, tc.body, tc.end, 11))
			if tc.name == "sign-in" {
				adapter = adapter.WithSignIn(signInFixturePath)
				writeSignInFixture(t, r.cfg.Root, signInFixtureValue)
			}
			useFixer(f, &rebaseHarness{Harness: adapter, script: func(string) agent.Harness { return adapter }})
			manager := r.units.(*processUnits)
			checked := make(chan string, 2)
			checkUnits := checkedTreeUnits{units: manager, checked: checked}
			switch tc.name {
			case "role unavailable":
				r.loadRole = func(string) (*roles.Template, error) { return nil, fmt.Errorf("role unavailable") }
			case "service launch failure":
				r.cfg.Services = map[string]Service{"tracker": {Uses: func(*roles.Template) bool { return true }}}
				writeTestFile(t, filepath.Dir(r.layout.servicesDir("attempt")), "blocks the services directory")
			case "sandbox launch failure":
				// The check already built its sandbox command. The fixer cannot build its own.
				checkUnits.beforeCheck = func() error { return os.Remove(r.cfg.Sandbox.CABundle) }
			}
			r.units = checkUnits
			f.want(t)
			id := f.grant(t, t.Context(), false)
			waitForAttempts(t, r)
			first := waitFor(t, checked)
			var capturing string
			if tc.name == "capture deadline" {
				capturing = stallFixerCapture(t, f, id)
			}
			for range tc.starts {
				f.advanceRebaseTurn(t)
			}
			if capturing != "" {
				if _, err := os.Stat(capturing); err != nil {
					t.Fatalf("fixer did not reach the stalled snapshot: %v", err)
				}
			}
			if manager.startCount(checkPrefix+id) != tc.checks || manager.startCount(unitPrefix+id) != tc.starts {
				t.Fatalf("got %d checks and %d fixer units, want %d and %d",
					manager.startCount(checkPrefix+id), manager.startCount(unitPrefix+id), tc.checks, tc.starts)
			}
			f.applyPush(t)
			record := f.complete(t, id, true)
			if tc.starts > 0 {
				requireFixerUsage(t, record, tc.starts, false)
			}
			if head, moves := f.branch.state(); moves != 1 || head != first ||
				record.RebaseResult == nil || record.RebaseResult.Status != "pushed" || record.RebaseResult.Commit != first || record.RebaseResult.FixerFolded {
				t.Fatalf("first check ran on %s, branch moved %d times to %s, result %+v", first, moves, head, record.RebaseResult)
			}
			if env, known, err := f.sys.store.CommitEnvironment(t.Context(), first); err != nil || known {
				t.Fatalf("failed check returned environment %q, known %t (%v)", env, known, err)
			}
		})
	}
}

// Delay Git's snapshot of the fixer checkout while keeping the lease live.
func stallFixerCapture(t *testing.T, f *rebaseFixture, id string) string {
	t.Helper()
	r := f.repo.r
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "capturing")
	if err := os.Symlink(git, filepath.Join(dir, "real-git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SETER_TEST_FIXER_WORKTREE", r.layout.rebaseWorktree(f.repo.lease))
	t.Setenv("SETER_TEST_CAPTURE_MARKER", marker)
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(`#!/bin/sh
if test "$1" = -C && test "$2" = "$SETER_TEST_FIXER_WORKTREE" && test "$7" = read-tree; then
	: > "$SETER_TEST_CAPTURE_MARKER"
	exec sleep 60
fi
exec "${0%/*}/real-git" "$@"
`), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	r.mu.Lock()
	r.attempts[id].lease.CommandTimeoutMillis = 1000
	r.mu.Unlock()
	return marker
}

// Judgment must survive a restart with the original report and no push.
func TestRebaseFixerHandsOverJudgmentAfterRestart(t *testing.T) {
	f := startRebaseFixture(t, rebasePrepare, fixerCheck,
		map[string]string{"topic-only": "1"}, map[string]string{"onto-only": "1"})
	r := f.repo.r
	adapter := fake.New(buildHarnessExecutable(t), rebaseScript("repair", "fixed",
		`{"status":"judgment","reason":"Choose the expected behaviour"}`, "done", 11))
	useFixer(f, &rebaseHarness{Harness: adapter, script: func(string) agent.Harness { return adapter }})
	manager := r.units.(*processUnits)
	f.want(t)
	id := f.grant(t, t.Context(), false)
	waitForAttempts(t, r)
	dir := r.layout.rebaseWorktree(f.repo.lease)
	if edit, err := os.ReadFile(filepath.Join(dir, "repair")); err != nil || string(edit) != "fixed" {
		t.Fatalf("fixer edit before handover = %q (%v)", edit, err)
	}
	f.reloadRebaseRunner(t, t.Context(), manager)
	f.advanceRebaseTurn(t)
	record := f.complete(t, id, false)
	requireFixerUsage(t, record, 1, false)
	if record.RebaseResult == nil || record.RebaseResult.Status != "checks" ||
		!strings.Contains(record.RebaseResult.Report, "rebase broke the check") {
		t.Fatalf("handover has no original failed checks: %+v", record.RebaseResult)
	}
	if manager.startCount(unitPrefix+id) != 1 || manager.startCount(checkPrefix+id) != 1 {
		t.Fatal("judgment reran the fixer or the check")
	}
	waitForAttempts(t, f.repo.r)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("judgment left the fixer's worktree behind (%v)", err)
	}
}

// A fixer must not start over at any of the boundaries between its unit,
// the capture of its edit, the folded check and delivery of the result.
func TestRebaseFixerSurvivesRestarts(t *testing.T) {
	f := startRebaseFixture(t, rebasePrepare, fixerCheck,
		map[string]string{"topic-only": "1"}, map[string]string{"onto-only": "1"})
	r := f.repo.r
	fixtureGit(t, f.repo.source, "checkout", rebaseBranch)
	f.head = testRepo(t).commitCurrent(t, rebaseBranch, map[string]string{"last": "last commit"})
	f.branch.head = f.head
	manager := r.units.(*processUnits)
	firstCheck := make(chan string, 1)
	r.units = checkedTreeUnits{units: manager, checked: firstCheck}
	release := filepath.Join(t.TempDir(), "release")
	adapter := fake.New(buildHarnessExecutable(t), rebaseScript("repair", "fixed", fixedResult, "done", 11)).WithPause(2, release)
	useFixer(f, &rebaseHarness{Harness: adapter, script: func(string) agent.Harness { return adapter }})
	f.want(t)
	t.Setenv("GIT_COMMITTER_DATE", "2020-01-01T00:00:00Z")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	id := f.grant(t, ctx, false)
	first := waitFor(t, firstCheck)
	waitUntil(t, "running fixer unit", func() bool { return manager.startCount(unitPrefix+id) == 1 })
	cancel()
	waitForAttempts(t, r)

	f.reloadRebaseRunner(t, t.Context(), manager)
	writeTestFile(t, release, "done")
	waitForAttempts(t, f.repo.r)
	f.reloadRebaseRunner(t, t.Context(), manager)
	r = f.repo.r
	waitForAttempts(t, r)
	t.Setenv("GIT_COMMITTER_DATE", "2020-01-02T00:00:00Z")
	checked := make(chan string, 1)
	r.units = checkedTreeUnits{units: manager, checked: checked, interrupt: true}
	ctx, cancelCheck := context.WithCancel(t.Context())
	defer cancelCheck()
	if err := r.upload(ctx); err != nil {
		t.Fatal(err)
	}
	folded := waitFor(t, checked)
	waitUntil(t, "running folded check", func() bool { return manager.startCount(checkPrefix+id) == 2 })
	var intents int
	if err := r.db.QueryRow("SELECT COUNT(*) FROM pushes").Scan(&intents); err != nil || intents != 0 {
		t.Fatalf("runner recorded %d push intents before the folded check passed (%v)", intents, err)
	}
	if parent, originalParent := fixtureGit(t, r.layout.mirror(), "rev-parse", folded+"^"),
		fixtureGit(t, r.layout.mirror(), "rev-parse", first+"^"); parent != originalParent || folded == first {
		t.Fatalf("folded check saw %s with parent %q, first check saw %s with parent %q", folded, parent, first, originalParent)
	}
	cancelCheck()
	waitForAttempts(t, r)
	f.reloadRebaseRunner(t, t.Context(), manager)
	syncOnce(t, f.repo.r)
	waitForAttempts(t, f.repo.r)
	f.reloadRebaseRunner(t, t.Context(), manager)
	f.applyPush(t)
	report := onlyReport(t, f.repo.r)
	record := f.complete(t, id, true)
	requireFixerUsage(t, record, 1, false)
	if manager.startCount(unitPrefix+id) != 1 || manager.startCount(checkPrefix+id) != 3 ||
		record.RebaseResult == nil || record.RebaseResult.Status != "pushed" || record.RebaseResult.Commit != folded {
		t.Fatalf("restarted fixer ran %d model units and %d checks, result %+v",
			manager.startCount(unitPrefix+id), manager.startCount(checkPrefix+id), record.RebaseResult)
	}
	after := f.replayRebaseReport(t, report, record)
	requireFixerUsage(t, after, 1, false)
}

func TestRebaseChecksAndPushesCheckedCommit(t *testing.T) {
	f := startRebaseFixture(t, rebasePrepare, rebaseCheck,
		map[string]string{"topic-only": "topic\n"}, map[string]string{"onto-only": "onto\n", "both": "same\n"})
	r, p := f.repo.r, f.repo
	fixtureGit(t, p.source, "checkout", rebaseBranch)
	// This commit becomes empty on the new base. Its author and whole message
	// still belong to the PR.
	writeTestFile(t, filepath.Join(p.source, "both"), "same\n")
	fixtureGit(t, p.source, "add", "both")
	fixtureGit(t, p.source, "commit", "--author=Second Author <second@example.invalid>", "--date=2001-02-03T04:05:06+07:00",
		"-m", "Second commit", "-m", "Message body")
	fixtureGit(t, p.source, "push", p.remote, "HEAD:refs/heads/"+rebaseBranch)
	f.head = strings.TrimSpace(fixtureGit(t, p.source, "rev-parse", "HEAD"))
	f.branch.head = f.head

	editPath := filepath.Join(p.worktree, "unfinished")
	writeTestFile(t, editPath, "author's uncommitted edit")
	checked := make(chan string, 1)
	r.units = checkedTreeUnits{units: r.units, checked: checked}
	f.want(t)
	id := f.grant(t, t.Context(), true)
	waitForAttempts(t, r)
	if req := requestOnce(t, r); !req.GetBuildQueued() || r.attempts[id].rebased == "" || len(checked) != 0 {
		t.Fatalf("clean replay did not finish pass 1 and wait for build: %v", req)
	}
	r.mu.Lock()
	r.held["build"]--
	err := r.startWaiting(t.Context())
	r.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, r)
	commit := waitFor(t, checked)
	if p.remoteRefs(t)[p.ref()] != "" {
		t.Fatal("runner pushed before a token was issued")
	}
	f.applyPush(t)
	record := f.complete(t, id, true)
	if record.Outcome != measures.OutcomeDone || record.RebaseResult == nil ||
		record.RebaseResult.Status != "pushed" || record.RebaseResult.Commit != commit ||
		p.remoteRefs(t)[p.ref()] != commit {
		t.Fatalf("result %+v, want the checked and pushed commit %s", record.RebaseResult, commit)
	}
	if head, updates := f.branch.state(); head != commit || updates != 1 {
		t.Fatalf("branch head %q after %d updates, want %q after one", head, updates, commit)
	}
	gitLog := []string{"log", "-2", "--format=%an <%ae> %ai%n%B"}
	original := fixtureGit(t, p.source, append(gitLog, f.head)...)
	rebased := fixtureGit(t, p.remote, append(gitLog, commit)...)
	if original != rebased || strings.TrimSpace(fixtureGit(t, p.remote, "rev-parse", commit+"~2")) != f.onto {
		t.Fatalf("replayed commits did not keep both authors and messages: %q, want %q", rebased, original)
	}
	if edit, err := os.ReadFile(editPath); err != nil || string(edit) != "author's uncommitted edit" {
		t.Fatalf("rebase lost the worktree edit: %q (%v)", edit, err)
	}
}

// An oversized first patch must leave later paths their evidence and report its cut.
func TestRebaseReportsConflictsWithoutBuildSlot(t *testing.T) {
	const oversized = "a-oversized"
	repo := testRepo(t)
	repo.commit(t, "main", map[string]string{"content": "base\n", "deleted": "base\n", oversized: "base\n"})
	f := startRebaseFixture(t, rebasePrepare, "exit 99",
		map[string]string{"content": "topic\n", oversized: strings.Repeat("é", rebaseConflictBytes) + "\n"},
		map[string]string{"content": "main\n", "deleted": "modified\n", oversized: "main\n"})
	p := f.repo
	fixtureGit(t, p.source, "checkout", rebaseBranch)
	fixtureGit(t, p.source, "rm", "deleted")
	fixtureGit(t, p.source, "commit", "--amend", "--no-edit")
	fixtureGit(t, p.source, "push", "--force", p.remote, "HEAD:refs/heads/"+rebaseBranch)
	f.head = strings.TrimSpace(fixtureGit(t, p.source, "rev-parse", "HEAD"))
	f.branch.head = f.head
	f.want(t)
	id := f.grant(t, t.Context(), true)
	waitForAttempts(t, p.r)
	result := onlyReport(t, p.r).GetResult().GetRebase()
	// The oversized path comes first and receives roughly one third of the budget.
	if size := proto.Size(result); size > rebaseConflictBytes || size < rebaseConflictBytes/4 {
		t.Fatalf("encoded conflict is %d bytes, want a substantial patch prefix within the bound", size)
	}
	record := f.complete(t, id, false)
	got := record.RebaseResult
	if record.Outcome != measures.OutcomeDone || got == nil || got.Status != "conflict" ||
		got.Commit != f.head || len(got.Conflicts) != 3 {
		t.Fatalf("conflicted rebase = %+v", record)
	}
	text := make(map[string]string)
	for _, conflict := range got.Conflicts {
		text[conflict.Path] = conflict.Text
		if want := conflict.Path == oversized; conflict.Truncated != want {
			t.Errorf("conflict %q truncated = %t, want %t", conflict.Path, conflict.Truncated, want)
		}
	}
	if !strings.Contains(text["content"], "<<<<<<<") || !strings.Contains(text["content"], "topic") ||
		!strings.Contains(text["deleted"], "modify/delete") {
		t.Fatalf("missing conflict evidence: content %q, deleted %q", text["content"], text["deleted"])
	}
	if text[oversized] == "" {
		t.Fatal("oversized path is missing conflict evidence")
	}
}

func TestRebaseReportsEnvironmentAndCheckFailures(t *testing.T) {
	for _, tc := range []struct {
		name, broken, prepare, check, status, diagnostic string
	}{
		{"topic shell", "topic", rebasePrepare, "exit 99", "environment", "nix log line 100"},
		{"default shell", "main", rebasePrepare, "exit 99", "", "nix log line 100"},
		{"prepare", "", "echo 'dependency unavailable' >&2; exit 3", "exit 99", "environment", "dependency unavailable"},
		{"check failure", "", rebasePrepare, `printf '{"status":"fail","summary":"mechanical failure"}'; exit 1`, "checks", "mechanical failure"},
		{"invalid report", "", rebasePrepare, "printf invalid", "checks", "invalid character"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			topic, main := map[string]string{"topic-only": "topic"}, map[string]string{"onto-only": "onto"}
			switch tc.broken {
			case "topic":
				topic[brokenFile] = "broken"
			case "main":
				main[brokenFile] = "broken"
			}
			f := startRebaseFixture(t, tc.prepare, tc.check, topic, main)
			f.turns = []controlplane.TurnGrant{{Role: fixerRole, Profile: testFixerProfile}}
			if tc.status != "checks" {
				// Environment failures must hand over even with a fixer available.
				f.repo.r.cfg.Slots["agent"] = 1
			}
			f.want(t)
			id := f.grant(t, t.Context(), false)
			waitForAttempts(t, f.repo.r)
			record := f.complete(t, id, false)
			if tc.status == "" {
				tree := strings.TrimSpace(fixtureGit(t, f.repo.source, "rev-parse", f.onto+"^{tree}"))
				if record.RebaseResult != nil || record.Outcome != measures.OutcomeStopped ||
					!strings.Contains(record.EnvironmentError, tc.diagnostic) || f.repo.r.hold == nil || f.repo.r.hold.tree != tree {
					t.Fatalf("default shell did not hold on the base tree: %+v", record)
				}
				return
			}
			got := record.RebaseResult
			if record.Outcome != measures.OutcomeDone || record.EnvironmentError != "" || f.repo.r.hold != nil ||
				got == nil || got.Status != tc.status || !strings.Contains(got.Log+got.Report, tc.diagnostic) {
				t.Fatalf("rebase result = %+v, want %s with %q", got, tc.status, tc.diagnostic)
			}
		})
	}
}

// A failing base with no PR commit has no commit for the fixer to amend.
func TestRebaseFixerNeedsACommitToFoldInto(t *testing.T) {
	f := startRebaseFixture(t, rebasePrepare, fixerCheck,
		map[string]string{"topic-only": "1"}, map[string]string{"onto-only": "1"})
	fixtureGit(t, f.repo.source, "checkout", "main")
	fixtureGit(t, f.repo.source, "merge", "--no-ff", "-m", "Include the PR commit", rebaseBranch)
	fixtureGit(t, f.repo.source, "push", f.repo.remote, "HEAD:refs/heads/main")
	f.onto = strings.TrimSpace(fixtureGit(t, f.repo.source, "rev-parse", "HEAD"))
	f.configure(t, rebasePrepare, fixerCheck)
	f.turns = []controlplane.TurnGrant{{Role: fixerRole, Profile: testFixerProfile}}
	f.repo.r.cfg.Slots["agent"] = 1
	f.want(t)
	id := f.grant(t, t.Context(), false)
	waitForAttempts(t, f.repo.r)
	record := f.complete(t, id, false)
	if record.RebaseResult == nil || record.RebaseResult.Status != "checks" || len(record.Turns) != 0 {
		t.Fatalf("rebase with no commit to fold = %+v, turns %+v", record.RebaseResult, record.Turns)
	}
}

// A fenced rebase may retain its attempt ref. Its old result cannot become
// the WorkItem's result or move the branch after a replacement is granted.
func TestRebaseLatePushAndResultAreFenced(t *testing.T) {
	f := startRebaseFixture(t, rebasePrepare, rebaseCheck,
		map[string]string{"topic-only": "topic"}, map[string]string{"onto-only": "onto"})
	f.want(t)
	id := f.grant(t, t.Context(), false)
	waitForAttempts(t, f.repo.r)
	f.sys.reconcile(t, "a", time.Duration(f.repo.lease.GetTimeLeftMillis())*time.Millisecond+time.Second)
	f.sys.check(t, id, measures.StateExpired)
	f.want(t)
	next, err := f.sys.leases.Sync(t.Context(), "b", controlplane.SyncReport{
		FreeSlots: map[string]int{"build": 1},
		Labels:    []string{"system/x86_64-linux"},
	})
	if err != nil || len(next.Granted) != 1 || next.Granted[0].Generation <= f.repo.lease.GetGeneration() {
		t.Fatalf("no replacement writer: %+v (%v)", next, err)
	}

	f.applyPush(t)
	syncOnce(t, f.repo.r)
	record := f.sys.check(t, id, measures.StateSettled)
	pushes, err := f.sys.store.Pushes(t.Context(), id)
	if err != nil || len(pushes) != 1 || pushes[0].Outcome != controlplane.PushHeld {
		t.Fatalf("late pushes = %+v (%v), want one held push", pushes, err)
	}
	if head, updates := f.branch.state(); head != f.head || updates != 0 || record.RebaseResult != nil ||
		record.Settlement != measures.SettlementFenced {
		t.Fatalf("fenced result %+v, branch %q after %d updates", record.RebaseResult, head, updates)
	}
}

func (f *rebaseFixture) restartRunner(t *testing.T) {
	t.Helper()
	p := f.repo
	cfg := p.r.cfg
	if err := p.r.db.Close(); err != nil {
		t.Fatal(err)
	}
	p.r = testRunner(t, cfg)
	p.r.pushProtocols = []string{"file"}
	f.forbidRole(t)
	if err := p.r.adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Until the atomic finish, restarting can replay both passes. Afterwards it
// must send the stored push and result without rebuilding or pushing twice.
func TestRebaseResumesAcrossRunnerAndControlPlaneRestarts(t *testing.T) {
	f := startRebaseFixture(t, rebasePrepare, rebaseCheck,
		map[string]string{"topic-only": "topic"}, map[string]string{"onto-only": "onto"})
	p := f.repo
	f.want(t)

	// Block pass 1 at its mirror read until shutdown interrupts it.
	ctx, cancel := context.WithCancel(t.Context())
	id := func() string {
		p.r.layout.mu.Lock()
		defer p.r.layout.mu.Unlock()
		defer cancel()
		id := f.grant(t, ctx, false)
		p.r.mu.Lock()
		replaying := p.r.attempts[id].cancelPrepare != nil && p.r.held["build"] == 0
		p.r.mu.Unlock()
		if !replaying || requestOnce(t, p.r).GetBuildQueued() {
			t.Fatal("pass 1 did not start without build capacity")
		}
		cancel()
		waitForAttempts(t, p.r)
		return id
	}()
	f.restartRunner(t)

	// A second shutdown interrupts the running check without ending the lease.
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	checked := make(chan string, 1)
	units := p.r.units.(*processUnits)
	p.r.units = checkedTreeUnits{units: units, checked: checked, interrupt: true}
	if err := p.r.sync(ctx); err != nil {
		t.Fatal(err)
	}
	_ = waitFor(t, checked)
	waitUntil(t, "the rebase check to start", func() bool { return units.startCount(checkPrefix+id) == 1 })
	req := requestOnce(t, p.r)
	if req.GetBuildQueued() || req.GetFreeSlots()["build"] != 0 {
		t.Fatalf("running check did not hold the one build slot: %v", req)
	}
	cancel()
	waitForAttempts(t, p.r)
	if result := onlyReport(t, p.r).GetResult(); result != nil {
		t.Fatalf("interrupted lease reported %v", result)
	}

	f.restartRunner(t)
	syncOnce(t, p.r)
	waitForAttempts(t, p.r)
	result := p.r.attempts[id].result
	commit := result.GetRebase().GetCommit()
	if result.GetRebase().GetStatus() != "pushed" || commit == "" {
		t.Fatalf("restarted rebase did not finish: %v", result)
	}
	f.restartRunner(t)
	if p.r.attempts[id].phase != ended || !proto.Equal(result, p.r.attempts[id].result) {
		t.Fatal("restart after finish lost the recorded result")
	}

	f.applyPush(t)
	report := onlyReport(t, p.r)
	f.complete(t, id, true)
	key := controlplane.Key{Kind: controlplane.Attempt, ID: id}
	before, err := f.sys.store.Get(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.sys.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := controlplane.Open(t.Context(), f.sys.path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	f.sys.store, f.sys.leases = reopened, controlplane.NewLeases(reopened, controlplane.LeaseConfig{})

	call, endCall := p.r.apiContext(t.Context())
	defer endCall()
	replay := requestOnce(t, p.r)
	replay.Attempts = []*apiv1.AttemptReport{report}
	replay.Pushes = []*apiv1.PushReport{{
		AttemptId:  id,
		Generation: report.GetGeneration(),
		Number:     1,
		Commit:     commit,
		Replaces:   f.head,
		Kind:       pushPassing,
	}}
	if _, err := f.sys.client.Sync(call, replay); err != nil {
		t.Fatal(err)
	}
	after, err := reopened.Get(t.Context(), key)
	if err != nil || before.Revision != after.Revision {
		t.Fatalf("result replay changed attempt revision %d to %d (%v)", before.Revision, after.Revision, err)
	}
	records, err := reopened.WorkItemAttempts(t.Context(), "1")
	if err != nil || len(records) != 1 || records[0].RebaseResult == nil || records[0].RebaseResult.Commit != commit {
		t.Fatalf("reopened store lost the one result: %+v (%v)", records, err)
	}
	pushes, err := reopened.Pushes(t.Context(), id)
	if err != nil || len(pushes) != 1 || pushes[0].Outcome != controlplane.PushMoved {
		t.Fatalf("replayed pushes = %+v (%v), want one moved push", pushes, err)
	}
	var local int
	if err := p.r.db.QueryRow("SELECT COUNT(*) FROM pushes").Scan(&local); err != nil || local != 1 {
		t.Fatalf("runner has %d pushes (%v), want one", local, err)
	}
	if head, updates := f.branch.state(); head != commit || updates != 1 {
		t.Fatalf("branch = %q after %d moves, want %s after one", head, updates, commit)
	}
}

// A split directory rename can cause a Git conflict with no unmerged entries.
// Its logical conflict still answers the lease with the path and Git's text.
func TestRebaseReportsDirectoryRenameConflict(t *testing.T) {
	repo := testRepo(t)
	for _, dir := range []string{"old", "one", "two"} {
		if err := os.Mkdir(filepath.Join(repo.source, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	repo.commit(t, "main", map[string]string{"old/first": "one\n", "old/second": "two\n"})
	f := startRebaseFixture(t, rebasePrepare, "exit 99",
		map[string]string{"topic-only": "topic"}, map[string]string{"old/third": "three\n"})
	p := f.repo
	fixtureGit(t, p.source, "checkout", rebaseBranch)
	fixtureGit(t, p.source, "mv", "old/first", "one")
	fixtureGit(t, p.source, "mv", "old/second", "two")
	fixtureGit(t, p.source, "commit", "--amend", "--no-edit")
	fixtureGit(t, p.source, "push", "--force", p.remote, "HEAD:refs/heads/"+rebaseBranch)
	f.head = strings.TrimSpace(fixtureGit(t, p.source, "rev-parse", "HEAD"))
	f.branch.head = f.head
	f.want(t)
	id := f.grant(t, t.Context(), true)
	waitForAttempts(t, p.r)
	got := f.complete(t, id, false).RebaseResult
	if got == nil || got.Status != "conflict" || len(got.Conflicts) != 1 ||
		got.Conflicts[0].Path != "old" || !strings.Contains(got.Conflicts[0].Text, "directory rename split") {
		t.Fatalf("directory rename conflict = %+v", got)
	}
}

// The fake executable runs without namespaces. Map its write directory to the
// resolver's checkout and use the brief to select the script for a conflict.
type rebaseHarness struct {
	agent.Harness
	dir    string
	script func(string) agent.Harness
	briefs []string
}

func (h *rebaseHarness) Prepare(spec agent.Spec) (agent.Launch, error) {
	h.briefs = append(h.briefs, spec.Brief)
	dirs, err := filepath.Glob(filepath.Join(h.dir, "rebase-*"))
	if err != nil || len(dirs) != 1 {
		return agent.Launch{}, fmt.Errorf("want one rebase worktree, found %v (%v)", dirs, err)
	}
	spec.Dirs = slices.Clone(spec.Dirs)
	spec.Dirs[0].Path = dirs[0]
	return h.script(spec.Brief).Prepare(spec)
}

func (h *rebaseHarness) SignInSecrets(path string, contents []byte) ([]string, error) {
	return h.Harness.(agent.SignInReader).SignInSecrets(path, contents)
}

func useResolver(f *rebaseFixture, harness *rebaseHarness) {
	f.turns = []controlplane.TurnGrant{{Role: resolverRole, Profile: testProfile}}
	f.repo.r.cfg.Slots["agent"] = 1
	f.repo.r.cfg.Harnesses["test"] = harness
	f.repo.r.loadRole = roles.Load
	harness.dir = filepath.Dir(f.repo.worktree)
}

func rebaseScript(path, contents, result, end string, tokens int) []byte {
	var script []byte
	if path != "" {
		script = rebaseFile(path, contents)
	}
	return fmt.Appendf(script, "{\"Kind\":\"usage\",\"UsageDelta\":{\"ModelID\":\"model-a\",\"Input\":%d}}\n"+
		"{\"Kind\":\"result\",\"Result\":%s}\n{\"Kind\":\"end\",\"End\":%q}\n", tokens, result, end)
}

func rebaseFile(path, contents string) []byte {
	line, _ := json.Marshal(map[string]any{"Kind": "file", "File": map[string]any{"Dir": 0, "Path": path, "Contents": contents}})
	return append(line, '\n')
}

const resolvedResult = `{"status":"resolved","reason":null}`

func conflictFixture(t *testing.T, prep, check string) *rebaseFixture {
	t.Helper()
	testRepo(t).commit(t, "main", map[string]string{"first": "base\n", "second": "base\n"})
	return startRebaseFixture(t, prep, check,
		map[string]string{"first": "topic\n", "topic-shell": "1\n"},
		map[string]string{"first": "main\n", "second": "main\n", "main-shell": "1\n"})
}

func (f *rebaseFixture) advanceRebaseTurn(t *testing.T) {
	t.Helper()
	r := f.repo.r
	waitForAttempts(t, r)
	syncOnce(t, r) // The next step waits for the turn's events.
	syncOnce(t, r)
	waitForAttempts(t, r)
}

func requireResolverUsage(t *testing.T, record controlplane.AttemptRecord, input int64) {
	t.Helper()
	if len(record.Turns) != 1 || record.Turns[0].Role != resolverRole ||
		record.Turns[0].Profile != testProfile || record.Turns[0].Usage["model-a"].Input != input {
		t.Fatalf("resolver usage = %+v, want %d input tokens", record.Turns, input)
	}
}

func TestRebaseResolverUsesBaseShellAndChecksBothResolutions(t *testing.T) {
	f := conflictFixture(t, rebasePrepare, `
test "$TEST_SHELL" = "topic"
test "$(cat first)" = "first resolved"
test "$(cat second)" = "second resolved"
test -f example-markers
printf '{"status":"pass","summary":"checked both resolutions"}'
`)
	r, p := f.repo.r, f.repo
	fixtureGit(t, p.source, "checkout", rebaseBranch)
	writeTestFile(t, filepath.Join(p.source, "second"), "topic\n")
	fixtureGit(t, p.source, "add", "second")
	fixtureGit(t, p.source, "commit", "--author=Resolver Fixture <fixture@example.invalid>", "-m", "second change", "-m", "Keep this message")
	fixtureGit(t, p.source, "push", p.remote, "HEAD:refs/heads/"+rebaseBranch)
	f.head = strings.TrimSpace(fixtureGit(t, p.source, "rev-parse", "HEAD"))
	f.branch.head = f.head
	edit := filepath.Join(p.worktree, "uncommitted")
	writeTestFile(t, edit, "keep this edit")

	bin := buildHarnessExecutable(t)
	h := &rebaseHarness{
		Harness: fake.New(bin, nil),
		script: func(brief string) agent.Harness {
			if strings.Contains(brief, `### "second"`) {
				return fake.New(bin, rebaseScript("second", "second resolved\n", resolvedResult, "done", 13))
			}
			script := rebaseFile("example-markers", "<<<<<<< example\n=======\n>>>>>>> example\n")
			return fake.New(bin, append(script, rebaseScript("first", "first resolved\n", resolvedResult, "done", 7)...))
		},
	}
	useResolver(f, h)
	baseNix, topicNix := newFakeNix(t), newFakeNix(t)
	baseNix.vars["TEST_SHELL"], topicNix.vars["TEST_SHELL"] = "base", "topic"
	r.nix = func(ctx context.Context, args []string, log io.Writer) ([]byte, error) {
		if args[0] == "print-dev-env" {
			source, err := url.Parse(args[len(args)-1])
			if err != nil {
				return nil, err
			}
			if _, err := os.Stat(filepath.Join(source.Path, "topic-shell")); err == nil {
				return topicNix.run(ctx, args, log)
			}
		}
		return baseNix.run(ctx, args, log)
	}
	manager := r.units.(*processUnits)
	checked := make(chan string, 1)
	r.units = checkedTreeUnits{units: manager, checked: checked}
	f.want(t)
	r.held["agent"] = 1
	id := f.grant(t, t.Context(), false)
	waitForAttempts(t, r)
	r.mu.Lock()
	prepared, build := r.attempts[id].prepared, r.held["build"]
	r.mu.Unlock()
	if prepared == nil || build != 0 || manager.startCount(unitPrefix+id) != 0 {
		t.Fatal("prepared resolver did not wait for agent capacity without holding build")
	}
	if prepared.env.Vars["TEST_SHELL"] != "base" || manager.startCount(checkPrefix+id) != 0 {
		t.Fatal("first resolver did not prepare in the base shell before checks")
	}
	r.mu.Lock()
	r.held["agent"]--
	err := r.startWaiting(t.Context())
	r.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, r)
	t.Setenv("GIT_COMMITTER_DATE", "2020-01-01T00:00:00Z")
	f.advanceRebaseTurn(t)
	// The second conflict's rewritten parent changes on replay.
	t.Setenv("GIT_COMMITTER_DATE", "2020-01-02T00:00:00Z")
	f.advanceRebaseTurn(t)
	commit := waitFor(t, checked)
	if starts := manager.startCount(unitPrefix + id); starts != 2 {
		t.Fatalf("resolver started %d times, want two", starts)
	}
	manager.mu.Lock()
	argv := manager.specs[unitPrefix+id].Argv
	manager.mu.Unlock()
	_, env := unwrapSandbox(argv)
	if !slices.Contains(env, "TEST_SHELL=base") || len(h.briefs) != 2 ||
		!strings.Contains(h.briefs[0], f.onto) || !strings.Contains(h.briefs[1], f.head) {
		t.Fatalf("resolver inputs = %v, briefs %v", env, h.briefs)
	}
	if p.remoteRefs(t)[p.ref()] != "" {
		t.Fatal("rebase pushed before the completed checks")
	}
	f.applyPush(t)
	record := f.complete(t, id, true)
	requireResolverUsage(t, record, 20)
	if record.RebaseResult.Commit != commit || !record.Turns[0].Final {
		t.Fatalf("rebase = %+v, turns = %+v", record.RebaseResult, record.Turns)
	}
	if head, moves := f.branch.state(); head != commit || moves != 1 {
		t.Fatalf("branch is %q after %d moves", head, moves)
	}
	format := []string{"log", "-2", "--format=%an <%ae> %ai%n%B"}
	if original, replayed := fixtureGit(t, p.source, append(format, f.head)...), fixtureGit(t, p.remote, append(format, commit)...); original != replayed {
		t.Fatalf("replayed author/message = %q, want %q", replayed, original)
	}
	if data, err := os.ReadFile(edit); err != nil || string(data) != "keep this edit" {
		t.Fatalf("implementer's edit = %q (%v)", data, err)
	}
}

func TestRebaseResolverHandovers(t *testing.T) {
	bin := buildHarnessExecutable(t)
	const secret = "example-fake-sign-in-value"
	for _, tc := range []struct {
		name, path, contents, body, end, prepare, check, status string
		starts                                                  int
	}{
		{"judgment", "", "", `{"status":"judgment","reason":"Both sides changed the policy"}`, "done", rebasePrepare, "exit 99", "conflict", 1},
		{"markers", "", "", resolvedResult, "done", rebasePrepare, "exit 99", "conflict", 1},
		{"failed turn", "", "", resolvedResult, "failed", rebasePrepare, "exit 99", "conflict", 1},
		{"invalid repair", "", "", `{"status":"judgment","reason":null}`, "done", rebasePrepare, "exit 99", "conflict", 2},
		{"sign-in", "first", secret, resolvedResult, "done", rebasePrepare, "exit 99", "conflict", 1},
		{"broken shell", brokenFile, "broken", resolvedResult, "done", rebasePrepare, "exit 99", "conflict", 1},
		{"prepare failure", "first", "fixed", resolvedResult, "done", "exit 3", "exit 99", "conflict", 1},
		{"check failure", "first", "fixed", resolvedResult, "done", rebasePrepare, `printf '{"status":"fail","summary":"red"}'; exit 1`, "checks", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := conflictFixture(t, tc.prepare, tc.check)
			r := f.repo.r
			script := rebaseScript(tc.path, tc.contents, tc.body, tc.end, 7)
			if tc.path == brokenFile {
				// Prove the error came from the resolved shell, after removing markers.
				script = append(rebaseFile("first", "fixed"), script...)
			}
			adapter := fake.New(bin, script)
			if tc.contents == secret {
				adapter = adapter.WithSignIn("/home/agent/.fixture/sign-in")
				writeTestFile(t, filepath.Join(r.layout.signIns("test"), ".fixture", "sign-in"), secret)
			}
			useResolver(f, &rebaseHarness{Harness: adapter, script: func(string) agent.Harness { return adapter }})
			manager := r.units.(*processUnits)
			f.want(t)
			id := f.grant(t, t.Context(), false)
			if tc.contents == secret {
				waitForAttempts(t, r)
				f.reloadRebaseRunner(t, t.Context(), manager)
			}
			for range tc.starts {
				f.advanceRebaseTurn(t)
			}
			record := f.complete(t, id, false)
			result := record.RebaseResult
			if result == nil || result.Status != tc.status ||
				tc.status == "conflict" && (len(result.Conflicts) != 1 || !strings.Contains(result.Conflicts[0].Text, "<<<<<<<") ||
					strings.Contains(result.Conflicts[0].Text, secret)) {
				t.Fatalf("rebase result = %+v, want %s with original evidence", result, tc.status)
			}
			if manager.startCount(unitPrefix+id) != tc.starts {
				t.Fatalf("resolver launched %d times, want %d", manager.startCount(unitPrefix+id), tc.starts)
			}
			if tc.path == brokenFile && manager.startCount(fetchPrefix+id+"-rebase-check-prepare") != 0 {
				t.Fatal("ran dependency preparation in a broken shell")
			}
			requireResolverUsage(t, record, int64(7*tc.starts))
		})
	}
}

// A resolver that cannot launch still hands over the original conflict.
func TestRebaseResolverLaunchFailureHandsOverConflict(t *testing.T) {
	f := conflictFixture(t, rebasePrepare, "exit 99")
	r := f.repo.r
	adapter := &failLaunchHarness{Harness: fake.New(buildHarnessExecutable(t), nil), failAt: 1}
	useResolver(f, &rebaseHarness{Harness: adapter, script: func(string) agent.Harness { return adapter }})
	f.want(t)
	id := f.grant(t, t.Context(), false)
	waitForAttempts(t, r)
	record := f.complete(t, id, false)
	result := record.RebaseResult
	if record.Outcome != measures.OutcomeDone || result == nil || result.Status != "conflict" ||
		len(result.Conflicts) != 1 || !strings.Contains(result.Conflicts[0].Text, "<<<<<<<") {
		t.Fatalf("rebase result = %+v, want conflict with original evidence", record)
	}
	if starts := r.units.(*processUnits).startCount(unitPrefix + id); starts != 0 || adapter.prepares != 1 {
		t.Fatalf("resolver prepared %d launches and started %d, want one and zero", adapter.prepares, starts)
	}
}

// The API must admit a screened failure even when the result started as a
// conflict hand-over. A failed outcome with a rebase payload is a heartbeat.
func TestRebaseResolverSignInReadFailureEndsLease(t *testing.T) {
	f := conflictFixture(t, rebasePrepare, "exit 99")
	r := f.repo.r
	adapter := fake.New(buildHarnessExecutable(t), rebaseScript("first", "fixed", resolvedResult, "done", 7)).
		WithSignIn(signInFixturePath)
	writeSignInFixture(t, r.cfg.Root, signInFixtureValue)
	useResolver(f, &rebaseHarness{Harness: adapter, script: func(string) agent.Harness { return adapter }})
	f.want(t)
	id := f.grant(t, t.Context(), false)
	waitForAttempts(t, r)

	// Make the declared file unreadable after the turn and before the runner
	// captures the resolution. A directory makes the read fail for any UID.
	path := filepath.Join(r.layout.signIns("test"), ".test", "signin")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	f.advanceRebaseTurn(t)
	record := f.complete(t, id, false)
	if record.Outcome != measures.OutcomeFailed || record.RebaseResult != nil {
		t.Fatalf("screened rebase ended with %q and payload %+v", record.Outcome, record.RebaseResult)
	}
	requireResolverUsage(t, record, 7)
}

func (f *rebaseFixture) reloadRebaseRunner(t *testing.T, ctx context.Context, manager units) {
	t.Helper()
	old := f.repo.r
	if err := old.db.Close(); err != nil {
		t.Fatal(err)
	}
	r := testRunner(t, old.cfg)
	r.units, r.pushProtocols = manager, []string{"file"}
	f.repo.r = r
	if err := r.adopt(ctx); err != nil {
		t.Fatal(err)
	}
}

// A complete event replay from runner_events must still restore sign-in
// screening before the runner captures the resolution.
func TestRebaseResolverRestartWithOnlyTurnEventPending(t *testing.T) {
	bin := buildHarnessExecutable(t)
	for _, tc := range []struct {
		name, contents, status string
	}{
		{"clean resolution", "fixed\n", "pushed"},
		{"sign-in in resolution", signInFixtureValue, "conflict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := conflictFixture(t, rebasePrepare, `test "$(cat first)" = "fixed" || exit 1; printf '{"status":"pass","summary":"resolved"}'`)
			r := f.repo.r
			manager := r.units.(*processUnits)
			release := filepath.Join(t.TempDir(), "release")
			// Pause after the file edit, usage, result and end records.
			adapter := fake.New(bin, rebaseScript("first", tc.contents, resolvedResult, "done", 7)).
				WithSignIn(signInFixturePath).WithPause(4, release)
			writeSignInFixture(t, r.cfg.Root, signInFixtureValue)
			useResolver(f, &rebaseHarness{Harness: adapter, script: func(string) agent.Harness { return adapter }})
			f.want(t)
			id := f.grant(t, t.Context(), false)
			waitUntil(t, "resolver end event before unit exit", func() bool {
				r.mu.Lock()
				defer r.mu.Unlock()
				a := r.attempts[id]
				return a.phase == started && len(a.pending) != 0 && a.pending[len(a.pending)-1].GetKind() == string(agent.EventEnd)
			})
			uploadOnce(t, r)
			writeTestFile(t, release, "done")
			waitForAttempts(t, r)
			a := r.attempts[id]
			if a.phase != waiting || a.eventsTotal != a.eventsAcked+1 ||
				len(a.pending) != 1 || a.pending[0].GetKind() != apitransport.EventTurn {
				t.Fatal("restart requires a waiting rebase with only the runner's turn event unacknowledged")
			}

			f.reloadRebaseRunner(t, t.Context(), manager)
			uploadOnce(t, f.repo.r)
			waitForAttempts(t, f.repo.r)
			wantPush := tc.status == "pushed"
			if wantPush {
				f.applyPush(t)
			}
			record := f.complete(t, id, wantPush)
			if result := record.RebaseResult; result == nil || result.Status != tc.status {
				t.Fatalf("rebase result = %+v, want %s", result, tc.status)
			}
			requireResolverUsage(t, record, 7)
			if starts := manager.startCount(unitPrefix + id); starts != 1 {
				t.Fatalf("restarted lease ran %d resolver units, want one", starts)
			}
		})
	}
}

func TestRebaseResolverSurvivesRestarts(t *testing.T) {
	f := conflictFixture(t, rebasePrepare, `test "$(cat first)" = "fixed"; printf '{"status":"pass","summary":"resolved"}'`)
	r := f.repo.r
	manager := r.units.(*processUnits)
	bin := buildHarnessExecutable(t)
	release := filepath.Join(t.TempDir(), "release")
	adapter := fake.New(bin, rebaseScript("first", "fixed\n", resolvedResult, "done", 7)).WithPause(2, release)
	useResolver(f, &rebaseHarness{Harness: adapter, script: func(string) agent.Harness { return adapter }})
	f.want(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	id := f.grant(t, ctx, false)
	waitUntil(t, "running resolver unit", func() bool { return manager.startCount(unitPrefix+id) == 1 })
	cancel()
	waitForAttempts(t, r)

	f.reloadRebaseRunner(t, t.Context(), manager)
	writeTestFile(t, release, "done")
	waitForAttempts(t, f.repo.r)
	r = f.repo.r
	a := r.attempts[id]
	if a.phase != waiting || a.eventsTotal <= a.eventsAcked || a.rebaseTurns[rebaseTurnKey{resolverRole, f.head}].tree != "" {
		t.Fatal("resolver did not leave the resolution waiting for event acknowledgement")
	}

	f.reloadRebaseRunner(t, t.Context(), manager)
	r = f.repo.r
	waitForAttempts(t, r) // Recover the unacknowledged events before uploading them.
	checked := make(chan string, 1)
	r.units = checkedTreeUnits{units: manager, checked: checked, interrupt: true}
	ctx, cancelCheck := context.WithCancel(t.Context())
	defer cancelCheck()
	if err := r.upload(ctx); err != nil {
		t.Fatal(err)
	}
	_ = waitFor(t, checked)
	waitUntil(t, "running rebase check", func() bool { return manager.startCount(checkPrefix+id) == 1 })
	var intents int
	if err := r.db.QueryRow("SELECT COUNT(*) FROM pushes").Scan(&intents); err != nil || intents != 0 {
		t.Fatalf("runner recorded %d push intents before the check passed (%v)", intents, err)
	}
	cancelCheck()
	waitForAttempts(t, r)
	f.reloadRebaseRunner(t, t.Context(), manager)
	syncOnce(t, f.repo.r)
	waitForAttempts(t, f.repo.r)
	f.reloadRebaseRunner(t, t.Context(), manager)
	f.applyPush(t)
	report := onlyReport(t, f.repo.r)
	record := f.complete(t, id, true)
	requireResolverUsage(t, record, 7)
	if manager.startCount(unitPrefix+id) != 1 || record.RebaseResult.Status != "pushed" {
		t.Fatalf("restarted lease ran %d resolver units and returned %+v", manager.startCount(unitPrefix+id), record.RebaseResult)
	}

	after := f.replayRebaseReport(t, report, record)
	requireResolverUsage(t, after, 7)
}

func (f *rebaseFixture) replayRebaseReport(t *testing.T, report *apiv1.AttemptReport, record controlplane.AttemptRecord) controlplane.AttemptRecord {
	t.Helper()
	id := record.ID
	if err := f.sys.store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(t.Context(), f.sys.path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	f.sys.store, f.sys.leases = store, controlplane.NewLeases(store, controlplane.LeaseConfig{})
	req := requestOnce(t, f.repo.r)
	req.Attempts = []*apiv1.AttemptReport{report}
	req.Pushes = []*apiv1.PushReport{{
		AttemptId:  id,
		Generation: report.GetGeneration(),
		Number:     1,
		Commit:     record.RebaseResult.Commit,
		Replaces:   f.head,
		Kind:       pushPassing,
	}}
	call, done := f.repo.r.apiContext(t.Context())
	defer done()
	if _, err := f.sys.client.Sync(call, req); err != nil {
		t.Fatal(err)
	}
	f.moveBranch(t)
	after := f.sys.check(t, id, measures.StateEnded)
	pushes, err := store.Pushes(t.Context(), id)
	if head, moves := f.branch.state(); err != nil || len(pushes) != 1 || pushes[0].Outcome != controlplane.PushMoved || moves != 1 ||
		head != record.RebaseResult.Commit || !slices.EqualFunc(after.Turns, record.Turns, func(a, b controlplane.TurnRecord) bool {
		return a.Role == b.Role && a.Sequence == b.Sequence
	}) {
		t.Fatalf("replayed lease has pushes %+v (%v), branch %q after %d moves, usage %+v", pushes, err, head, moves, after.Turns)
	}
	return after
}

func TestRebaseResolverStopDuringRepair(t *testing.T) {
	f := conflictFixture(t, rebasePrepare, "exit 99")
	r := f.repo.r
	manager := r.units.(*processUnits)
	r.cfg.Agent.Prices = map[string]agent.Price{"model-a": {Input: 1}}
	r.cfg.UsageStep = 0.000001
	bin := buildHarnessExecutable(t)
	first := fake.New(bin, rebaseScript("", "", `{"status":"judgment","reason":null}`, "done", 7))
	repair := fake.New(bin, rebaseScript("first", "fixed", resolvedResult, "done", 13)).
		WithPause(2, filepath.Join(t.TempDir(), "never-release"))
	useResolver(f, &rebaseHarness{
		Harness: first,
		script: func(brief string) agent.Harness {
			if strings.Contains(brief, "reason") {
				return repair
			}
			return first
		},
	})
	f.want(t)
	id := f.grant(t, t.Context(), false)
	waitForAttempts(t, r)
	syncOnce(t, r)
	waitUntil(t, "resolver repair usage", func() bool {
		turn := onlyReport(t, r).GetTurns()[0]
		return turn.GetUsage().GetUsage()["model-a"].GetInput() == 20
	})
	r.mu.Lock()
	err := r.stop(t.Context(), id)
	r.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, r)
	record := f.complete(t, id, false)
	requireResolverUsage(t, record, 20)
	if record.Outcome != measures.OutcomeStopped || record.RebaseResult != nil || manager.startCount(unitPrefix+id) != 2 {
		t.Fatalf("stop during repair = %+v", record)
	}
}

func TestRebaseResolverPreparationFailureAppendsLog(t *testing.T) {
	f := conflictFixture(t, rebasePrepare, "exit 99")
	r := f.repo.r
	bin := buildHarnessExecutable(t)
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	adapter := fake.New(bin, rebaseScript("first", "fixed", resolvedResult, "done", 7))
	withLog := stderrHarness{Harness: adapter, bash: bash}
	useResolver(f, &rebaseHarness{Harness: adapter, script: func(string) agent.Harness { return withLog }})
	f.want(t)
	id := f.grant(t, t.Context(), false)
	waitForAttempts(t, r)
	// Acknowledge the turn's stderr before failing the next preparation.
	if err := r.uploadAttempt(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if log, err := f.sys.store.AttemptLog(t.Context(), id); err != nil || string(log) != fixtureLog {
		t.Fatalf("old turn log = %q (%v)", log, err)
	}
	if err := os.RemoveAll(r.layout.mirror()); err != nil {
		t.Fatal(err)
	}
	r.cfg.Remote = filepath.Join(t.TempDir(), "missing")
	f.advanceRebaseTurn(t)
	syncOnce(t, r)
	record := f.complete(t, id, false)
	log, err := f.sys.store.AttemptLog(t.Context(), id)
	if record.Outcome != measures.OutcomeFailed || err != nil ||
		!strings.HasPrefix(string(log), fixtureLog) || !strings.Contains(string(log), "prepare failed:") {
		t.Fatalf("preparation result = %+v, stderr = %q (%v)", record, log, err)
	}
}
