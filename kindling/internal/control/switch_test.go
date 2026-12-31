package control

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Cancelling the job would kill the check and lose its report. A plain drain
// would start another author turn (or a handover after the last round).
func TestSwitchLetsRunningCheckFinish(t *testing.T) {
	for _, lastRound := range []bool{false, true} {
		name := "repair turn"
		if lastRound {
			name = "handover turn"
		}
		t.Run(name, func(t *testing.T) {
			f, h := switchAuthorFixture(t, []string{replanDelivery}, "printf unfinished > partial.txt")
			if lastRound {
				f.s.config().Limits.Rounds = 1
			}
			f.s.config().Commands.Check = []string{"bash", "-ec", holdChild + "\nprintf 'check %s\\n' finished\nexit 1"}
			before := f.document().Ledger
			work := f.s.ws.IssueWorktree(7)
			if err := f.s.reconcile(t.Context(), 7); err != nil {
				t.Fatal(err)
			}
			waitSwitchMarker(t, work, "ready")
			live := f.document().Running
			if len(live) != 1 || live[0].Cost == 0 || len(live[0].Usage) == 0 {
				t.Fatalf("running check has no priced author checkpoint: %+v", live)
			}

			f.s.drainForSwitch()
			done := make(chan error, 1)
			go func() { done <- f.s.finish(context.Background()) }()
			select {
			case err := <-done:
				t.Fatalf("drain finished while the check was still running: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			releaseSwitchChild(t, work)
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("switch did not finish after the check")
			}

			if len(h.specs) != 1 {
				t.Fatalf("harness launches = %d, want only the first turn", len(h.specs))
			}
			report, err := os.ReadFile(filepath.Join(f.s.ws.IssueDir(7), "last-check.md"))
			if err != nil || !strings.Contains(string(report), "check finished") {
				t.Fatalf("check report = %q, err = %v", report, err)
			}
			got := assertSuspended(t, f, before).Attempt
			if got.Cost != live[0].Cost || !slices.Equal(got.Usage, live[0].Usage) {
				t.Errorf("settled usage = %+v at %v, checkpoint = %+v at %v", got.Usage, got.Cost, live[0].Usage, live[0].Cost)
			}
		})
	}
}

// A job admitted before the switch must stop before its first check. A plain
// operator stop must allow that same job to run the check and a repair turn.
// Resuming must preserve tracked edits, including those made after suspension.
func TestSwitchStopsBeforeCheckAndKeepsEdits(t *testing.T) {
	for _, operator := range []bool{false, true} {
		name := "switch"
		if operator {
			name = "operator stop"
		}
		t.Run(name, func(t *testing.T) {
			f, h := switchAuthorFixture(t, []string{replanDelivery, replanDelivery},
				"printf unfinished > partial.txt\nprintf edited > a.txt\n"+holdChild,
				`test "$(cat partial.txt)" = unfinished`)
			// The result has already arrived when the switch reaps the child.
			h.reported = []int{0}
			f.s.config().Commands.Check = []string{
				"bash",
				"-ec",
				"if test ! -e checked; then touch checked; exit 1; fi",
			}
			before := f.document().Ledger
			work := f.s.ws.IssueWorktree(7)
			if err := f.s.reconcile(t.Context(), 7); err != nil {
				t.Fatal(err)
			}
			waitSwitchMarker(t, work, "ready")
			if operator {
				f.s.Stop()
			} else {
				f.s.drainForSwitch()
			}
			releaseSwitchChild(t, work)
			f.s.inflight.Wait()

			if operator {
				if len(h.specs) != 2 {
					t.Fatalf("operator stop let %d turns run, want 2", len(h.specs))
				}
				got := f.document().Ledger.Last()
				if got == nil || got.Outcome != ledger.OutcomeDone || got.Rounds != 2 {
					t.Fatalf("operator stop did not let both checks finish: %+v", got)
				}
				return
			}

			if _, err := os.Stat(filepath.Join(work, "checked")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("check marker after switch: stat returned %v, want missing", err)
			}
			if len(h.specs) != 1 {
				t.Fatalf("switch let %d turns run, want 1", len(h.specs))
			}
			suspended := assertSuspended(t, f, before).Attempt
			if suspended.SwitchInterrupted || suspended.Cost != 3 || len(suspended.Usage) != 1 || suspended.Usage[0].Tokens.Input != 3 {
				t.Fatalf("switch lost spend from the in-flight turn: %+v", suspended)
			}
			if err := os.WriteFile(filepath.Join(work, "after-snapshot.txt"), []byte("retained"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(work, "b.txt"), []byte("retained-tracked"), 0o600); err != nil {
				t.Fatal(err)
			}

			f.restartReplan()
			t.Cleanup(f.s.inflight.Wait)
			reopened := assertSuspended(t, f, before).Attempt
			if !reopened.Started.Equal(suspended.Started) || reopened.Cost != suspended.Cost ||
				!slices.Equal(reopened.Usage, suspended.Usage) {
				t.Fatalf("startup changed the suspended attempt: %+v", reopened)
			}
			requireNext(t, f, decide.ActImplement)
			f.s.config().Commands.Check = []string{
				"bash",
				"-ec",
				`test "$(cat partial.txt)" = unfinished && test "$(cat after-snapshot.txt)" = retained &&
				test "$(cat a.txt)" = edited && test "$(cat b.txt)" = retained-tracked && touch checked`,
			}
			if err := f.s.reconcile(t.Context(), 7); err != nil {
				t.Fatal(err)
			}
			f.s.inflight.Wait()
			for path, want := range map[string]string{"a.txt": "edited", "b.txt": "retained-tracked"} {
				content, err := os.ReadFile(filepath.Join(work, path))
				if err != nil || string(content) != want {
					t.Fatalf("resumed %s = %q, want %q, err = %v", path, content, want, err)
				}
			}
			if len(h.specs) != 1 {
				t.Fatalf("resume launched the author again: %+v", h.specs)
			}
			for _, path := range []string{"checked", "partial.txt", "after-snapshot.txt"} {
				if _, err := os.Stat(filepath.Join(work, path)); err != nil {
					t.Fatal(err)
				}
			}
			doc := f.document()
			got := doc.Ledger.Last()
			if doc.Suspended != nil || len(doc.Running) != 0 || got == nil ||
				got.Outcome != ledger.OutcomeDone || got.Rounds != 1 || !got.Started.Equal(suspended.Started) ||
				got.Cost != suspended.Cost || !slices.Equal(got.Usage, suspended.Usage) || len(got.Turns) != 1 {
				t.Fatalf("resumed attempt did not deliver with its recorded round and spend: %+v", got)
			}
		})
	}
}

// Reject waiting for an unfinished writer, resetting its checkout, charging
// another attempt or round, or interrupting the same attempt at every switch.
func TestSwitchInterruptsAndContinuesAuthor(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	secondHold := strings.NewReplacer("ready", "second-ready", "release", "second-release").Replace(holdChild)
	f, h := replanFixture(t, []string{"", replanDelivery},
		"printf unfinished > partial.txt\n"+holdChild,
		`test "$(cat partial.txt)" = unfinished && test "$(cat after-snapshot.txt)" = retained`+"\n"+secondHold)
	h.unfinished = []int{0}
	model := f.s.config().Models["two/c"]
	model.ID, model.Price.Input = "c", 1e6
	f.s.config().Models["two/c"] = model
	head := f.seedReplan(ledger.OutcomeChanges, decidetest.AttemptRow(""))
	review := issue.Review{
		Head:     head,
		Verdict:  ledger.OutcomeChanges,
		Profile:  "two/d/low",
		Findings: []issue.Finding{jobstest.BlockingAt("old-pr.txt", 1, issue.GroundRegression, 0)},
	}
	f.seedReview(review)
	f.s.config().Commands.Check = []string{"bash", "-ec", `test "$(cat partial.txt)" = unfinished && touch checked`}

	start := func() {
		t.Helper()
		s := f.s
		o, err := s.reader.Read(ctx, 7)
		if err != nil {
			t.Fatal(err)
		}
		act := implementing(&issue.Fix{Head: head, Review: &review})
		if err := s.start(ctx, o, act, "implement", func(ctx context.Context, j *attempt.Job) error {
			return runImplement(s, ctx, j, o, act)
		}); err != nil {
			t.Fatal(err)
		}
	}
	before := f.document().Ledger
	work := f.s.ws.IssueWorktree(7)
	_, updateHead, _ := setupUpdateFixture(f, nil)
	start()
	t.Cleanup(f.s.inflight.Wait)
	waitSwitchMarker(t, work, "ready")
	live := f.document().Running
	if len(live) != 1 {
		t.Fatalf("expected one running author: %+v", live)
	}
	if held := f.s.heldSlots(); held != f.s.config().Slots {
		t.Fatalf("held slots = %d, want all slots held", held)
	}
	behindFor(t, f.s, 30*time.Minute)
	f.checkBuild()
	done := make(chan struct{})
	go func() { f.s.inflight.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("switch waited for the unfinished author")
	}
	if next := f.s.Next(); next != updateBinary(updateHead) || !f.s.snapshot().Draining {
		t.Fatalf("forced update selected %q, want drain and switch to %s", next, updateHead)
	}
	doc := f.document()
	if len(doc.Running) != 0 || len(doc.Ledger.Attempts) != len(before.Attempts) ||
		doc.Suspended == nil || len(doc.Suspended.Attempts) != 1 {
		t.Fatalf("interruption did not suspend the running attempt: %+v", doc)
	}
	entry := doc.Suspended.Attempts[0]
	a := entry.Attempt
	if entry.Run == nil || !entry.Run.Interrupted || !a.SwitchInterrupted || a.Outcome != "" ||
		!a.Started.Equal(live[0].Started) || a.Rounds != live[0].Rounds || a.Cost != 3 ||
		len(a.Usage) != 1 || a.Usage[0].Tokens.Input != 3 || a.Purpose != "ordinary" ||
		doc.RecordedSpend() != before.RecordedSpend()+3 {
		t.Fatalf("interrupted checkpoint lost identity, round or usage: %+v", entry)
	}
	assertSwitchAllowances(t, doc.Ledger, before, a.PlanStarted)
	// Even edits outside the kept snapshot must survive adoption.
	if err := os.WriteFile(filepath.Join(work, "after-snapshot.txt"), []byte("retained"), 0o600); err != nil {
		t.Fatal(err)
	}

	f.restartReplan()
	start()
	t.Cleanup(f.s.inflight.Wait)
	waitSwitchMarker(t, work, "second-ready")
	h.mu.Lock()
	specs := slices.Clone(h.specs)
	h.mu.Unlock()
	const continuation = "The previous launch was interrupted. Inspect the retained worktree and continue the same task from the work already there."
	if len(specs) != 2 || specs[1].Resume != "" || specs[1].Brief != specs[0].Brief+"\n\n"+continuation {
		t.Fatalf("restart did not continue the same brief in a fresh session: %+v", specs)
	}
	briefHas(t, specs[1].Brief, []string{priorPlanText, "old-pr.txt:1"}, nil)
	if got := f.repo.Run(work, "rev-parse", "HEAD"); got != head {
		t.Fatalf("resumed checkout head = %s, want unchanged %s", got, head)
	}
	if got := f.repo.Run(work, "status", "--porcelain", "--", "partial.txt"); got != "?? partial.txt" {
		t.Fatalf("partial edit is not uncommitted: %q", got)
	}
	doc = f.document()
	if len(doc.Running) != 1 || !doc.Running[0].Started.Equal(a.Started) ||
		!doc.Running[0].SwitchInterrupted || doc.Running[0].Rounds != a.Rounds ||
		doc.Running[0].Cost != a.Cost || doc.RecordedSpend() != before.RecordedSpend()+3 {
		t.Fatalf("restart did not adopt the interrupted attempt: %+v", doc)
	}
	assertSwitchAllowances(t, doc.Ledger, before, a.PlanStarted)

	f.s.drainForSwitch()
	done = make(chan struct{})
	go func() { f.s.inflight.Wait(); close(done) }()
	select {
	case <-done:
		t.Fatal("second switch interrupted the same attempt again")
	case <-time.After(50 * time.Millisecond):
	}
	if err := os.WriteFile(filepath.Join(work, "second-release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("second switch did not finish at the check boundary")
	}
	completed := assertSuspended(t, f, before).Attempt
	if completed.Cost != 8 || completed.Rounds != a.Rounds || !completed.Started.Equal(a.Started) ||
		!completed.SwitchInterrupted || len(completed.Usage) != 1 || completed.Usage[0].Tokens.Input != 8 {
		t.Fatalf("second switch lost the round or interrupted spend: %+v", completed)
	}
	if _, err := os.Stat(filepath.Join(work, "checked")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("check started during the second switch: %v", err)
	}

	f.restartReplan()
	start()
	f.s.inflight.Wait()
	doc = f.document()
	got := doc.Ledger.Last()
	if len(h.specs) != 2 || doc.Suspended != nil || len(doc.Running) != 0 ||
		len(doc.Ledger.Attempts) != len(before.Attempts)+1 || got == nil || got.Outcome != ledger.OutcomeDone ||
		!got.Started.Equal(a.Started) || got.Rounds != a.Rounds || got.Cost != 8 || !got.SwitchInterrupted ||
		doc.RecordedSpend() != before.RecordedSpend()+8 || got.Purpose != a.Purpose {
		t.Fatalf("continuation did not settle exactly one successful attempt with all spend: %+v", doc)
	}
	if _, err := os.Stat(filepath.Join(work, "checked")); err != nil {
		t.Fatal(err)
	}
}

// Checking only when BeginTurn enters lets a claim granted during the drain
// start a child. The already admitted waiter must return the switch error.
func TestSwitchStopsTurnWaitingForSlot(t *testing.T) {
	f, h := switchAuthorFixture(t, []string{replanDelivery})
	s := f.s
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f.repo.Fetch()
	work, err := s.ws.Checkout(ctx, 7, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	env, report, err := s.attempts.LoadEnv(ctx, &attempt.Job{Issue: 7}, work, false)
	if err != nil || report != "" {
		t.Fatalf("load test shell: %s, %v", report, err)
	}

	next := make(chan struct{})
	result := make(chan error, 1)
	startJob(t, s, ctx, 7, func(ctx context.Context, j *attempt.Job) error {
		select {
		case <-next:
		case <-ctx.Done():
			return ctx.Err()
		}
		a := decidetest.AttemptRow(config.RoleImplementer, decidetest.WithProfile(interruptedProfile), decidetest.WithStarted(time.Now()))
		_, err := s.attempts.RunAgent(ctx, j, &a, env, work, jobs.Turn{Text: "brief"})
		result <- err
		return err
	})
	// The admitted job yields its slot to a p0 and will claim it for its next turn.
	s.rankBy(map[int]backlog.Key{8: {Number: 8, Priority: backlog.P0}})
	if s.sched.Start(8, true) {
		t.Fatal("the p0 found a free slot")
	}
	s.sched.EndTurn(7)
	release := sync.OnceFunc(holdSlot(t, s, 8))
	defer release()
	close(next)
	eventually(t, "waiting turn claim", func() bool { return s.claimCount() == 1 })
	s.drainForSwitch()
	release()
	select {
	case err := <-result:
		if !errors.Is(err, jobs.ErrSuspended) {
			t.Errorf("waiting turn returned %v, want switch sentinel", err)
		}
	case <-ctx.Done():
		t.Fatal("waiting turn did not leave after its slot was granted")
	}
	s.inflight.Wait()
	if len(h.specs) != 0 || s.heldSlots() != 0 {
		t.Errorf("after switch: %d harness launches and %d slots held", len(h.specs), s.heldSlots())
	}
}

// Reject relaunching a turn that is asked once when a switch interrupts it.
// It would end in the switch error, which saves it to be asked again.
func TestTurnAskedOnceIsNotRelaunched(t *testing.T) {
	f, h := switchAuthorFixture(t, []string{replanDelivery}, holdChild)
	h.unfinished = []int{0}
	s := f.s
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f.repo.Fetch()
	work, err := s.ws.Checkout(ctx, 7, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	env, report, err := s.attempts.LoadEnv(ctx, &attempt.Job{Issue: 7}, work, false)
	if err != nil || report != "" {
		t.Fatalf("load test shell: %s, %v", report, err)
	}
	result := make(chan error, 1)
	startJob(t, s, ctx, 7, func(ctx context.Context, j *attempt.Job) error {
		a := decidetest.AttemptRow(config.RoleImplementer, decidetest.WithProfile(interruptedProfile), decidetest.WithStarted(time.Now()))
		_, err := s.attempts.RunAgent(ctx, j, &a, env, work, jobs.Turn{Text: "brief", Once: true})
		result <- err
		return err
	})
	waitSwitchMarker(t, work, "ready")

	s.drainForSwitch()

	if err := <-result; !errors.Is(err, sched.ErrSwitchInterrupted) || len(h.specs) != 1 {
		t.Errorf("turn returned %v after %d launches, want %v after 1", err, len(h.specs), sched.ErrSwitchInterrupted)
	}
	s.inflight.Wait()
}

func switchAuthorFixture(t *testing.T, results []string, scripts ...string) (*fixture, *scriptedReviewer) {
	t.Helper()
	f, h := replanFixture(t, results, scripts...)
	t.Cleanup(f.s.inflight.Wait)
	f.s.config().Limits.Attempts = 1
	models := f.s.config().Models
	m := models["two/c"]
	m.ID = "c"
	m.Price.Input = 1e6
	models["two/c"] = m
	f.seedReplan("", decidetest.AttemptRow(""))
	requireNext(t, f, decide.ActImplement)
	return f, h
}

func waitSwitchMarker(t *testing.T, work, marker string) {
	t.Helper()
	eventually(t, marker, func() bool {
		_, err := os.Stat(filepath.Join(work, marker))
		return err == nil
	})
}

func releaseSwitchChild(t *testing.T, work string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(work, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertSuspended(t *testing.T, f *fixture, before ledger.Ledger) issue.SuspendedAttempt {
	t.Helper()
	doc := f.document()
	if len(doc.Running) != 0 || len(doc.Ledger.Attempts) != len(before.Attempts) ||
		doc.Suspended == nil || len(doc.Suspended.Attempts) != 1 {
		t.Fatalf("expected one suspended attempt and the original ledger, got %+v", doc)
	}
	entry := doc.Suspended.Attempts[0]
	if entry.Run == nil || len(entry.Run.Result) == 0 || entry.Attempt.Outcome != "" {
		t.Fatalf("suspended attempt did not retain its result: %+v", entry)
	}
	assertSwitchAllowances(t, doc.Ledger, before, entry.Attempt.PlanStarted)
	return entry
}

func assertSwitchStop(t *testing.T, f *fixture, before ledger.Ledger) ledger.Attempt {
	t.Helper()
	d := f.document()
	l := d.Ledger
	if len(l.Attempts) != len(before.Attempts)+1 {
		t.Fatalf("switch did not settle exactly one attempt: running %+v, attempts %+v", d.Running, l.Attempts)
	}
	a := l.Attempts[len(l.Attempts)-1]
	if a.Outcome != ledger.OutcomeStopped || a.Need != nil || !a.OperatorStopped() {
		t.Fatalf("settlement = %+v, want an uncharged stop", a)
	}
	assertSwitchAllowances(t, l, before, a.PlanStarted)
	return a
}

func assertSwitchAllowances(t *testing.T, l, before ledger.Ledger, plan time.Time) {
	t.Helper()
	const role = config.RoleImplementer
	rounds, _ := l.Rejections(plan, role)
	previousRounds, _ := before.Rejections(plan, role)
	failures, _ := l.TrailingHarnessFailures()
	if l.SpentAttempts(role) != before.SpentAttempts(role) || l.Triages() != before.Triages() ||
		rounds != previousRounds || failures != 0 {
		t.Errorf("switch changed an allowance or failure count: attempts %d, triages %d, review rounds %d, failures %d",
			l.SpentAttempts(role), l.Triages(), rounds, failures)
	}
}

// Reject cancelling the read-only reviewer, re-running it on restart or
// losing its findings before the checker starts, even when the resumed job
// chooses different profiles.
func TestSwitchResumesReviewAtChecker(t *testing.T) {
	const original, reordered = "two/c/low", "two/d/low"
	result := jobstest.ReviewResultJSON(ledger.OutcomeChanges, jobstest.BlockingAt("a.go", 3, issue.GroundRegression, 0))
	h := &scriptedReviewer{results: []string{result, jobstest.ConfirmReview(result)}, scripts: []string{holdChild}}
	f, head := reviewFixture(t, h, false, "")
	f.s.config().Models["two/d"] = config.Model{ID: "d", Family: "y", Price: agent.Price{Input: 1e6}}
	f.s.config().Roles = map[string]config.RoleSpec{
		config.RoleReviewer: {Profiles: []string{original, reordered}},
		config.RoleChecker:  {Profiles: []string{original, reordered}},
	}
	f.record(decidetest.DoneRow(config.RoleImplementer, decidetest.WithProfile(original), decidetest.WithHead(head)))
	f.s.setSlots(1)
	start := func(profile string) {
		t.Helper()
		s := f.s
		o, err := s.reader.Read(t.Context(), 7)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.start(t.Context(), o, decide.Action{Kind: decide.ActReview}, "review", func(ctx context.Context, j *attempt.Job) error {
			return runReviewJob(s, ctx, j, o, profile, profile)
		}); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(f.s.inflight.Wait)
	before := f.document().Ledger
	start(original)
	work := f.s.ws.IssueWorktree(7)
	waitSwitchMarker(t, work, "ready")
	f.s.drainForSwitch()
	done := make(chan struct{})
	go func() { f.s.inflight.Wait(); close(done) }()
	select {
	case <-done:
		t.Fatal("switch interrupted the read-only reviewer")
	case <-time.After(50 * time.Millisecond):
	}
	releaseSwitchChild(t, work)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("switch did not finish after the reviewer")
	}
	entry := assertSuspended(t, f, before)
	if len(h.specs) != 1 || entry.Attempt.Role != config.RoleReviewer {
		t.Fatalf("expected only the reviewer to have run, got %+v", h.specs)
	}

	f.restartReplan()
	t.Cleanup(f.s.inflight.Wait)
	for _, role := range []string{config.RoleReviewer, config.RoleChecker} {
		f.s.config().Roles[role] = config.RoleSpec{Profiles: []string{reordered, original}}
	}
	start(reordered)
	f.s.inflight.Wait()
	if len(h.specs) != 2 || h.specs[1].Profile.String() != reordered || !strings.Contains(h.specs[1].Brief, "a.go:3") {
		t.Fatalf("checker did not receive the saved finding: %+v", h.specs)
	}
	doc := f.document()
	rows := doc.Ledger.Attempts
	if doc.Suspended != nil || len(doc.Running) != 0 || len(rows) != len(before.Attempts)+2 ||
		rows[len(rows)-2].Role != config.RoleReviewer || !rows[len(rows)-2].Started.Equal(entry.Attempt.Started) ||
		rows[len(rows)-2].Profile != original || rows[len(rows)-2].Cost != entry.Attempt.Cost ||
		rows[len(rows)-1].Profile != reordered || rows[len(rows)-1].Outcome != ledger.OutcomeVerified {
		t.Fatalf("review and checker did not settle once: %+v", doc)
	}
	review := doc.PullRequests[70].LatestReview()
	if review == nil || review.Profile != original || review.Family != "same" || review.Author != original || review.CheckerSameFamily {
		t.Fatalf("review did not retain its actual profile and family: %+v", review)
	}
}

// Reject adoption when either the retained checkout or the push lease is stale.
func TestSwitchRestartsInvalidSuspendedWork(t *testing.T) {
	for _, moved := range []bool{false, true} {
		name := "missing worktree"
		if moved {
			name = "moved PR head"
		}
		t.Run(name, func(t *testing.T) {
			f, h := switchAuthorFixture(t, []string{replanDelivery, replanDelivery},
				"printf unfinished > partial.txt\n"+holdChild,
				strings.NewReplacer("ready", "replacement-ready", "release", "replacement-release").Replace(holdChild))
			h.reported = []int{0}
			head := f.approvedPR(write(t, "pr.txt"))
			f.seed(func(d *issue.Document) {
				d.Ledger.Attempts = append(d.Ledger.Attempts, decidetest.DoneRow(config.RoleImplementer, decidetest.WithProfile("two/c/low"), decidetest.WithHead(head), decidetest.WithCost(1), decidetest.WithStarted(time.Now().Add(-time.Minute)), func(a *ledger.Attempt) {
					a.Session = "s1"
					a.SessionUsage = []agent.Usage{{Model: "c", Input: 1}}
				}))
			})
			start := func() {
				t.Helper()
				s := f.s
				o, err := s.reader.Read(t.Context(), 7)
				if err != nil {
					t.Fatal(err)
				}
				var fix *issue.Fix
				if o.PR != nil {
					fix = &issue.Fix{Head: o.PR.Head.SHA}
				}
				act := implementing(fix)
				if err := s.start(t.Context(), o, act, "implement", func(ctx context.Context, j *attempt.Job) error {
					return runImplement(s, ctx, j, o, act)
				}); err != nil {
					t.Fatal(err)
				}
			}
			before := f.document().Ledger
			work := f.s.ws.IssueWorktree(7)
			start()
			waitSwitchMarker(t, work, "ready")
			f.s.drainForSwitch()
			releaseSwitchChild(t, work)
			f.s.inflight.Wait()
			entry := assertSuspended(t, f, before)
			if h.specs[0].Resume != "s1" || entry.Attempt.Cost != 2 {
				t.Fatalf("expected the suspended fix to reuse the previous session, got %+v", entry.Attempt)
			}
			if moved {
				head := f.repo.Commit(issue.BranchName(7), map[string]string{"new.txt": "moved"}, "move PR head")
				f.edit(func(st *githubtest.State) { st.PR.Head.SHA = head })
			} else if err := os.RemoveAll(work); err != nil {
				t.Fatal(err)
			}

			f.restartReplan()
			t.Cleanup(f.s.inflight.Wait)
			// Wait for the replacement child so its attempt is live while
			// checking that the fallback itself consumed no allowance.
			start()
			waitSwitchMarker(t, work, "replacement-ready")
			doc := f.document()
			if doc.Suspended != nil || len(doc.Running) != 1 ||
				doc.Running[0].Started.Equal(entry.Attempt.Started) {
				t.Fatalf("fallback did not launch a fresh attempt: %+v", doc)
			}
			got := assertSwitchStop(t, f, before)
			if got.Cost != entry.Attempt.Cost || !got.Started.Equal(entry.Attempt.Started) {
				t.Fatalf("fallback did not settle the suspended spend: %+v", got)
			}
			h.mu.Lock()
			specs := slices.Clone(h.specs)
			h.mu.Unlock()
			if len(specs) != 2 || specs[1].Resume != "" {
				t.Fatalf("fallback made %d launches, want a fresh second launch", len(specs))
			}
			brief := specs[1].Brief
			if moved {
				if !strings.Contains(brief, "/launch/kept.patch") {
					t.Fatalf("moved head did not get the kept patch: %q", brief)
				}
			} else if !strings.Contains(brief, "work is applied to /work, uncommitted") {
				t.Fatalf("missing worktree did not get the kept edits: %q", brief)
			}
			if err := os.WriteFile(filepath.Join(work, "replacement-release"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			f.s.inflight.Wait()
		})
	}
}

// Reject ranking a suspended direct implementation with work that needs planning.
func TestSwitchRanksSuspendedDirectImplementationAheadOfPlanning(t *testing.T) {
	f := priorityFixture(t, issue.LabelTask)
	f.add(githubtest.Labelled(8, issue.LabelTask, issue.LabelNoPlan))
	if err := f.s.store.Edit(8, func(d *issue.Document) {
		d.Suspended = &issue.SuspendedJob{Kind: "implement"}
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	f.s.resync(ctx)
	if got := nextPriorityIssue(t, ctx, f.s); got != 8 {
		t.Fatalf("first queued issue = %d, want suspended issue 8", got)
	}
}

// Reject rebasing a second time, recommitting a recorded resolution, or
// losing the fixer's result and attribution when it finished before the switch.
func TestSwitchResumesRebaseFixer(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		name := "clean"
		if conflict {
			name = "after resolution"
		}
		t.Run(name, func(t *testing.T) {
			const done = `{"status":"done","drafts":[]}`
			results := []string{done}
			scripts := []string{"printf fixed > repair.txt\n" + holdChild}
			if conflict {
				results = append([]string{done}, results...)
				scripts = append([]string{"printf resolved > a.txt"}, scripts...)
			}
			f, h := replanFixture(t, results, scripts...)
			h.reported = []int{len(results) - 1}
			f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
			f.s.config().Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/d/low"}}
			f.s.config().Commands.Check = []string{"bash", "-ec", "test -e repair.txt && touch checked"}
			head := f.approvedPR(write(t, "a.txt"))
			base := "base.txt"
			if conflict {
				base = "a.txt"
			}
			f.repo.Commit("main", map[string]string{base: "main"}, "advance base")
			f.s.config().Merge.Queue = true
			f.edit(func(st *githubtest.State) {
				removedWithMergeGroup(st, "failure")
				st.Behind = 1
				st.BehindHeads = map[string]int{st.MergeGroupRuns[0].HeadSHA: 0}
			})

			start := func() {
				t.Helper()
				s := f.s
				o, err := s.reader.Read(t.Context(), 7)
				if err != nil {
					t.Fatal(err)
				}
				act := decide.Action{Kind: decide.ActRebase}
				if err := s.startFree(t.Context(), o, act, "rebase", func(ctx context.Context, j *attempt.Job) error {
					return runRebase(s, ctx, j, o, act)
				}); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(f.s.inflight.Wait)
			start()
			work := f.s.ws.IssueWorktree(7)
			waitSwitchMarker(t, work, "ready")
			f.s.drainForSwitch()
			releaseSwitchChild(t, work)
			f.s.inflight.Wait()
			if _, err := os.Stat(filepath.Join(work, "checked")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("fixer's check started during the switch: %v", err)
			}

			f.edit(func(st *githubtest.State) { st.MergeGroupRuns = nil })
			f.restartReplan()
			t.Cleanup(f.s.inflight.Wait)
			start()
			f.s.inflight.Wait()
			if len(h.specs) != len(results) {
				t.Fatalf("rebase launched %d turns, want %d", len(h.specs), len(results))
			}
			doc := f.document()
			got := doc.Ledger.Last()
			pushed := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
			if pushed == head || got == nil || got.Role != config.RoleFixer || got.Head != pushed ||
				got.Outcome != ledger.OutcomeDone || doc.Suspended != nil || len(doc.Running) != 0 {
				t.Fatalf("rebase did not deliver with its original fixer: head %s, ledger %s", pushed, f.outcomes())
			}
			if content := f.repo.Run(f.repo.Origin, "show", pushed+":repair.txt"); content != "fixed" {
				t.Fatalf("pushed fixer edit = %q, want fixed", content)
			}
			failed := []github.Job{{Name: "Group integration"}}
			if !doc.Ledger.RebasedForGroupFailure(pushed, failed) {
				t.Fatal("the delivered rebase lost the failed merge-group job during the build switch")
			}
		})
	}
}

// Reject resetting round counts or billing a completed repair again on resume.
func TestSwitchResumesLaterAuthorRound(t *testing.T) {
	f, h := switchAuthorFixture(t, []string{replanDelivery, replanDelivery},
		"printf first > partial.txt", "printf repaired > partial.txt\n"+holdChild)
	h.reported = []int{1}
	f.s.config().Commands.Check = []string{"bash", "-ec", "test \"$(cat partial.txt)\" = repaired"}
	before := f.document().Ledger
	work := f.s.ws.IssueWorktree(7)
	if err := f.s.reconcile(t.Context(), 7); err != nil {
		t.Fatal(err)
	}
	waitSwitchMarker(t, work, "ready")
	f.s.drainForSwitch()
	releaseSwitchChild(t, work)
	f.s.inflight.Wait()
	entry := assertSuspended(t, f, before)
	if entry.Attempt.Rounds != 2 || entry.Attempt.Cost != 5 ||
		entry.Attempt.FixRounds == nil || *entry.Attempt.FixRounds != 1 {
		t.Fatalf("suspended round or spend is wrong: %+v", entry.Attempt)
	}

	f.restartReplan()
	t.Cleanup(f.s.inflight.Wait)
	f.replanStep(decide.ActImplement)
	got := f.document().Ledger.Last()
	if len(h.specs) != 2 || got == nil || got.Outcome != ledger.OutcomeDone ||
		got.Rounds != 2 || got.Cost != 5 || !got.Started.Equal(entry.Attempt.Started) ||
		got.FixRounds == nil || *got.FixRounds != 1 {
		t.Fatalf("resume made %d launches and settled %+v, want the original two rounds", len(h.specs), got)
	}
}

// A manual hold pauses a suspended round. Settling it as a switch stop would
// discard its result and grant a replacement attempt on release.
func TestSwitchResumesAfterManualHold(t *testing.T) {
	f, h := switchAuthorFixture(t, []string{replanDelivery}, "printf finished > partial.txt\n"+holdChild)
	h.reported = []int{0}
	before := f.document().Ledger
	f.must()
	waitSwitchMarker(t, f.s.ws.IssueWorktree(7), "ready")
	f.s.drainForSwitch()
	releaseSwitchChild(t, f.s.ws.IssueWorktree(7))
	f.s.inflight.Wait()
	entry := assertSuspended(t, f, before)
	total := f.document().RecordedSpend()
	if total == 0 {
		t.Fatal("suspended round has no recorded spend")
	}

	f.restartReplan()
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
	})
	f.replanStep(decide.ActRecordHold)
	if d := f.document(); d.Suspended == nil || !d.Ledger.Escalated() || d.RecordedSpend() != total {
		t.Fatalf("manual hold changed the suspended round: %+v", d)
	}
	f.removeLabel(issue.LabelActionNeeded)
	f.replanStep(decide.ActRelease)
	if d := f.document(); d.Suspended == nil || d.RecordedSpend() != total {
		t.Fatalf("release changed the suspended round: %+v", d)
	}
	f.replanStep(decide.ActImplement)
	d := f.document()
	got := d.Ledger.Last()
	if d.Suspended != nil || len(d.Running) != 0 || len(h.specs) != 1 || got == nil ||
		got.Outcome != ledger.OutcomeDone || !got.Started.Equal(entry.Attempt.Started) || d.RecordedSpend() != total {
		t.Fatalf("resume did not settle the original round at its recorded cost: %+v", d)
	}
	for _, a := range d.Ledger.Attempts {
		if a.Detail == issue.SwitchStopDetail {
			t.Fatalf("manual hold stopped the suspended attempt: %+v", a)
		}
	}
}

// Reject discarding a finished author's checkpoint when profile order changes.
func TestSwitchResumesAuthorWithReorderedProfiles(t *testing.T) {
	const original, reordered = "two/c/low", "two/d/low"
	f, h := switchAuthorFixture(t, []string{replanDelivery}, "printf finished > partial.txt\n"+holdChild)
	// The result has already arrived when the switch reaps the child.
	h.reported = []int{0}
	f.s.config().Roles[config.RoleImplementer] = config.RoleSpec{Profiles: []string{original, reordered}}
	f.s.config().Models["two/d"] = config.Model{ID: "d", Family: "y", Price: agent.Price{Input: 2e6}}
	f.s.config().Commands.Check = []string{"bash", "-ec", `test "$(cat partial.txt)" = finished`}
	before := f.document().Ledger
	work := f.s.ws.IssueWorktree(7)
	f.must()
	waitSwitchMarker(t, work, "ready")
	f.s.drainForSwitch()
	releaseSwitchChild(t, work)
	f.s.inflight.Wait()
	entry := assertSuspended(t, f, before)
	if entry.Attempt.Profile != original || entry.Attempt.Cost != 3 {
		t.Fatalf("unexpected suspended author: %+v", entry.Attempt)
	}

	f.restartReplan()
	f.s.config().Roles[config.RoleImplementer] = config.RoleSpec{Profiles: []string{reordered, original}}
	f.replanStep(decide.ActImplement)
	doc := f.document()
	got := doc.Ledger.Last()
	if len(h.specs) != 1 || doc.Suspended != nil || len(doc.Running) != 0 ||
		len(doc.Ledger.Attempts) != len(before.Attempts)+1 || got == nil || got.Outcome != ledger.OutcomeDone ||
		got.Profile != original || !got.Started.Equal(entry.Attempt.Started) || got.Cost != entry.Attempt.Cost ||
		slices.ContainsFunc(doc.Ledger.Attempts, func(a ledger.Attempt) bool { return a.Detail == issue.SwitchStopDetail }) {
		t.Fatalf("resume made %d launches and settled %+v, want the original author", len(h.specs), doc.Ledger.Attempts)
	}
}

// The repaired plan must be keyed to the original attempt after replay.
func TestSwitchResumedPlannerPublishesOriginalIdentity(t *testing.T) {
	f, h := replanFixture(t, []string{`{"status":"stopped","need":{}}`, planResult(t)}, holdChild)
	f.s.config().Limits.Attempts = 1
	work := f.s.ws.IssueWorktree(7)
	requireNext(t, f, decide.ActPlan)
	t.Cleanup(f.s.inflight.Wait)
	f.must()
	waitSwitchMarker(t, work, "ready")
	f.s.drainForSwitch()
	releaseSwitchChild(t, work)
	f.s.inflight.Wait()
	entry := assertSuspended(t, f, ledger.Ledger{})

	f.restartReplan()
	f.replanStep(decide.ActPlan)
	doc := f.document()
	plan := doc.LatestPlan(entry.Attempt.Started)
	if plan == nil || plan.Text != newPlanText || len(h.specs) != 2 || h.specs[1].Resume != "s1" {
		t.Fatalf("repaired plan is missing its original identity: plan %+v, launches %d", plan, len(h.specs))
	}
	requireNext(t, f, decide.ActImplement)
}

// Replaying the second turn must compare its check to the first failure.
func TestSwitchResumedRoundDetectsRepeatedFailure(t *testing.T) {
	stopped := mustTemplated(author.ImplementerResult{
		Status: ledger.OutcomeStopped,
		Need: ledger.Need{
			Kind:    ledger.NeedHandover,
			Summary: "The check keeps failing",
			What:    "Tried the repair",
			Why:     "The same failure persists",
			State:   "The check reports the same problem",
			Suggest: "retry",
		},
	})
	f, h := switchAuthorFixture(t, []string{replanDelivery, replanDelivery, stopped},
		"printf first > partial.txt", "printf repaired > partial.txt\n"+holdChild)
	h.reported = []int{1}
	f.s.config().Limits.Rounds = 3
	f.s.config().Commands.Check = []string{"bash", "-ec", "echo repeated-failure; exit 1"}
	work := f.s.ws.IssueWorktree(7)
	f.must()
	waitSwitchMarker(t, work, "ready")
	f.s.drainForSwitch()
	releaseSwitchChild(t, work)
	f.s.inflight.Wait()

	f.restartReplan()
	f.replanStep(decide.ActImplement)
	got := f.document().Ledger.Last()
	if got == nil || got.Outcome != ledger.OutcomeNoProgress || got.Rounds != 2 ||
		len(h.specs) != 3 || h.specs[2].Brief != author.HandoverBrief {
		t.Fatalf("repeated failure did not stop round two: %+v, launches %d", got, len(h.specs))
	}
}

// Reloads already spent by this attempt cannot be spent again after a switch.
func TestSwitchResumedRoundKeepsReloadAllowance(t *testing.T) {
	environment := mustTemplated(author.ImplementerResult{Status: ledger.OutcomeStopped, Need: environmentNeed()})
	f, h := switchAuthorFixture(t, []string{environment, replanDelivery, environment}, "", holdChild)
	h.reported = []int{1}
	f.s.config().Limits.Reloads = 1
	f.s.config().Limits.Rounds = 2
	f.s.config().Commands.Check = []string{"bash", "-ec", "echo fix-needed; exit 1"}
	work := f.s.ws.IssueWorktree(7)
	f.must()
	waitSwitchMarker(t, work, "ready")
	f.s.drainForSwitch()
	releaseSwitchChild(t, work)
	f.s.inflight.Wait()

	f.restartReplan()
	f.replanStep(decide.ActImplement)
	got := f.document().Ledger.Last()
	if got == nil || got.Need == nil || got.Need.Kind != ledger.NeedPrerequisite ||
		len(h.specs) != 3 || got.Rounds != 2 {
		t.Fatalf("exhausted reload allowance was not preserved: %+v, launches %d", got, len(h.specs))
	}
}

// Losing the interrupted launch's checkpoint resets the round progress on
// restart. Replaying that checkpoint instead of relaunching loses the result.
func TestSwitchResumedInterruptedRoundKeepsProgress(t *testing.T) {
	environment := mustTemplated(author.ImplementerResult{Status: ledger.OutcomeStopped, Need: environmentNeed()})
	stopped := mustTemplated(author.ImplementerResult{
		Status: ledger.OutcomeStopped,
		Need: ledger.Need{
			Kind:    ledger.NeedHandover,
			Summary: "The check keeps failing",
			What:    "Tried the repair",
			Why:     "The same failure persists",
			State:   "The check reports the same problem",
			Suggest: "retry",
		},
	})
	for _, tc := range []struct {
		name        string
		results     []string
		scripts     []string
		resumeAt    int // zero-based launch index after restart
		max         int
		wantOutcome string
		wantRounds  int
	}{
		{
			name:        "repeated failure",
			results:     []string{replanDelivery, replanDelivery, replanDelivery, stopped},
			scripts:     []string{"", holdChild},
			resumeAt:    2,
			max:         3,
			wantOutcome: ledger.OutcomeNoProgress,
			wantRounds:  2,
		},
		{
			name:        "exhausted reload",
			results:     []string{environment, replanDelivery, replanDelivery, environment},
			scripts:     []string{"", "", holdChild},
			resumeAt:    3,
			max:         2,
			wantOutcome: ledger.OutcomeStopped,
			wantRounds:  2,
		},
		{
			name:        "earned refusal round",
			results:     []string{`{"status":"invalid"}`, replanDelivery, replanDelivery, replanDelivery},
			scripts:     []string{"", holdChild, "", "printf fixed > fixed"},
			resumeAt:    2,
			max:         2,
			wantOutcome: ledger.OutcomeDone,
			wantRounds:  3,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := switchAuthorFixture(t, tc.results, tc.scripts...)
			s := f.s
			s.config().Limits.Rounds = tc.max
			s.config().Limits.Reloads = 1
			s.config().Commands.Check = []string{"bash", "-ec", "if test -e fixed; then exit 0; fi; echo repeated-failure; exit 1"}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			if err := s.reconcile(ctx, 7); err != nil {
				t.Fatal(err)
			}
			waitSwitchMarker(t, s.ws.IssueWorktree(7), "ready")

			// A p0 claimant interrupts the child and holds the freed slot.
			s.rankBy(map[int]backlog.Key{8: {Number: 8, Priority: backlog.P0}})
			held, release := make(chan struct{}), make(chan struct{})
			finish := sync.OnceFunc(func() { close(release) })
			defer finish()
			startSlotless(t, ctx, s, 8, func(ctx context.Context, j *attempt.Job) error {
				return s.sched.WithSlot(ctx, 8, func() error {
					close(held)
					<-release
					return nil
				})
			})
			select {
			case <-held:
			case <-ctx.Done():
				t.Fatal("p0 did not acquire the interrupted turn's slot")
			}
			eventually(t, "interrupted turn waiting for slot", func() bool { return s.claimCount() == 1 })
			s.drainForSwitch()
			finish()
			s.inflight.Wait()
			doc := f.document()
			if doc.Suspended == nil || len(doc.Suspended.Attempts) != 1 || len(h.specs) != tc.resumeAt {
				t.Fatalf("interrupted round did not suspend: %+v, launches %d", doc.Suspended, len(h.specs))
			}
			entry := doc.Suspended.Attempts[0].Attempt
			if entry.Rounds != 2 {
				t.Fatalf("suspended after %d rounds, want 2", entry.Rounds)
			}

			f.restartReplan()
			f.replanStep(decide.ActImplement)
			got := f.document().Ledger.Last()
			if got == nil || got.Outcome != tc.wantOutcome || got.Rounds != tc.wantRounds || !got.Started.Equal(entry.Started) || len(h.specs) != len(tc.results) {
				t.Fatalf("resumed attempt lost round progress: %+v, launches %d", got, len(h.specs))
			}
			resumed := h.specs[tc.resumeAt]
			if resumed.Resume != "" || !strings.Contains(resumed.Brief, "The previous launch was interrupted") {
				t.Fatalf("interrupted turn did not relaunch with its interruption brief: %+v", resumed)
			}
			if tc.name == "repeated failure" {
				if !strings.HasPrefix(resumed.Brief, h.specs[0].Brief) ||
					!strings.Contains(resumed.Brief, "## Previous round") ||
					!strings.Contains(resumed.Brief, "repeated-failure") ||
					!strings.Contains(resumed.Brief, "## Previous result\n\n"+replanDelivery) {
					t.Fatalf("interrupted repair lost its original brief or feedback: %q", resumed.Brief)
				}
			}
			if tc.wantOutcome == ledger.OutcomeStopped && (got.Need == nil || got.Need.Kind != ledger.NeedPrerequisite || !strings.Contains(got.Need.What, "Development shell reload report:")) {
				t.Fatalf("exhausted reload allowance or its report was lost: %+v", got.Need)
			}
		})
	}
}

// An unchanged resumed delivery must keep its earlier unapplied patch.
func TestSwitchResumedDeliveryPreservesUnappliedPatch(t *testing.T) {
	gate := t.TempDir()
	f, h := switchAuthorFixture(t, []string{replanDelivery}, "cd '"+gate+"'\n"+holdChild)
	h.reported = []int{0}
	ctx := t.Context()
	f.repo.Fetch()
	work, err := f.s.ws.Checkout(ctx, 7, f.s.id.defaultRef())
	if err != nil {
		t.Fatal(err)
	}
	write(t, "partial.txt")(work)
	if err := f.s.ws.Keep(ctx, work, 7, f.s.id.defaultRef()); err != nil {
		t.Fatal(err)
	}
	f.repo.Commit("main", map[string]string{"base.txt": "new base"}, "move base")
	f.must()
	waitSwitchMarker(t, gate, "ready")
	f.s.drainForSwitch()
	releaseSwitchChild(t, gate)
	f.s.inflight.Wait()
	if !strings.Contains(h.specs[0].Brief, "/launch/kept.patch") {
		t.Fatal("expected older work to be provided as a patch")
	}

	f.restartReplan()
	f.replanStep(decide.ActImplement)
	_, patch, err := f.s.ws.Restore(ctx, work, 7)
	if err != nil || !strings.Contains(patch, "partial.txt") {
		t.Fatalf("resume lost the earlier kept patch, error %v, patch %q", err, patch)
	}
}

// The repaired design must still pass the fixer's pending check and settle
// that attempt as done, even though re-running the designer's check would pass.
func TestSwitchResumesEmbeddedDesignFixer(t *testing.T) {
	f := newFiling(t, "kind/design")
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.config().Roles[config.RoleDesigner] = config.RoleSpec{Profiles: []string{"two/c/low"}, Paths: []string{"docs/**"}}
	h := &scriptedReviewer{
		results:  []string{designResult(t), `{"status":"done","drafts":[]}`},
		reported: []int{1},
		scripts: []string{
			"mkdir -p docs; printf BROKEN > docs/design.md",
			"printf fixed > docs/design.md; mkdir -p docs/gate; cd docs/gate\n" + holdChild,
		},
	}
	f.fakeDelivery(h)
	f.s.setSlots(1)
	f.s.config().Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.s.config().Commands.Check = []string{"bash", "-ec", "test \"$(cat docs/design.md)\" = fixed"}
	gate := filepath.Join(f.s.ws.IssueWorktree(7), "docs", "gate")
	t.Cleanup(f.s.inflight.Wait)
	f.must()
	waitSwitchMarker(t, gate, "ready")
	f.s.drainForSwitch()
	releaseSwitchChild(t, gate)
	f.s.inflight.Wait()
	suspended := f.document().Suspended
	if suspended == nil || len(suspended.Attempts) != 2 {
		t.Fatalf("expected designer and fixer to suspend together: %+v", suspended)
	}

	f.restartReplan()
	f.replanStep(decide.ActImplement)
	fixer := f.lastAttempt(config.RoleFixer)
	if len(h.specs) != 2 || fixer.Outcome != ledger.OutcomeDone || !fixer.Started.Equal(suspended.Attempts[1].Attempt.Started) {
		t.Fatalf("original fixer did not complete: %+v, launches %d", fixer, len(h.specs))
	}
}

// An approved green head can merge inline without launching its suspended CI fixer.
func TestSwitchSettlesSuspendedSpendBeforeInlineMerge(t *testing.T) {
	f, _ := designFixture(t, true)
	f.replanStep(decide.ActImplement)
	head := f.state().PR.Head.SHA
	f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeApprove, Profile: "one/b/low"})
	requireNext(t, f, decide.ActMerge)
	f.seed(func(d *issue.Document) {
		d.Suspended = &issue.SuspendedJob{
			Kind:     "fix",
			Expected: head,
			Attempts: []issue.SuspendedAttempt{{
				Attempt: decidetest.AttemptRow(config.RoleFixer, decidetest.WithStarted(time.Now()), decidetest.WithCost(5)),
			}},
		}
	})
	f.restartReplan()
	f.must()
	doc := f.document()
	stopped := slices.ContainsFunc(doc.Ledger.Attempts, func(a ledger.Attempt) bool {
		return a.OperatorStopped() && a.Cost == 5
	})
	if doc.Suspended != nil || !stopped ||
		f.state().MergedSHA != head {
		t.Fatalf("merge did not settle the suspended spend: %+v", doc)
	}
}

// A closed issue with no PR disappears from the open graph during a switch.
func TestSwitchSettlesClosedIssueOutsideOpenGraph(t *testing.T) {
	f := priorityFixture(t, issue.LabelTask)
	f.seed(func(d *issue.Document) {
		d.Suspended = &issue.SuspendedJob{
			Kind: "implement",
			Attempts: []issue.SuspendedAttempt{{
				Attempt: decidetest.AttemptRow(config.RoleImplementer, decidetest.WithStarted(time.Now()), decidetest.WithCost(3)),
			}},
		}
	})
	f.edit(func(st *githubtest.State) { st.Issue.State = "closed" })
	f.restartReplan()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	f.s.resync(ctx)
	if got := nextPriorityIssue(t, ctx, f.s); got != 7 {
		t.Fatalf("recovery queued #%d, want the closed issue #7", got)
	}
	f.must()
	doc := f.document()
	stopped := slices.ContainsFunc(doc.Ledger.Attempts, func(a ledger.Attempt) bool {
		return a.OperatorStopped() && a.Cost == 3
	})
	if doc.Suspended != nil || !stopped {
		t.Fatalf("closed issue lost suspended spend: %+v", doc)
	}
}

// A refusal before the switch has already earned its extra repair round.
func TestSwitchResumedRoundKeepsRefusalRound(t *testing.T) {
	const refused = `{"status":"invalid"}`
	f, h := switchAuthorFixture(t, []string{refused, replanDelivery, replanDelivery},
		"", holdChild, "printf fixed > partial.txt")
	h.reported = []int{1}
	f.s.config().Limits.Rounds = 2
	f.s.config().Commands.Check = []string{"bash", "-ec", "test -e partial.txt"}
	work := f.s.ws.IssueWorktree(7)
	f.must()
	waitSwitchMarker(t, work, "ready")
	f.s.drainForSwitch()
	releaseSwitchChild(t, work)
	f.s.inflight.Wait()

	f.restartReplan()
	f.replanStep(decide.ActImplement)
	got := f.document().Ledger.Last()
	if got == nil || got.Outcome != ledger.OutcomeDone || got.Rounds != 3 || len(h.specs) != 3 {
		t.Fatalf("resumed attempt lost its extra round: %+v, launches %d", got, len(h.specs))
	}
}
