package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"google.golang.org/protobuf/proto"
)

const rebaseBranch = "wi-1"

type rebaseFixture struct {
	sys        *leaseTestSystem
	repo       *pushRepo
	branch     *fakeBranch
	head, onto string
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
		WorkItem: "1", Branch: rebaseBranch, StartHead: f.head, Charged: []int{1},
		Inputs: controlplane.LeaseInputs{KindInputs: controlplane.RebaseInputs{Onto: f.onto}},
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
	step := controlplane.NewBranchStep(f.sys.store, f.branch, func(context.Context, string, string) error { return nil })
	if _, err := step(t.Context(), controlplane.Key{Kind: controlplane.WorkItem, ID: "1"}); err != nil {
		t.Fatal(err)
	}
	syncOnce(t, f.repo.r) // Acknowledge the push.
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
	checked   chan string
	interrupt bool
}

func (u checkedTreeUnits) start(ctx context.Context, spec unitSpec) error {
	if strings.HasPrefix(spec.Name, checkPrefix) {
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
		FreeSlots: map[string]int{"build": 1}, Labels: []string{"system/x86_64-linux"},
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
		AttemptId: id, Generation: report.GetGeneration(), Number: 1, Commit: commit, Replaces: f.head, Kind: pushPassing,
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
