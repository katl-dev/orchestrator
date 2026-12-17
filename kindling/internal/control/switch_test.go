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

	"github.com/katl-dev/orchestrator/kindling/internal/config"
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
			work := f.s.ws.issueWorktree(7)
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
			report, err := os.ReadFile(filepath.Join(f.s.ws.issueDir(7), lastCheckName))
			if err != nil || !strings.Contains(string(report), "check finished") {
				t.Fatalf("check report = %q, err = %v", report, err)
			}
			got := assertSwitchStop(t, f, before)
			if got.Cost != live[0].Cost || !slices.Equal(got.Usage, live[0].Usage) {
				t.Errorf("settled usage = %+v at %v, checkpoint = %+v at %v", got.Usage, got.Cost, live[0].Usage, live[0].Cost)
			}
		})
	}
}

// A job admitted before the switch must stop before its first check. A plain
// operator stop must allow that same job to run the check and a repair turn.
func TestSwitchStopsBeforeCheckAndKeepsEdits(t *testing.T) {
	for _, operator := range []bool{false, true} {
		name := "switch"
		if operator {
			name = "operator stop"
		}
		t.Run(name, func(t *testing.T) {
			f, h := switchAuthorFixture(t, []string{replanDelivery, replanDelivery},
				"printf unfinished > partial.txt\n"+holdChild,
				`test "$(cat partial.txt)" = unfinished`)
			f.s.config().Commands.Check = []string{
				"bash", "-ec",
				"if test ! -e checked; then touch checked; exit 1; fi",
			}
			before := f.document().Ledger
			work := f.s.ws.issueWorktree(7)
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
			f.s.jobs.Wait()

			if operator {
				if len(h.specs) != 2 {
					t.Fatalf("operator stop let %d turns run, want 2", len(h.specs))
				}
				got := f.document().Ledger.last()
				if got == nil || got.Outcome != outcomeDone || got.Rounds != 2 {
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
			got := assertSwitchStop(t, f, before)
			if got.Cost != 3 || len(got.Usage) != 1 || got.Usage[0].Tokens.Input != 3 {
				t.Fatalf("switch lost spend from the in-flight turn: %+v", got)
			}

			f.restartReplan()
			t.Cleanup(f.s.jobs.Wait)
			requireNext(t, f, actImplement)
			f.s.config().Commands.Check = []string{"bash", "-ec", ":"}
			if err := f.s.reconcile(t.Context(), 7); err != nil {
				t.Fatal(err)
			}
			f.s.jobs.Wait()
			if len(h.specs) != 2 || h.specs[1].Resume != "" ||
				!strings.Contains(h.specs[1].Brief, "work is applied to /work, uncommitted") {
				t.Fatalf("restart did not start a fresh attempt with the kept edits: %+v", h.specs)
			}
			got = *f.document().Ledger.last()
			if got.Outcome != outcomeDone || got.Rounds != 1 {
				t.Fatalf("restarted attempt did not deliver in its first round: %+v", got)
			}
		})
	}
}

// Checking only when beginTurn enters lets a claim granted during the drain
// start a child. The already admitted waiter must return the switch error.
func TestSwitchStopsTurnWaitingForSlot(t *testing.T) {
	f, h := switchAuthorFixture(t, []string{replanDelivery})
	s := f.s
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f.repo.fetch()
	work, err := s.ws.checkout(ctx, 7, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	env, report, err := s.loadEnv(ctx, 7, work, false)
	if err != nil || report != "" {
		t.Fatalf("load test shell: %s, %v", report, err)
	}

	next := make(chan struct{})
	result := make(chan error, 1)
	startJob(t, s, ctx, 7, func(ctx context.Context) error {
		select {
		case <-next:
		case <-ctx.Done():
			return ctx.Err()
		}
		a := Attempt{Role: config.RoleImplementer, Profile: interruptedProfile, Started: time.Now()}
		_, err := s.runAgent(ctx, 7, &a, env, work, agentTurn{text: "brief"}, nil, nil)
		result <- err
		return err
	})
	// The admitted job has yielded its slot and will claim it for its next turn.
	s.mu.Lock()
	s.freeSlotLocked(s.holders[7])
	s.mu.Unlock()
	release := sync.OnceFunc(holdSlot(t, s, 8))
	defer release()
	close(next)
	eventually(t, "waiting turn claim", func() bool { return s.claimCount() == 1 })
	s.drainForSwitch()
	release()
	select {
	case err := <-result:
		if !errors.Is(err, errSwitching) {
			t.Errorf("waiting turn returned %v, want switch sentinel", err)
		}
	case <-ctx.Done():
		t.Fatal("waiting turn did not leave after its slot was granted")
	}
	s.jobs.Wait()
	if len(h.specs) != 0 || s.heldSlots() != 0 {
		t.Errorf("after switch: %d harness launches and %d slots held", len(h.specs), s.heldSlots())
	}
}

func switchAuthorFixture(t *testing.T, results []string, scripts ...string) (*fixture, *scriptedReviewer) {
	t.Helper()
	f, h := replanFixture(t, results, scripts...)
	t.Cleanup(f.s.jobs.Wait)
	f.s.config().Limits.Attempts = 1
	models := f.s.config().Models
	m := models["two/c"]
	m.ID = "c"
	m.Price.Input = 1e6
	models["two/c"] = m
	f.seedReplan("", Attempt{})
	requireNext(t, f, actImplement)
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

func assertSwitchStop(t *testing.T, f *fixture, before Ledger) Attempt {
	t.Helper()
	d := f.document()
	l := d.Ledger
	if len(d.Running) != 0 || len(l.Attempts) != len(before.Attempts)+1 {
		t.Fatalf("switch did not settle exactly one attempt: running %+v, attempts %+v", d.Running, l.Attempts)
	}
	a := l.Attempts[len(l.Attempts)-1]
	if a.Outcome != outcomeStopped || a.Need != nil || !a.operatorStopped() {
		t.Fatalf("settlement = %+v, want an uncharged stop", a)
	}
	const role = config.RoleImplementer
	rounds, _ := l.rejections(a.PlanStarted, role)
	previousRounds, _ := before.rejections(a.PlanStarted, role)
	failures, _ := l.trailingHarnessFailures()
	if l.spentAttempts(role) != before.spentAttempts(role) || l.triages() != before.triages() ||
		rounds != previousRounds || failures != 0 {
		t.Errorf("switch changed an allowance or failure count: attempts %d, triages %d, review rounds %d, failures %d",
			l.spentAttempts(role), l.triages(), rounds, failures)
	}
	return a
}
