package runner

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/measures"
)

// fakeBranch is a fake GitHub: one branch whose move can be made to lose its
// response.
type fakeBranch struct {
	mu          sync.Mutex
	head        string
	updates     int
	loseReplies bool
}

func (f *fakeBranch) BranchHead(context.Context, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.head, nil
}

func (f *fakeBranch) UpdateBranch(_ context.Context, _, before, after string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates++
	if f.head != before {
		return errors.New("Something went wrong while executing your query")
	}
	f.head = after
	if f.loseReplies {
		return errors.New("response lost")
	}
	return nil
}

func (f *fakeBranch) state() (string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.head, f.updates
}

type pushedRound struct {
	sys     *leaseTestSystem
	p       *pushRepo
	branch  *fakeBranch
	release func()

	id string
}

// startPushedRound leases an attempt that is still running and returns its
// runner with a repository to push from, and a control plane whose WorkItem
// controller moves the fake branch.
func startPushedRound(t *testing.T) *pushedRound {
	t.Helper()
	sys := startLeaseSystem(t)
	gate, release := gateDecode(t, buildHarness(t))

	p := newPushRepo(t, func(cfg *Config) {
		*cfg = runnerConfig(t, sys.client, "a-token", gate)
		cfg.Slots["agent"] = 2
	})
	t.Cleanup(func() {
		release()
		waitForAttempts(t, p.r)
	})
	branch := &fakeBranch{head: p.start, loseReplies: true}
	step := controlplane.NewBranchStep(sys.store, branch, func(context.Context, string, string) error { return nil })
	controller, err := controlplane.NewController(sys.store, controlplane.WorkItem, time.Minute, step)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		controller.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		waitFor(t, done)
	})

	err = sys.leases.Want(controlplane.Job{
		Grant: controlplane.Grant{
			WorkItem:     "1",
			Role:         "reviewer",
			Profile:      testProfile,
			WritesBranch: true,
			Branch:       "wi-1",
			StartHead:    p.start,
		},
		Slots:  map[string]int{"agent": 1},
		Labels: []string{"kvm"},
		Brief:  "attempt brief",
		P0:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	syncOnce(t, p.r)
	waitFor(t, gate.started)
	id := onlyReport(t, p.r).GetAttemptId()
	p.lease = p.r.attempts[id].lease
	return &pushedRound{sys: sys, p: p, branch: branch, id: id, release: release}
}

func (e *pushedRound) outcome(t *testing.T, number int) controlplane.PushOutcome {
	t.Helper()
	pushes, err := e.sys.store.Pushes(t.Context(), e.id)
	if err != nil || len(pushes) < number {
		t.Fatalf("pushes = (%+v, %v), want at least %d", pushes, err, number)
	}
	return pushes[number-1].Outcome
}

func TestPassingRoundsArePushedReportedRecordedAndMoveTheBranch(t *testing.T) {
	e := startPushedRound(t)
	p := e.p
	one, two := p.commit(t, "round one"), p.commit(t, "round two")
	// Both rounds are queued before the control plane hears of either.
	for _, commit := range []string{one, two} {
		if err := p.r.push(p.lease, commit, pushPassing); err != nil {
			t.Fatal(err)
		}
	}
	// The final result is ready before the runner has a token. Neither the
	// upload fallback nor sync may deliver it ahead of the passing pushes.
	e.release()
	waitForAttempts(t, p.r)
	a := p.r.attempts[e.id]
	if a.result.GetOutcome() != string(measures.OutcomeDone) {
		t.Fatalf("local result = %v, want a finished attempt", a.result)
	}
	a.resultDeferred = true
	uploadOnce(t, p.r)
	a.resultDeferred = false
	e.sys.check(t, e.id, measures.StateOpen)
	if report := onlyReport(t, p.r); report.GetAttemptId() != e.id || report.GetResult() != nil {
		t.Fatalf("report = %v, want a heartbeat while the passing pushes are queued", report)
	}

	// A sync that reports nothing to push gets no token. The runner asks first.
	if e.sys.mints.Load() != 0 {
		t.Fatalf("minted %d tokens before any runner asked", e.sys.mints.Load())
	}
	syncOnce(t, p.r)
	if e.sys.mints.Load() != 1 {
		t.Fatalf("minted %d tokens for a runner holding a push, want 1", e.sys.mints.Load())
	}
	if err := p.r.pushPending(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := p.remoteRefs(t)[p.ref()]; got != two {
		t.Fatalf("attempt ref = %q, want %s", got, two)
	}

	// Round 1 is reported alone and moves the branch; the lost response of the
	// update is settled by the branch read.
	syncOnce(t, p.r)
	waitUntil(t, "round 1 to move the branch", func() bool { return e.outcome(t, 1) == controlplane.PushMoved })
	if head, updates := e.branch.state(); head != one || updates != 1 {
		t.Fatalf("branch = %q after %d updates, want %s after one", head, updates, one)
	}
	// A passing report without an identity still moves the branch. A missing
	// identity must be distinguishable from a known one for either commit.
	for _, commit := range []string{p.start, one} {
		if identity, known, err := e.sys.store.CommitEnvironment(t.Context(), commit); err != nil || known || identity != "" {
			t.Errorf("environment for %s = (%q, %t, %v), want unknown", commit, identity, known, err)
		}
	}
	if pushes, _ := e.sys.store.Pushes(t.Context(), e.id); len(pushes) != 1 {
		t.Fatalf("recorded pushes = %+v, want round 2 unreported until round 1 is acknowledged", pushes)
	}
	syncOnce(t, p.r) // Acknowledges round 1.
	if report := onlyReport(t, p.r); report.GetResult() != nil {
		t.Fatalf("result %v overtook round 2", report.GetResult())
	}
	if got := reportedNumbers(requestOnce(t, p.r).GetPushes()); !slices.Equal(got, []int64{2}) {
		t.Fatalf("reports after the acknowledgement = %v, want round 2", got)
	}

	// Round 2 replaces the commit round 1 moved the branch to, so its compare holds.
	syncOnce(t, p.r)
	waitUntil(t, "round 2 to move the branch", func() bool { return e.outcome(t, 2) == controlplane.PushMoved })
	if head, updates := e.branch.state(); head != two || updates != 2 {
		t.Fatalf("branch = %q after %d updates, want %s after two", head, updates, two)
	}
	if record, err := e.sys.store.Attempt(t.Context(), e.id); err != nil || record.Stop != "" {
		t.Fatalf("attempt = (%+v, %v), want it running: queued rounds are no failed compare", record, err)
	}
	syncOnce(t, p.r)
	if reports := requestOnce(t, p.r).GetPushes(); len(reports) != 0 {
		t.Fatalf("runner kept reporting acknowledged pushes: %v", reports)
	}
	var moved int
	if err := p.r.db.QueryRow("SELECT COUNT(*) FROM pushes WHERE state = ? AND moved = 1", pushAcked).Scan(&moved); err != nil || moved != 2 {
		t.Fatalf("%d pushes acknowledged as moved (error %v), want 2", moved, err)
	}

	// An acknowledgement lost on the way back repeats the report. Nothing moves twice.
	if _, err := p.r.db.Exec("UPDATE pushes SET state = ? WHERE number = 2", pushPushed); err != nil {
		t.Fatal(err)
	}
	syncOnce(t, p.r)
	if _, updates := e.branch.state(); updates != 2 || len(requestOnce(t, p.r).GetPushes()) != 0 {
		t.Fatalf("repeated report made %d updates, want 2, and must be acknowledged again", updates)
	}
	if result := onlyReport(t, p.r).GetResult(); result.GetOutcome() != string(measures.OutcomeDone) {
		t.Fatalf("result = %v, want done after both pushes were acknowledged", result)
	}
	syncOnce(t, p.r)
	e.sys.check(t, e.id, measures.StateEnded)
	if e.sys.mints.Load() != 1 {
		t.Fatalf("minted %d tokens, want 1: a runner with nothing to push asks for none", e.sys.mints.Load())
	}

	// The runner now holds the token. An attempt launched from here on gets
	// neither it nor its variable, and no file the runner keeps holds it.
	if _, held := p.r.usablePushToken(); !held {
		t.Fatal("the runner does not hold the token the launch below must not see")
	}
	err := e.sys.leases.Want(controlplane.Job{
		Grant:  controlplane.Grant{WorkItem: "2", Role: "reviewer", Profile: testProfile, StartHead: p.start},
		Slots:  map[string]int{"agent": 1},
		Labels: []string{"kvm"},
		Brief:  "second attempt",
		P0:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	syncOnce(t, p.r)
	units := p.r.units.(*processUnits)
	var launched unitSpec
	waitUntil(t, "the second attempt to launch", func() bool {
		for _, report := range requestOnce(t, p.r).GetAttempts() {
			if spec := units.spec(unitPrefix + report.GetAttemptId()); spec.Name != "" && report.GetAttemptId() != e.id {
				launched = spec
				return true
			}
		}
		return false
	})
	stdin := units.stdin(launched.Name)
	if len(stdin) == 0 {
		t.Fatal("the second attempt has no captured stdin")
	}
	everything := strings.Join(append(append([]string{string(stdin)}, launched.Argv...), launched.Env...), "\x00")
	if strings.Contains(everything, testPushToken) || strings.Contains(everything, pushTokenEnv) {
		t.Errorf("the attempt launched with the token held reached it: argv %v, env %v", launched.Argv, launched.Env)
	}
	err = filepath.WalkDir(p.r.layout.root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if data, err := os.ReadFile(path); err == nil && bytes.Contains(data, []byte(testPushToken)) {
			t.Errorf("%s holds the runner token", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPushFromAnAttemptNoLongerOpenIsSalvage(t *testing.T) {
	e := startPushedRound(t)
	p := e.p
	e.sys.reconcile(t, "a", 5*time.Minute+time.Second)
	e.sys.check(t, e.id, measures.StateExpired)

	commit := p.commit(t, "late round")
	if err := p.r.push(p.lease, commit, pushPassing); err != nil {
		t.Fatal(err)
	}
	syncOnce(t, p.r) // Receives the token.
	if err := p.r.pushPending(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The late runner's work lands on its own ref, where salvage reads it.
	if got := p.remoteRefs(t)[p.ref()]; got != commit {
		t.Fatalf("attempt ref = %q, want the late work %s", got, commit)
	}
	syncOnce(t, p.r)
	if got := e.outcome(t, 1); got != controlplane.PushHeld {
		t.Fatalf("push outcome = %q, want held", got)
	}
	syncOnce(t, p.r)
	if head, updates := e.branch.state(); head != p.start || updates != 0 {
		t.Fatalf("branch = %q after %d updates, want it untouched at %s", head, updates, p.start)
	}
	var state string
	var moved bool
	if err := p.r.db.QueryRow("SELECT state, moved FROM pushes WHERE number = 1").Scan(&state, &moved); err != nil || state != pushAcked || moved {
		t.Fatalf("push row = (%q, %v, %v), want acknowledged as not moved", state, moved, err)
	}

	salvage := p.commit(t, "salvage copy")
	if err := p.r.push(p.lease, salvage, pushSalvage); err != nil {
		t.Fatal(err)
	}
	p.pushPending(t)
	syncOnce(t, p.r)
	pushes, err := e.sys.store.Pushes(t.Context(), e.id)
	if err != nil || len(pushes) != 2 || pushes[1].Commit != salvage ||
		pushes[1].Kind != controlplane.PushSalvage || pushes[1].Outcome != controlplane.PushHeld {
		t.Fatalf("recorded pushes = (%+v, %v), want the salvage commit held", pushes, err)
	}
	if identity, known, err := e.sys.store.CommitEnvironment(t.Context(), salvage); err != nil || known || identity != "" {
		t.Fatalf("salvage environment = (%q, %t, %v), want unknown", identity, known, err)
	}
}
