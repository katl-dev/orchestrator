package ledger

import (
	"fmt"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

func classSample(t *testing.T, class attemptClass, outcome string) Attempt {
	t.Helper()
	if class.OperatorStopped {
		outcome = OutcomeStopped
	}
	var a Attempt
	switch class.kind {
	case KindAuthor:
		a = impl(outcome, "", 0)
	case KindReviewAttempt:
		a = reviewed(outcome)
	case KindJudge:
		a = endedRow(config.RoleTriager, outcome)
	case KindMechanical:
		a = endedRow(config.RoleFixer, outcome)
	case KindNit:
		a = impl(outcome, "", 0)
		a.Nit = true
	case KindClosureAttempt:
		a = endedRow(config.RoleDesigner, outcome)
		a.ClosureFor = planStarted
	case KindKindling:
		a = kindlingRow(outcome)
	default:
		t.Fatalf("no sample for attempt kind %d", class.kind)
	}
	a.PlanStarted = planStarted
	return a
}

// Each count must opt into the kinds it charges. In particular, sharing an
// author's role must not charge its allowance for nits or closure assessments.
func TestAttemptClassCounts(t *testing.T) {
	type counts struct {
		allowance, harnessFailures, pushFailures, reviewRounds, linkedStops int
	}
	expected := map[attemptClass]counts{
		//                           allowance, harness, push, review, linked
		{KindAuthor, false}:         {1, 1, 1, 0, 1},
		{KindReviewAttempt, false}:  {0, 1, 1, 1, 1},
		{KindJudge, false}:          {0, 1, 1, 0, 1},
		{KindMechanical, false}:     {1, 1, 1, 0, 1},
		{KindNit, false}:            {0, 0, 0, 0, 0},
		{KindClosureAttempt, false}: {0, 1, 1, 0, 0},
		{KindKindling, false}:       {0, 1, 1, 0, 1},
		{KindAuthor, true}:          {},
		{KindReviewAttempt, true}:   {},
		{KindJudge, true}:           {},
		{KindMechanical, true}:      {},
		{KindNit, true}:             {},
		{KindClosureAttempt, true}:  {},
		{KindKindling, true}:        {},
	}
	var harness, push Ledger
	var total counts
	allowanceRoles := map[string]bool{}
	for kind := attemptKind(0); kind < numAttemptKinds; kind++ {
		for _, stopped := range []bool{false, true} {
			class := attemptClass{kind, stopped}
			want, ok := expected[class]
			if !ok {
				t.Fatalf("missing count expectations for class %+v", class)
			}
			a := classSample(t, class, OutcomeFailed)
			if got := a.Class(); got != class {
				t.Fatalf("sample classified as %+v, want %+v", got, class)
			}
			h := Ledger{Attempts: []Attempt{a}}
			p := Ledger{Attempts: []Attempt{classSample(t, class, OutcomePushFailed)}}
			r := Ledger{Attempts: []Attempt{planned(), classSample(t, class, OutcomeChanges)}}
			stop := classSample(t, class, OutcomeStopped)
			if !stopped {
				stop.Stop(Need{Kind: NeedPrerequisite})
			}
			l := Ledger{Attempts: []Attempt{stop, kindlingRow(OutcomeLinked)}}
			t.Run(fmt.Sprintf("kind=%d/stopped=%t", kind, stopped), func(t *testing.T) {
				failures, _ := h.TrailingHarnessFailures()
				rounds, _ := r.Rejections(planStarted, config.RoleImplementer)
				got := counts{
					allowance:       h.SpentAttempts(a.Role),
					harnessFailures: failures,
					pushFailures:    p.TrailingPushFailures(),
					reviewRounds:    rounds,
					linkedStops:     l.LinkedStops(a.Role),
				}
				if got != want {
					t.Errorf("counts = %+v, want %+v", got, want)
				}
			})
			harness.Attempts = append(harness.Attempts, a)
			push.Attempts = append(push.Attempts, p.Attempts...)
			total.allowance += want.allowance
			total.harnessFailures += want.harnessFailures
			total.pushFailures += want.pushFailures
			if want.allowance > 0 {
				allowanceRoles[a.Role] = true
			}
		}
	}
	// Sum the charged roles once. The designer's legacy implementer mapping
	// would charge the same author again if we also summed that allowance.
	spent := 0
	for role := range allowanceRoles {
		spent += harness.SpentAttempts(role)
	}
	if spent != total.allowance {
		t.Errorf("mixed ledger allowance = %d, want %d", spent, total.allowance)
	}
	if n, _ := harness.TrailingHarnessFailures(); n != total.harnessFailures {
		t.Errorf("mixed ledger harness failures = %d, want %d", n, total.harnessFailures)
	}
	if n := push.TrailingPushFailures(); n != total.pushFailures {
		t.Errorf("mixed ledger push failures = %d, want %d", n, total.pushFailures)
	}
}

func TestNitFixerAttemptClass(t *testing.T) {
	a := failedRow(config.RoleFixer, "nit checks failed")
	a.Nit = true
	if got := a.Class(); got != (attemptClass{kind: KindNit}) {
		t.Fatalf("nit fixer classified as %+v", got)
	}
	l := Ledger{Attempts: []Attempt{a}}
	if got := l.SpentAttempts(config.RoleFixer); got != 0 {
		t.Errorf("nit fixer spent %d fixer attempts", got)
	}
}

// Both queries must reject rechecker rows belonging to another class.
// Operator stops and holds leave diagnosed recovery pending without a refusal.
func TestRecheckRefusalClass(t *testing.T) {
	failed := failedRow(config.RoleRechecker, "", withHead("h1"))
	failed.PlanStarted = planStarted
	nit := failed
	nit.Nit = true
	closure := failed
	closure.ClosureFor = planStarted
	stopped := failed
	stopped.Outcome = OutcomeStopped
	holds := failed
	holds.Outcome = OutcomeHolds
	for _, tc := range []struct {
		name    string
		attempt Attempt
		refused bool
		pending bool
	}{
		{"failed judge", failed, true, true},
		{"nit", nit, false, false},
		{"closure", closure, false, false},
		{"operator stop", stopped, false, true},
		{"holds", holds, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := Ledger{Attempts: []Attempt{
				doneRow(config.RoleDiagnoser),
				kindlingRow(OutcomeDeferred),
				tc.attempt,
			}}
			if got := l.RecheckRefused("h1", planStarted); got != tc.refused {
				t.Errorf("recheckRefused = %t, want %t", got, tc.refused)
			}
			if got := l.AwaitsDiagnosedReview("h1", planStarted); got != tc.pending {
				t.Errorf("awaitsDiagnosedReview = %t, want %t", got, tc.pending)
			}
		})
	}
}
