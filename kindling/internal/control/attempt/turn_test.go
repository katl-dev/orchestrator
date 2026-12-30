package attempt_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

func started(role string) ledger.Attempt {
	return ledger.Attempt{Role: role, Profile: "two/c/low", Started: time.Now()}
}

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
	f := newFixture(t)
	for _, tt := range tests {
		f.harness.scripts = append(f.harness.scripts, tt.script)
	}
	checkout := t.TempDir()
	f.cfg.References = map[string]string{"katl": checkout}
	f.cfg.Commands.Check = []string{"bash", "-ec", absent}
	work := f.checkout(t)
	ctx := t.Context()
	env, report, err := f.runner.LoadEnv(ctx, &attempt.Job{Issue: 7}, work, false)
	if err != nil || report != "" {
		t.Fatalf("load test shell: %s, %v", report, err)
	}
	env.Vars["KINDLING_TEST_REFERENCE_HOST"] = checkout

	for _, tt := range tests {
		t.Run(tt.role, func(t *testing.T) {
			rec := started(tt.role)
			run, err := f.runner.RunAgent(ctx, &attempt.Job{Issue: 7}, &rec, env, work, jobs.Turn{Text: "brief"})
			if err != nil || string(run.Result) != "{}" || run.Outcome != "" {
				t.Fatalf("attempt failed mount assertion: result %s, outcome %q (%s), error %v", run.Result, run.Outcome, run.Detail, err)
			}
		})
	}
	tree := f.runner.Tree(&attempt.Job{Issue: 7}, work)
	if _, err := tree.Shell(ctx, false); err != nil {
		t.Fatal(err)
	}
	if ok, report, err := tree.Check(ctx, nil, false); !ok || err != nil {
		t.Fatalf("check failed mount assertion: %s, %v", report, err)
	}
}

// Reject losing the session of a resumed turn whose harness does not name it
// again, which starts the next turn without what the agent knows.
func TestReplyKeepsTheResumedSession(t *testing.T) {
	f := newFixture(t)
	f.repo.Fetch()
	run := f.runner.Context(&attempt.Job{Issue: 7, Slotted: true})
	ctx := t.Context()
	work, err := run.Open(ctx, "origin/main")
	if err != nil {
		t.Fatal(err)
	}

	var reply jobs.Reply
	err = run.WithSlot(ctx, func(slot jobs.Slot) (err error) {
		rec := started(config.RoleDesigner)
		reply, err = slot.Ask(ctx, work, &rec, jobs.Turn{Text: "go on", Session: "s0"})
		return err
	})

	if err != nil || reply.Session != "s0" {
		t.Fatalf("reply = %+v, %v; want the resumed session", reply, err)
	}
}

// Reject a job admitted with a slot claiming a second one, which waits forever
// when it holds the last, and a job admitted without one asking for free.
func TestJobAsksOnlyWithASlot(t *testing.T) {
	f := newFixture(t)
	if !f.slots.Start(7, true) {
		t.Fatal("no free slot")
	}
	brief, cancelBrief := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancelBrief()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var kept jobs.Slot
	ran := false
	if err := f.runner.Context(&attempt.Job{Issue: 8}).WithSlot(brief, func(jobs.Slot) error { ran = true; return nil }); err == nil || ran {
		t.Errorf("a job without a slot ran while the only slot was held: err %v, ran %t", err, ran)
	}
	if err := f.runner.Context(&attempt.Job{Issue: 7, Slotted: true}).WithSlot(ctx, func(slot jobs.Slot) error { kept = slot; return nil }); err != nil {
		t.Fatalf("a job that holds the only slot could not use it: %v", err)
	}

	if _, err := kept.Ask(t.Context(), &attempt.Tree{}, &ledger.Attempt{Role: config.RoleScout}, jobs.Turn{}); !errors.Is(err, attempt.ErrSlotReleased) {
		t.Errorf("asking with a slot kept after its call = %v, want %v", err, attempt.ErrSlotReleased)
	}
}

// Reject checking the compaction count only after the harness has finished, and
// counting each turn of a judgment's record on its own.
func TestCompactionLimit(t *testing.T) {
	const compactions = "printf 'compact\\ncompact\\n'"
	exceeded := errors.New("exceeded the compaction limit")
	f := newFixture(t)
	f.harness.scripts = []string{compactions, compactions + "; printf 'compact\\n'; sleep 1; : > finished"}
	work := f.checkout(t)
	ctx := t.Context()
	env, report, err := f.runner.LoadEnv(ctx, &attempt.Job{Issue: 7}, work, false)
	if err != nil || report != "" {
		t.Fatalf("load test shell: %s, %v", report, err)
	}
	rec := started(config.RoleRequirementJudge)
	rec.Requirement = &ledger.RequirementJudgment{}
	turn := jobs.Turn{Text: "brief", Compactions: &jobs.CompactionLimit{Max: 3, Exceeded: exceeded}}

	first, err := f.runner.RunAgent(ctx, &attempt.Job{Issue: 7}, &rec, env, work, turn)
	if err != nil || first.Outcome != "" || rec.Requirement.Compactions != 2 {
		t.Fatalf("turn within the limit = %+v, %v, compactions %d", first, err, rec.Requirement.Compactions)
	}
	second, err := f.runner.RunAgent(ctx, &attempt.Job{Issue: 7}, &rec, env, work, turn)

	if err != nil || second.Outcome != ledger.OutcomeFailed || second.Detail != exceeded.Error() {
		t.Errorf("turn over the limit = %+v, %v", second, err)
	}
	if _, err := os.Stat(filepath.Join(work, "finished")); !os.IsNotExist(err) {
		t.Errorf("finished marker stat = %v, want the turn stopped while running", err)
	}
}

// Reject running a turn that sets its own timeout on the attempt's.
func TestTurnTimeout(t *testing.T) {
	f := newFixture(t)
	f.harness.scripts = []string{"sleep 5"}
	work := f.checkout(t)
	ctx := t.Context()
	env, report, err := f.runner.LoadEnv(ctx, &attempt.Job{Issue: 7}, work, false)
	if err != nil || report != "" {
		t.Fatalf("load test shell: %s, %v", report, err)
	}
	rec := started(config.RoleRequirementJudge)

	run, err := f.runner.RunAgent(ctx, &attempt.Job{Issue: 7}, &rec, env, work, jobs.Turn{Text: "brief", Timeout: 200 * time.Millisecond})

	if err != nil || run.Outcome != ledger.OutcomeTimeout || run.Detail != "runtime limit 200ms" {
		t.Errorf("turn = %+v, %v, want it timed out on its own limit", run, err)
	}
}
