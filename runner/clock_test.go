package runner

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/katl-dev/orchestrator/agent/fake"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/roles"
)

func TestTurnClockPreservesRuntimeAcrossOverlappingHolds(t *testing.T) {
	// Reject counting overlapping or paused time twice, starting a fresh
	// runtime on release, or letting one holder release another's hold.
	synctest.Test(t, func(t *testing.T) {
		c := newTurnClock(roles.Limits{TurnRuntime: 10 * time.Second, RequestRuntime: time.Minute})
		defer c.end()
		time.Sleep(4 * time.Second)
		first := c.pause()
		if first == nil || first.remaining() != time.Minute {
			t.Fatal("first hold did not get the full request budget")
		}
		time.Sleep(3 * time.Second)
		second := c.pause()
		if second == nil {
			t.Fatal("second hold was refused")
		}
		time.Sleep(5 * time.Second)
		first.release()
		first.release()
		time.Sleep(7 * time.Second)
		if got := second.remaining(); got != 45*time.Second {
			t.Fatalf("request time remaining = %s, want 45s", got)
		}
		second.release()
		time.Sleep(6*time.Second - time.Nanosecond)
		synctest.Wait()
		select {
		case <-c.expired:
			t.Fatal("turn expired before its remaining runtime was used")
		default:
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		select {
		case <-c.expired:
		default:
			t.Fatal("turn did not expire when its remaining runtime was used")
		}
		c.end()
		if got := c.timing(); got.runtime != 10*time.Second || got.requestTime != 15*time.Second {
			t.Fatalf("turn timing = %+v, want 10s runtime and 15s request time", got)
		}
	})
}

func TestTurnClockResumesAfterRequestBudgetIsSpent(t *testing.T) {
	// A holder that never releases cannot prevent the turn from expiring.
	synctest.Test(t, func(t *testing.T) {
		c := newTurnClock(roles.Limits{TurnRuntime: 10 * time.Second, RequestRuntime: 15 * time.Second})
		defer c.end()
		time.Sleep(4 * time.Second)
		first, second := c.pause(), c.pause()
		if first == nil || second == nil {
			t.Fatal("pause refused while request time remained")
		}
		time.Sleep(15 * time.Second)
		synctest.Wait()
		for _, hold := range []*turnHold{first, second} {
			select {
			case <-hold.spent:
			default:
				t.Fatal("hold was not signalled at request expiry")
			}
			if got := hold.remaining(); got != 0 {
				t.Errorf("request time remaining = %s, want zero", got)
			}
		}
		if c.pause() != nil {
			t.Fatal("pause granted with no request time left")
		}
		time.Sleep(6 * time.Second)
		synctest.Wait()
		select {
		case <-c.expired:
		default:
			t.Fatal("a spent request kept the runtime clock paused")
		}
		c.end()
		first.release()
		second.release()
		if got := c.timing(); got.runtime != 10*time.Second || got.requestTime != 15*time.Second {
			t.Fatalf("turn timing = %+v, want 10s runtime and 15s request time", got)
		}
	})
}

func TestTurnClockRefusesPauseAfterTurnExpiryOrEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limits := roles.Limits{TurnRuntime: time.Second, RequestRuntime: time.Minute}
		expired := newTurnClock(limits)
		defer expired.end()
		time.Sleep(time.Second)
		if expired.pause() != nil {
			t.Fatal("pause granted after the turn expired")
		}
		ended := newTurnClock(limits)
		ended.end()
		if ended.pause() != nil {
			t.Fatal("pause granted after the turn ended")
		}
	})
}

func TestTurnClockWithoutRuntimeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newTurnClock(roles.Limits{RequestRuntime: time.Minute})
		defer c.end()
		hold := c.pause()
		if hold == nil {
			t.Fatal("unlimited turn was refused a request hold")
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		select {
		case <-hold.spent:
		default:
			t.Fatal("unlimited turn did not exhaust its request budget")
		}
		select {
		case <-c.expired:
			t.Fatal("unlimited turn expired")
		default:
		}
		c.end()
		if got := c.timing(); got.runtime != 59*time.Minute || got.requestTime != time.Minute {
			t.Fatalf("turn timing = %+v, want 59m runtime and 1m request time", got)
		}
	})
}

func roleWithTurnLimits(runtime, request time.Duration) func(string) (*roles.Template, error) {
	return func(name string) (*roles.Template, error) {
		role, err := roles.Load(name)
		if err == nil {
			role.Limits.TurnRuntime = runtime
			role.Limits.RequestRuntime = request
		}
		return role, err
	}
}

type turnUnitProbe struct {
	*processUnits
	startAttempt   func(context.Context, unitSpec) error
	stopAttempt    func(context.Context, string) error
	releaseAttempt func()
	launchDeadline time.Time
	ended          unitState
}

func (u *turnUnitProbe) start(ctx context.Context, spec unitSpec) error {
	if spec.Name == unitPrefix+"attempt" {
		u.launchDeadline, _ = ctx.Deadline()
		if u.startAttempt != nil {
			return u.startAttempt(ctx, spec)
		}
	}
	return u.processUnits.start(ctx, spec)
}

func (u *turnUnitProbe) stop(ctx context.Context, name string) error {
	if name == unitPrefix+"attempt" && u.stopAttempt != nil {
		return u.stopAttempt(ctx, name)
	}
	return u.processUnits.stop(ctx, name)
}

func (u *turnUnitProbe) release(ctx context.Context, name string) error {
	if name == unitPrefix+"attempt" {
		if u.releaseAttempt != nil {
			u.releaseAttempt()
		}
		u.ended, _ = u.state(ctx, name)
	}
	return u.processUnits.release(ctx, name)
}

func requireStoppedTurn(t *testing.T, r *Runner) {
	t.Helper()
	uploadOnce(t, r)
	if result := onlyReport(t, r).GetResult(); result.GetOutcome() != "stopped" || result.GetUsageFinal() {
		t.Fatalf("turn result = %v, want stopped with incomplete usage", result)
	}
}

func requireTurnActive(t *testing.T, u units, name string) {
	t.Helper()
	if state, err := u.state(t.Context(), name); err != nil || !state.Active {
		t.Fatalf("unit %s = %+v, %v, want active", name, state, err)
	}
}

func TestRunnerPausesTurnUntilLastHoldReleases(t *testing.T) {
	const runtime, request = 400 * time.Millisecond, 4 * time.Second
	harness := stallWithInheritedStdout(t)
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", harness))
	r.loadRole = roleWithTurnLimits(runtime, request)
	u := &turnUnitProbe{processUnits: r.units.(*processUnits)}
	r.units = u
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{testLease("attempt", testRepo(t).main)}})
	waitFor(t, harness.started)

	first := r.pauseTurn("attempt")
	if first == nil {
		t.Fatal("first pause refused")
	}
	heldSince := time.Now()
	time.Sleep(runtime)
	requireTurnActive(t, u, unitPrefix+"attempt")
	second := r.pauseTurn("attempt")
	if second == nil {
		t.Fatal("overlapping pause refused")
	}
	time.Sleep(runtime / 2)
	first.release()
	first.release()
	time.Sleep(runtime)
	requireTurnActive(t, u, unitPrefix+"attempt")
	if remainingUpperBound := request - time.Since(heldSince); second.remaining() > remainingUpperBound {
		t.Fatal("request budget did not count the entire held period")
	}
	second.release()
	waitForAttempts(t, r)
	if u.ended.TimedOut {
		t.Fatal("unit reached its backstop after releasing the holds")
	}
	requireStoppedTurn(t, r)
}

func TestRunnerExhaustsHeldRequestBudget(t *testing.T) {
	const runtime, request = 500 * time.Millisecond, 200 * time.Millisecond
	harness := stallWithInheritedStdout(t)
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", harness))
	r.loadRole = roleWithTurnLimits(runtime, request)
	u := &turnUnitProbe{processUnits: r.units.(*processUnits)}
	// Exhausting both budgets takes as long as the real backstop. Delay the
	// test backstop so a runner that never stops the turn fails this test.
	u.startAttempt = func(ctx context.Context, spec unitSpec) error {
		spec.Runtime += time.Second
		return u.processUnits.start(ctx, spec)
	}
	stopped := false
	u.stopAttempt = func(ctx context.Context, name string) error {
		stopped = true
		return u.processUnits.stop(ctx, name)
	}
	r.units = u
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{testLease("attempt", testRepo(t).main)}})
	waitFor(t, harness.started)

	first, second := r.pauseTurn("attempt"), r.pauseTurn("attempt")
	if first == nil || second == nil {
		t.Fatal("pause refused while request time remained")
	}
	waitFor(t, first.spent)
	waitFor(t, second.spent)
	requireTurnActive(t, r.units, unitPrefix+"attempt")
	if r.pauseTurn("attempt") != nil {
		t.Fatal("pause granted after the request budget was exhausted")
	}
	waitForAttempts(t, r)
	if !stopped || u.ended.TimedOut {
		t.Fatalf("runner stop = %t, unit state = %+v, want a runner stop before the backstop", stopped, u.ended)
	}
	requireStoppedTurn(t, r)
}

func TestRunnerWithoutTurnRuntimeLimit(t *testing.T) {
	const request = 200 * time.Millisecond
	harness := stallWithInheritedStdout(t)
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", harness))
	r.loadRole = roleWithTurnLimits(0, request)
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{testLease("attempt", testRepo(t).main)}})
	waitFor(t, harness.started)
	if got := r.units.(*processUnits).spec(unitPrefix + "attempt").Runtime; got != 0 {
		t.Errorf("unlimited unit runtime = %s, want zero", got)
	}
	hold := r.pauseTurn("attempt")
	if hold == nil {
		t.Fatal("pause refused in an unlimited turn with a request budget")
	}
	waitFor(t, hold.spent)
	requireTurnActive(t, r.units, unitPrefix+"attempt")
	r.mu.Lock()
	err := r.stop(t.Context(), "attempt")
	r.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, r)
	requireStoppedTurn(t, r)
}

func TestRunnerAdoptsTurnWithFreshClock(t *testing.T) {
	const runtime, request = 500 * time.Millisecond, 4 * time.Second
	harness := stallWithInheritedStdout(t)
	cfg := runnerConfig(t, &uploadClient{}, "a-token", harness)
	first := testRunner(t, cfg)
	first.loadRole = roleWithTurnLimits(runtime, request)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lease := testLease("attempt", testRepo(t).main)
	if err := first.receive(ctx, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, harness.started)
	hold := first.pauseTurn("attempt")
	if hold == nil {
		t.Fatal("could not pause the original turn")
	}
	cancel()
	waitForAttempts(t, first)
	requireTurnActive(t, first.units, unitPrefix+"attempt")

	restarted := testRunner(t, cfg)
	u := &turnUnitProbe{processUnits: first.units.(*processUnits)}
	restarted.units = u
	restarted.loadRole = roleWithTurnLimits(runtime, request)
	adopting := time.Now()
	if err := restarted.adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, restarted)
	requireStoppedTurn(t, restarted)
	if time.Since(adopting) < runtime || u.ended.TimedOut || u.startCount(unitPrefix+"attempt") != 1 {
		t.Fatalf("adopted unit after %s = %+v, starts = %d, want one start and a runner stop after %s",
			time.Since(adopting), u.ended, u.startCount(unitPrefix+"attempt"), runtime)
	}
}

func TestRunnerWaitsForEnforcerBeforeReleasingUnit(t *testing.T) {
	const runtime = 500 * time.Millisecond
	releaseProcess := filepath.Join(t.TempDir(), "exit")
	harness := buildHarness(t).WithPause(0, releaseProcess)
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", harness))
	r.loadRole = roleWithTurnLimits(runtime, 5*time.Second)
	u := &turnUnitProbe{processUnits: r.units.(*processUnits)}
	r.units = u
	stopping, canceled, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
	returnStop := make(chan struct{})
	defer func() {
		close(returnStop)
		waitForAttempts(t, r)
	}()
	u.stopAttempt = func(ctx context.Context, name string) error {
		close(stopping)
		<-ctx.Done()
		close(canceled)
		<-returnStop
		// Simulate the manager handling a stop despite client cancellation.
		defer close(exited)
		return u.processUnits.stop(t.Context(), name)
	}
	u.releaseAttempt = func() {
		select {
		case <-exited:
		default:
			t.Error("released the unit before its enforcer returned")
		}
	}
	lease := testLease("attempt", testRepo(t).main)
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
	waitFor(t, stopping)
	if err := os.WriteFile(releaseProcess, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, canceled)
	next := testLease("next", lease.GetStartHead())
	next.WorkItem = "2"
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{next}})
	if got := u.startCount(unitPrefix + "next"); got != 0 {
		t.Fatal("next turn started while the enforcer was still stopping the previous unit")
	}
	returnStop <- struct{}{}
	waitForAttempts(t, r)
	uploadOnce(t, r)
	req, err := r.request()
	if err != nil {
		t.Fatal(err)
	}
	reports := req.GetAttempts()
	if len(reports) != 2 || u.startCount(unitPrefix+"next") != 1 {
		t.Fatalf("after the enforcer returned, want one new turn and two reports, got %v", reports)
	}
	for _, report := range reports {
		want := "done"
		if report.GetAttemptId() == "attempt" {
			want = "stopped"
			if report.GetResult().GetUsageFinal() {
				t.Error("stopped turn reported final usage")
			}
		}
		if got := report.GetResult().GetOutcome(); got != want {
			t.Errorf("turn %s outcome = %q, want %q", report.GetAttemptId(), got, want)
		}
	}
}

func TestDeliveryFixTurnReceivesFreshLimits(t *testing.T) {
	// An attempt-wide clock would leave the fix with no request budget and
	// would count the runtime already used by the first turn.
	const runtime, request = 1600 * time.Millisecond, 400 * time.Millisecond
	release := filepath.Join(t.TempDir(), "finish")
	first := workerScript(deliveryBody, failureReport(0, "unit-a"), false, "fix", 7)
	second := workerScript(deliveryBody, passingCheck, true, "", 11)
	harness := fake.New(buildHarnessExecutable(t), first).WithResume("fix", second).WithPause(0, release)
	f := startDelivery(t, harness, 3, checkEditedFile, "", deliveryTestOptions{
		configureRunner: func(r *Runner) { r.loadRole = roleWithTurnLimits(runtime, request) },
		afterGrant: func(r *Runner, id string) {
			waitUntil(t, "first turn to start", func() bool {
				return r.units.(*processUnits).startCount(unitPrefix+id) == 1
			})
			hold := r.pauseTurn(id)
			if hold == nil {
				t.Fatal("first turn could not pause")
			}
			waitFor(t, hold.spent)
			hold.release()
			time.Sleep(runtime/2 + 50*time.Millisecond)
			if err := os.WriteFile(release, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
	})
	r, id := f.p.r, f.p.lease.GetAttemptId()
	if err := os.Remove(release); err != nil {
		t.Fatal(err)
	}
	uploadOnce(t, r)
	waitUntil(t, "fix turn to start", func() bool {
		return r.units.(*processUnits).startCount(unitPrefix+id) == 2
	})
	hold := r.pauseTurn(id)
	if hold == nil || hold.remaining() <= request/2 {
		t.Fatal("fix turn did not receive a fresh request budget")
	}
	waitFor(t, hold.spent)
	hold.release()
	time.Sleep(runtime/2 + 50*time.Millisecond)
	requireTurnActive(t, r.units, unitPrefix+id)
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, r)
	f.round(t)
	f.finishPush(t)
	if got := onlyReport(t, r).GetResult().GetOutcome(); got != "done" {
		t.Fatalf("delivery after the fix turn = %q, want done", got)
	}
}
