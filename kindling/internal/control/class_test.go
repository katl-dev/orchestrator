package control

import (
	"fmt"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

func classSample(t *testing.T, class attemptClass, outcome string) Attempt {
	t.Helper()
	if class.operatorStopped {
		outcome = outcomeStopped
	}
	var a Attempt
	switch class.kind {
	case kindAuthor:
		a = impl(outcome, "", 0)
	case kindReviewAttempt:
		a = reviewed(outcome)
	case kindJudge:
		a = endedRow(config.RoleTriager, outcome)
	case kindMechanical:
		a = endedRow(config.RoleFixer, outcome)
	case kindNit:
		a = impl(outcome, "", 0)
		a.Nit = true
	case kindClosureAttempt:
		a = endedRow(config.RoleDesigner, outcome)
		a.ClosureFor = planStarted
	case kindKindling:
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
		{kindAuthor, false}:         {1, 1, 1, 0, 1},
		{kindReviewAttempt, false}:  {0, 1, 1, 1, 1},
		{kindJudge, false}:          {0, 1, 1, 0, 1},
		{kindMechanical, false}:     {1, 1, 1, 0, 1},
		{kindNit, false}:            {0, 0, 0, 0, 0},
		{kindClosureAttempt, false}: {0, 1, 1, 0, 0},
		{kindKindling, false}:       {0, 1, 1, 0, 1},
		{kindAuthor, true}:          {},
		{kindReviewAttempt, true}:   {},
		{kindJudge, true}:           {},
		{kindMechanical, true}:      {},
		{kindNit, true}:             {},
		{kindClosureAttempt, true}:  {},
		{kindKindling, true}:        {},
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
			a := classSample(t, class, outcomeFailed)
			if got := a.class(); got != class {
				t.Fatalf("sample classified as %+v, want %+v", got, class)
			}
			h := Ledger{Attempts: []Attempt{a}}
			p := Ledger{Attempts: []Attempt{classSample(t, class, outcomePushFailed)}}
			r := Ledger{Attempts: []Attempt{planned(), classSample(t, class, outcomeChanges)}}
			stop := classSample(t, class, outcomeStopped)
			if !stopped {
				stop.stop(Need{Kind: needPrerequisite})
			}
			l := Ledger{Attempts: []Attempt{stop, kindlingRow(outcomeLinked)}}
			t.Run(fmt.Sprintf("kind=%d/stopped=%t", kind, stopped), func(t *testing.T) {
				failures, _ := h.trailingHarnessFailures()
				rounds, _ := r.rejections(planStarted, config.RoleImplementer)
				got := counts{
					allowance:       h.spentAttempts(a.Role),
					harnessFailures: failures,
					pushFailures:    p.trailingPushFailures(),
					reviewRounds:    rounds,
					linkedStops:     l.linkedStops(a.Role),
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
		spent += harness.spentAttempts(role)
	}
	if spent != total.allowance {
		t.Errorf("mixed ledger allowance = %d, want %d", spent, total.allowance)
	}
	if n, _ := harness.trailingHarnessFailures(); n != total.harnessFailures {
		t.Errorf("mixed ledger harness failures = %d, want %d", n, total.harnessFailures)
	}
	if n := push.trailingPushFailures(); n != total.pushFailures {
		t.Errorf("mixed ledger push failures = %d, want %d", n, total.pushFailures)
	}
}

func TestNitFixerAttemptClass(t *testing.T) {
	a := failedRow(config.RoleFixer, "nit checks failed")
	a.Nit = true
	if got := a.class(); got != (attemptClass{kind: kindNit}) {
		t.Fatalf("nit fixer classified as %+v", got)
	}
	l := Ledger{Attempts: []Attempt{a}}
	if got := l.spentAttempts(config.RoleFixer); got != 0 {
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
	stopped.Outcome = outcomeStopped
	holds := failed
	holds.Outcome = outcomeHolds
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
				kindlingRow(outcomeDeferred),
				tc.attempt,
			}}
			if got := l.recheckRefused("h1", planStarted); got != tc.refused {
				t.Errorf("recheckRefused = %t, want %t", got, tc.refused)
			}
			if got := l.awaitsDiagnosedReview("h1", planStarted); got != tc.pending {
				t.Errorf("awaitsDiagnosedReview = %t, want %t", got, tc.pending)
			}
		})
	}
}

// Reject charging or resetting the architecture refusal limit, or escalating
// the scout profile, for rows that reuse the architecture role outside judging.
func TestArchitectureCountClass(t *testing.T) {
	refused := failedRow(config.RoleArchitecture, "", withHead("h1"))
	refused.PlanStarted = planStarted
	refused.Refused = true
	nit := refused
	nit.Nit = true
	closure := refused
	closure.ClosureFor = planStarted
	stopped := refused
	stopped.Outcome = outcomeStopped
	stopped.Need = nil
	scout := doneRow(config.RoleScout, withHead("h1"))
	scout.PlanStarted = planStarted
	s := &Kindling{cfg: holding(&config.Config{Roles: map[string]config.RoleSpec{
		config.RoleScout: {Profiles: []string{"one/a/low", "two/b/low"}},
	}})}
	for _, tc := range []struct {
		name    string
		attempt Attempt
		judge   bool
		profile string
	}{
		{"judge", refused, true, "two/b/low"},
		{"nit", nit, false, "one/a/low"},
		{"closure", closure, false, "one/a/low"},
		{"operator stop", stopped, false, "one/a/low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := Ledger{Attempts: slices.Repeat([]Attempt{tc.attempt}, maxHarnessFailures)}
			if got := l.incompleteArchitecture("h1", planStarted) != nil; got != tc.judge {
				t.Errorf("refusals exhaust architecture limit = %t, want %t", got, tc.judge)
			}

			more := tc.attempt
			more.Refused = false
			if more.Outcome != outcomeStopped {
				more.Outcome = outcomeMore
			}
			l.Attempts = append(slices.Repeat([]Attempt{refused}, maxHarnessFailures-1), more, refused)
			wantIncomplete := !tc.judge
			if got := l.incompleteArchitecture("h1", planStarted) != nil; got != wantIncomplete {
				t.Errorf("architecture limit after reset candidate = %t, want %t", got, wantIncomplete)
			}

			o := observed{plan: inForce, replan: &Attempt{}, ledger: Ledger{Attempts: []Attempt{scout, more}}}
			if got := (&scoutJob{cfg: s.config}).profile(o); got != tc.profile {
				t.Errorf("scout profile = %q, want %q", got, tc.profile)
			}
		})
	}
}
