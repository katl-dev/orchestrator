package control

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const (
	interruptedProfile = "two/c/low"
	holdChild          = ": > ready\nwhile [ ! -e release ]; do sleep 0.01; done"
)

// Rejects reference mounts that are writable, named after the host path, or
// exposed to other roles or to the repository's checks.
func TestReferenceCheckoutsInAttempts(t *testing.T) {
	const mounted = `test "$KINDLING_TEST_REFERENCES" = "--ro-bind:$KINDLING_TEST_REFERENCE_HOST:/references/katl"`
	const absent = `test -z "$KINDLING_TEST_REFERENCES"`
	tests := []struct {
		role, script string
	}{
		{config.RolePlanner, mounted},
		{config.RoleDesigner, mounted},
		{config.RoleReviewer, absent},
		{config.RoleRiskyReviewer, absent},
		{config.RoleChecker, absent},
		{config.RoleRechecker, absent},
		{config.RoleTriager, absent},
		{config.RoleImplementer, absent},
		{config.RoleResolver, absent},
		{config.RoleFixer, absent},
	}
	var results, scripts []string
	for _, tt := range tests {
		results = append(results, `{}`)
		scripts = append(scripts, tt.script)
	}
	f, _ := replanFixture(t, results, scripts...)
	checkout := t.TempDir()
	f.s.config().References = map[string]string{"katl": checkout}
	f.s.config().Commands.Check = []string{"bash", "-ec", absent}
	f.repo.fetch()
	ctx := context.Background()
	work, err := f.s.ws.checkout(ctx, 7, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	env, report, err := f.s.loadEnv(ctx, 7, work, false)
	if err != nil || report != "" {
		t.Fatalf("load test shell: %s, %v", report, err)
	}
	env.Vars["KINDLING_TEST_REFERENCE_HOST"] = checkout

	for _, tt := range tests {
		t.Run(tt.role, func(t *testing.T) {
			rec := Attempt{Role: tt.role, Profile: "two/c/low", Started: time.Now()}
			run, err := f.s.runAgent(ctx, 7, &rec, env, work, agentTurn{text: "brief"}, nil, nil)
			if err != nil || string(run.result) != "{}" || run.outcome != "" {
				t.Fatalf("attempt failed mount assertion: result %s, outcome %q (%s), error %v", run.result, run.outcome, run.detail, err)
			}
		})
	}
	if ok, report, err := f.s.checkWork(ctx, 7, &env, work, nil); !ok || err != nil {
		t.Fatalf("check failed mount assertion: %s, %v", report, err)
	}
}

func interruptionFixture(t *testing.T, h *scriptedReviewer) *fixture {
	t.Helper()
	f := newFiling(t, "kind/design")
	f.s.config().Limits = withTriage
	f.s.config().Slots = 1
	f.s.config().Models = map[string]config.Model{"two/c": {ID: "c", Price: agent.Price{Input: 1e6}}}
	f.fakeDelivery(h)
	f.initStore()
	return f
}

// Read directly from disk, including before a second process opens the store.
func (f *fixture) readAttemptDocument(n int) issueDocument {
	f.t.Helper()
	return readDocumentAt(f.t, f.s.store.path, n)
}

func (f *fixture) startHarnessJob(ctx context.Context, n int, failFirstCheck bool) string {
	f.t.Helper()
	if err := f.s.ws.sync(ctx); err != nil {
		f.t.Fatal(err)
	}
	work, err := f.s.ws.checkout(ctx, n, "origin/"+f.s.defaultBranch)
	if err != nil {
		f.t.Fatal(err)
	}
	env, report, err := f.s.loadEnv(ctx, n, work, false)
	if err != nil || report != "" {
		f.t.Fatalf("load test shell: %s, %v", report, err)
	}
	s := f.s
	startJob(f.t, s, ctx, n, func(ctx context.Context) error {
		var baseline []agent.Usage
		r := rounds{
			max:       2,
			canResume: func(string) bool { return true },
			attempt: func(a *Attempt, turn agentTurn) (agentRun, error) {
				run, err := s.runAgent(ctx, n, a, env, work, turn, baseline, nil)
				baseline = run.sessionUsage
				return run, err
			},
			check: func() (bool, string, error) {
				if failFirstCheck {
					failFirstCheck = false
					return false, "first check failed", nil
				}
				return true, "", nil
			},
		}
		res, err := r.run(Attempt{Role: config.RoleDesigner, Profile: interruptedProfile, Started: time.Now()}, "brief", "")
		if err != nil {
			return err
		}
		return s.appendAttempt(ctx, n, res.record)
	})

	ready := filepath.Join(work, "ready")
	eventually(f.t, "fake child readiness marker", func() bool {
		_, err := os.Stat(ready)
		return err == nil
	})
	return filepath.Join(work, "release")
}

// This rejects recovery over selected issues only, duplicate abandonment at
// restart, abandonment outside the harness-failure policy, and reconcile
// settling a checkpoint that its running job still owns.
func TestStartupAbandonsOnlyAttemptsLeftByPreviousProcess(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := interruptionFixture(t, &scriptedReviewer{
		results: []string{`{"status":"done"}`},
		scripts: []string{holdChild},
	})
	f.add(github.Issue{Number: 8, State: "closed"})
	f.add(github.Issue{Number: 9})
	start := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	running := Attempt{
		Role: config.RoleDesigner, Profile: interruptedProfile, Started: start,
		Session: "lost", SessionUsage: []agent.Usage{{Model: "c", Input: 4}},
		Turns: []executionEvidence{{Commit: "c1"}},
		Usage: []modelUsage{{Tokens: agent.Usage{Model: "c", Input: 4}}}, Cost: 4,
	}
	f.seed(func(d *issueDocument) {
		d.Ledger.Attempts = []Attempt{{Role: config.RoleDesigner, Outcome: outcomeTimeout, Started: start.Add(-time.Minute), Cost: 1}}
		d.Running = []Attempt{running}
	})
	if err := f.s.store.edit(8, func(d *issueDocument) { d.Running = []Attempt{running} }); err != nil {
		t.Fatal(err)
	}

	// A failed display write must stay pending even for an unselected issue.
	f.edit(func(st *ghState) { st.FailOn = "POST issues/8/comments" })
	lock, pending, err := f.s.openStore()
	if err != nil {
		t.Fatal(err)
	}
	self, err := f.s.gh.Self(ctx)
	if err != nil {
		_ = lock.Close()
		t.Fatal(err)
	}
	f.s.self = self.Login
	f.s.publishInterruptedLedgers(ctx, pending)
	_ = lock.Close()
	if d := f.readAttemptDocument(8); d.LedgerDisplay == nil || !d.LedgerDisplay.Pending {
		t.Fatalf("failed publication lost its pending display: %+v", d.LedgerDisplay)
	}

	lock, pending, err = f.s.openStore()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	f.s.publishInterruptedLedgers(ctx, pending)
	for n, count := range map[int]int{7: 2, 8: 1} {
		d := f.readAttemptDocument(n)
		if len(d.Running) != 0 || len(d.Ledger.Attempts) != count {
			t.Fatalf("#%d: running %+v, ledger %+v", n, d.Running, d.Ledger)
		}
		a := d.Ledger.Attempts[count-1]
		if !a.Started.Equal(start) || a.Role != running.Role || a.Profile != running.Profile ||
			a.Outcome != outcomeAbandoned || a.Detail == "" || a.Cost != 0 || len(a.Usage) != 0 ||
			a.Session != "" || len(a.SessionUsage) != 0 {
			t.Errorf("#%d lost identity or retained unknown spend or session: %+v", n, a)
		}
		bodies := f.commentsOn(n, markerPrefix(kindLedger))
		if len(bodies) != 1 || !strings.Contains(bodies[0], "| abandoned |  | 1 | unknown | unknown |") {
			t.Errorf("#%d ledger comments = %q", n, bodies)
		}
	}

	if act := f.next(); act.kind != actEscalate || act.statement.Cause != causeHarness {
		t.Fatalf("after abandonment, next action = %+v, want a harness-failure hold", act)
	}
	f.must()
	if !slices.Contains(f.labels(), labelActionNeeded) {
		t.Fatalf("abandonment did not apply %s", labelActionNeeded)
	}

	release := f.startHarnessJob(ctx, 9, false)
	live := f.readAttemptDocument(9)
	if len(live.Running) != 1 || len(live.Ledger.Attempts) != 0 {
		t.Fatalf("live job's checkpoint: %+v", live)
	}
	if err := f.s.reconcile(ctx, 9); err != nil {
		t.Fatal(err)
	}
	if d := f.readAttemptDocument(9); len(d.Running) != 1 || !d.Running[0].Started.Equal(live.Running[0].Started) || len(d.Ledger.Attempts) != 0 {
		t.Fatalf("reconcile changed the live job's checkpoint: %+v", d)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.s.finish(ctx); err != nil {
		t.Fatal(err)
	}
	d := f.readAttemptDocument(9)
	if len(d.Running) != 0 || len(d.Ledger.Attempts) != 1 || d.Ledger.Attempts[0].Outcome != outcomeDone ||
		!d.Ledger.Attempts[0].Started.Equal(live.Running[0].Started) {
		t.Fatalf("live job did not complete its checkpoint exactly once: %+v", d)
	}
}

// This rejects dropping partial usage, double billing a resumed round, leaving
// shutdown settlement until restart, and counting an operator stop as a retry.
func TestSecondSignalSettlesReportedUsageWithoutUsingAnAllowance(t *testing.T) {
	h := &scriptedReviewer{
		results:    []string{"", `{"status":"done"}`, ""},
		scripts:    []string{holdChild, "", holdChild},
		unfinished: []int{0, 2},
	}
	f := interruptionFixture(t, h)
	f.s.config().Limits.Attempts = 1
	for i, want := range []int64{3, 7} {
		ctx, kill := context.WithCancel(context.Background())
		t.Cleanup(kill)
		f.startHarnessJob(ctx, 7, i == 1)
		live := f.readAttemptDocument(7)
		if len(live.Running) != 1 || len(live.Ledger.Attempts) != i {
			t.Fatalf("stop %d: live checkpoint %+v", i+1, live)
		}
		if len(live.Running[0].Turns) != i+1 {
			t.Errorf("stop %d: live checkpoint has %d launches, want %d", i+1, len(live.Running[0].Turns), i+1)
		}
		if i == 1 && live.Running[0].Cost != 5 {
			t.Fatalf("second round lost the completed round's spend: %+v", live.Running[0])
		}
		writes := len(f.state().Writes)
		f.s.Drain()
		kill()
		if err := f.s.finish(ctx); err != nil {
			t.Fatal(err)
		}
		d := f.readAttemptDocument(7)
		if len(d.Running) != 0 || len(d.Ledger.Attempts) != i+1 || d.LedgerDisplay == nil || !d.LedgerDisplay.Pending {
			t.Fatalf("stop %d before restart: %+v", i+1, d)
		}
		a := d.Ledger.Attempts[i]
		if a.Outcome != outcomeStopped || !a.Started.Equal(live.Running[0].Started) ||
			a.Cost != float64(want) || len(a.Usage) != 1 || a.Usage[0].Tokens.Input != want {
			t.Fatalf("stop %d = %+v, want stopped with %d tokens and dollars", i+1, a, want)
		}
		if len(a.Turns) != i+1 {
			t.Errorf("stop %d recorded %d launches, want %d", i+1, len(a.Turns), i+1)
		}
		if len(f.state().Writes) != writes {
			t.Fatal("hard stop made a GitHub write")
		}

		// The next reconcile may publish the display, and it must still
		// choose the designer with the allowance of one.
		requireNext(t, f, actImplement)
		f.must()
		if f.writes("POST issues/7/labels") != 0 {
			t.Fatalf("an operator stop applied a label: %v", f.labels())
		}
		if i == 0 {
			old := f.s
			if err := old.store.close(); err != nil {
				t.Fatal(err)
			}
			f.s = New(old.config(), old.gh, old.harnesses, old.log)
			f.s.CA = old.CA
			f.s.tracker = old.tracker
			f.s.ws, f.s.self, f.s.authors, f.s.defaultBranch = old.ws, old.self, old.authors, old.defaultBranch
			f.s.trusted = old.trusted
			f.reopenStore()
			t.Cleanup(f.s.jobs.Wait)
		}
	}
	if got := h.specs[2].Resume; got != "s1" {
		t.Errorf("second round resumed %q, want s1", got)
	}
	bodies := f.commentsOn(7, markerPrefix(kindLedger))
	if len(bodies) != 1 || strings.Count(bodies[0], "| stopped |") != 2 ||
		!strings.Contains(bodies[0], "| 7 / 0 / 0 / 0 | $7.00 |") ||
		!strings.Contains(bodies[0], "Total recorded spend: $10.00") {
		t.Errorf("ledger comments = %q", bodies)
	}
}

// A stop that resets the failure streak would send the issue back to a role.
func TestOperatorStopPreservesHarnessFailureStreak(t *testing.T) {
	o := observed{
		issue: openIssue(),
		ledger: Ledger{Attempts: []Attempt{
			{Role: config.RoleImplementer, Outcome: outcomeFailed},
			{Role: config.RoleImplementer, Outcome: outcomeStopped},
			{Role: config.RoleImplementer, Outcome: outcomeTimeout},
		}},
	}
	act := derive(o, withTriage)
	if act.kind != actEscalate || act.statement.Cause != causeHarness {
		t.Fatalf("failure, stop, failure gave %+v, want a harness-failure hold", act)
	}
}
